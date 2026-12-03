// Package store implements a sharded concurrent in-memory key-value store.
//
// AOF format:
// The Append-Only File is a sequence of RESP arrays, one per mutating command.
// Each array contains the command name and its arguments as bulk strings.
// On startup the AOF is replayed by parsing each RESP array and invoking the
// corresponding store method, reconstructing the dataset.
//
// Durability guarantees:
//   - LogOperation writes a complete RESP record in a single locked critical
//     section. If the write fails (disk full, short write, ...) any bytes that
//     did make it to the file are truncated back to the pre-record offset, so a
//     half-written record can never be left in the AOF.
//   - Every successful LogOperation returns a monotonically increasing sequence
//     number. The sequence order is identical to the order in which mutating
//     store operations commit to memory under their shard lock, which is what
//     makes AOF rewrite interleave safely.
//   - Expiration times are journaled as absolute instants (PXAT / PEXPIREAT,
//     Unix milliseconds), so replaying or rewriting the AOF never amplifies or
//     shortens a key's remaining TTL.
package store

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/hoangNguyenDev3/kache/resp"
)

// ErrAOFClosed is returned when an operation is attempted on an AOF writer
// that has already been closed (for example during process shutdown).
var ErrAOFClosed = errors.New("aof writer is closed")

// FsyncPolicy controls the durability/performance trade-off for AOF writes.
type FsyncPolicy int

const (
	// FsyncAlways fsyncs after every write. Highest durability, lowest throughput.
	FsyncAlways FsyncPolicy = iota
	// FsyncEverySec fsyncs once per second via a background goroutine.
	FsyncEverySec
	// FsyncNo lets the operating system handle flushing. Highest throughput.
	FsyncNo
)

func (p FsyncPolicy) String() string {
	switch p {
	case FsyncAlways:
		return "always"
	case FsyncEverySec:
		return "everysec"
	case FsyncNo:
		return "no"
	default:
		return "unknown"
	}
}

// AOFWriter handles append-only file operations. It is safe for concurrent use.
//
// All state transitions (append, background fsync, rewrite swap) are serialized
// through mu. The appended field tracks the current file size in bytes so that a
// failed record write can be rolled back by truncating the file to its exact
// pre-write length.
type AOFWriter struct {
	file        *os.File
	writer      *bufio.Writer
	stop        chan struct{}
	stopOnce    sync.Once
	filename    string
	mu          sync.Mutex
	fsyncPolicy FsyncPolicy
	seq         uint64
	appended    int64
	closed      bool
}

// NewAOFWriter creates a new AOF writer for the given file with the specified
// fsync policy. If policy is FsyncEverySec, a background goroutine is started
// to flush the file once per second.
func NewAOFWriter(filename string, policy FsyncPolicy) (*AOFWriter, error) {
	file, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open AOF file: %w", err)
	}

	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("failed to stat AOF file: %w", err)
	}

	w := &AOFWriter{
		file:        file,
		writer:      bufio.NewWriter(file),
		filename:    filename,
		fsyncPolicy: policy,
		stop:        make(chan struct{}),
		appended:    info.Size(),
	}

	if policy == FsyncEverySec {
		go w.backgroundFsync()
	}

	return w, nil
}

// signalStop closes the stop channel exactly once. Closing a channel is
// itself a synchronization event, so the background goroutine's select on it
// is race-free without holding the mutex.
func (w *AOFWriter) signalStop() {
	w.stopOnce.Do(func() { close(w.stop) })
}

func (w *AOFWriter) backgroundFsync() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			w.mu.Lock()
			if w.closed {
				w.mu.Unlock()
				return
			}
			if err := w.writer.Flush(); err != nil {
				slog.Warn("aof background fsync: failed to flush", "error", err)
			}
			if err := w.file.Sync(); err != nil {
				slog.Warn("aof background fsync: failed to sync", "error", err)
			}
			w.mu.Unlock()
		}
	}
}

// LogOperation appends a RESP-encoded command to the AOF and returns the
// sequence number assigned to the record. The behavior depends on the
// configured fsync policy: FsyncAlways performs an immediate fsync,
// FsyncEverySec relies on the background goroutine, and FsyncNo leaves
// flushing to the OS. LogOperation is safe for concurrent use.
//
// On failure the file is truncated back to the offset it had before this
// record, guaranteeing no partial record is ever observable.
func (w *AOFWriter) LogOperation(cmd []string) (uint64, error) {
	return w.LogRaw(resp.FormatCommand(cmd))
}

// LogRaw appends an already-encoded RESP record to the AOF and returns its
// sequence number. It is used by the rewrite path to re-append commands that
// were buffered while the compacted snapshot was being written.
func (w *AOFWriter) LogRaw(data []byte) (uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, ErrAOFClosed
	}

	startOffset := w.appended

	n, err := w.writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = w.writer.Flush()
	}
	if err != nil {
		// Roll back whatever reached the OS so the AOF stays parseable.
		if truncErr := w.file.Truncate(startOffset); truncErr != nil {
			slog.Error("aof truncate after failed write", "error", truncErr, "offset", startOffset)
		}
		w.appended = startOffset
		return 0, fmt.Errorf("failed to write operation: %w", err)
	}

	w.appended += int64(len(data))
	w.seq++
	seq := w.seq

	if w.fsyncPolicy == FsyncAlways {
		if syncErr := w.file.Sync(); syncErr != nil {
			return seq, fmt.Errorf("failed to sync operation: %w", syncErr)
		}
	}

	return seq, nil
}

// CurrentSeq returns the sequence number of the last record committed to the
// AOF. AOF rewrite snapshots call it while holding both the rewrite gate and
// the target shard lock to establish a deterministic cut-over point.
func (w *AOFWriter) CurrentSeq() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq
}

// SwapAndReopen atomically replaces the active AOF file with the compacted
// file at tmpPath and reopens it for further appends. It must be called while
// the store-level rewrite gate is held in write mode, which guarantees no
// LogOperation is in flight. The old file is fully flushed and synced before
// the rename; if anything fails before the rename, the original AOF remains
// intact and replayable.
func (w *AOFWriter) SwapAndReopen(tmpPath string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return ErrAOFClosed
	}

	// Drain buffered data and force the old file to disk before replacing it.
	if err := w.writer.Flush(); err != nil {
		return fmt.Errorf("failed to flush current AOF: %w", err)
	}
	if err := w.file.Sync(); err != nil {
		return fmt.Errorf("failed to sync current AOF: %w", err)
	}

	// Stop the background fsync goroutine of the outgoing file.
	w.signalStop()

	if err := w.file.Close(); err != nil {
		return fmt.Errorf("failed to close current AOF: %w", err)
	}

	// After the outgoing file is closed, arm a fresh stop channel so a newly
	// spawned fsync goroutine for the replacement file can be stopped again.
	w.stop = make(chan struct{})
	w.stopOnce = sync.Once{}

	if err := os.Rename(tmpPath, w.filename); err != nil {
		// The rename failed: try to reopen the original file so the writer
		// stays usable instead of silently dropping future commands.
		if f, openErr := os.OpenFile(w.filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); openErr == nil {
			w.file = f
			w.writer = bufio.NewWriter(f)
			if w.fsyncPolicy == FsyncEverySec {
				go w.backgroundFsync()
			}
		}
		return fmt.Errorf("failed to rename temp AOF file: %w", err)
	}

	file, err := os.OpenFile(w.filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("failed to reopen AOF file after swap: %w", err)
	}

	info, err := file.Stat()
	if err != nil {
		file.Close()
		return fmt.Errorf("failed to stat reopened AOF: %w", err)
	}

	w.file = file
	w.writer = bufio.NewWriter(file)
	w.appended = info.Size()
	if w.fsyncPolicy == FsyncEverySec {
		go w.backgroundFsync()
	}
	return nil
}

// Close flushes any buffered data, fsyncs the file regardless of the
// configured policy (so acknowledged writes survive an immediate process
// exit), stops the background fsync goroutine, and closes the underlying file.
func (w *AOFWriter) Close() error {
	// Stop the background fsync goroutine. The channel close is its own
	// synchronization event (signalStop uses sync.Once), so this is race-free
	// even though the goroutine selects on the same channel.
	w.signalStop()

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	w.closed = true

	var flushErr, syncErr error
	if err := w.writer.Flush(); err != nil {
		flushErr = err
	}
	// Sync even in everysec/no mode: shutdown is the last chance to persist.
	if err := w.file.Sync(); err != nil {
		syncErr = err
	}
	if err := w.file.Close(); err != nil {
		return err
	}
	if flushErr != nil {
		return flushErr
	}
	return syncErr
}

// Filename returns the path to the AOF file.
func (w *AOFWriter) Filename() string {
	return w.filename
}

// FsyncPolicy returns the current durability policy of the writer.
func (w *AOFWriter) FsyncPolicy() FsyncPolicy {
	return w.fsyncPolicy
}

// countingReader wraps an io.Reader and counts every byte handed to callers,
// regardless of internal buffering. It gives AOF replay an exact, buffering-
// independent offset of the parser position, which is essential for locating
// and truncating a torn trailing record.
type countingReader struct {
	r   io.Reader
	pos int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.pos += int64(n)
	return n, err
}

// LoadAOF replays operations from the AOF file to reconstruct the store state.
// It parses RESP arrays from the file and invokes the corresponding store
// methods (SET, DEL, HSET, LPUSH, etc.). If the file does not exist, LoadAOF
// returns nil without error.
//
// A trailing partial record (for example a torn write from a hard power loss)
// does not abort replay: the valid prefix is replayed and the incomplete tail
// is truncated away, with a warning logged.
func (s *Store) LoadAOF(filename string) error {
	file, err := os.Open(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to open AOF file: %w", err)
	}
	defer file.Close()

	cr := &countingReader{r: file}
	reader := bufio.NewReader(cr)
	count := 0
	// lastRecordEnd is the byte offset immediately after the last record that
	// parsed cleanly. A failure after that point means the file contains a
	// torn trailing record beginning at this offset.
	var lastRecordEnd int64

	// Merge semantics stay active for the whole loading phase (which may
	// include an RDB load and multiple AOF loads); EndLoading turns them off.
	s.loading = true

	for {
		value, parseErr := resp.Parse(reader)
		if parseErr != nil {
			// Clean end of file: the parser consumed nothing because no more
			// bytes were available (or only an empty buffer remained).
			if errors.Is(parseErr, io.EOF) && reader.Buffered() == 0 {
				break
			}

			// The parser failed inside a record. Everything after the last
			// clean record boundary is an incomplete tail and is truncated
			// away so the next restart replays from a parseable file.
			info, statErr := file.Stat()
			if statErr == nil && lastRecordEnd < info.Size() {
				if truncErr := os.Truncate(filename, lastRecordEnd); truncErr != nil {
					return fmt.Errorf("failed to parse AOF entry and truncate tail: %w", parseErr)
				}
				slog.Warn("aof replay: truncated incomplete trailing record",
					"path", filename, "kept_bytes", lastRecordEnd, "error", parseErr)
				break
			}
			return fmt.Errorf("failed to parse AOF entry: %w", parseErr)
		}

		// Record the new clean boundary: bytes the underlying reader fetched
		// minus whatever is still buffered (and therefore not consumed yet).
		lastRecordEnd = cr.pos - int64(reader.Buffered())

		if value.Type != resp.Array {
			continue
		}

		args := make([]string, len(value.Array))
		for i, v := range value.Array {
			args[i] = v.Str
		}

		if len(args) == 0 {
			continue
		}

		if args[0] != "KACHTS" {
			count++
		}
		s.replayCommand(args)
		// A KACHTS marker applies only to the command immediately following
		// it, so clear the replay timestamp once a real command (anything
		// other than the marker itself) has run.
		if args[0] != "KACHTS" {
			s.replayTS = 0
		}
	}

	slog.Info("aof file loaded", "commands", count, "path", filename, "component", "aof")
	return nil
}

// replayCommand dispatches a single journaled command to the matching store
// method. Unknown or malformed commands are skipped with a warning rather than
// aborting the whole replay.
func (s *Store) replayCommand(args []string) {
	replay := func(cmd string, fn func() error) {
		if err := fn(); err != nil {
			slog.Warn("aof replay: failed to execute command", "command", cmd, "error", err)
		}
	}

	switch args[0] {
	case "KACHTS":
		// Logical timestamp marker applying to the next command.
		if len(args) >= 2 {
			if ts, err := strconv.ParseUint(args[1], 10, 64); err == nil {
				s.replayTS = ts
			}
		}
	case "SET":
		if len(args) < 3 {
			return
		}
		key, val := args[1], args[2]
		var expiry *time.Time
		if len(args) >= 5 {
			switch args[3] {
			case "PXAT":
				// Absolute instant in Unix milliseconds.
				ms, err := strconv.ParseInt(args[4], 10, 64)
				if err != nil {
					slog.Warn("aof replay: invalid PXAT", "raw", args[4])
					return
				}
				t := time.UnixMilli(ms)
				if !time.Now().Before(t) {
					// Already expired: it must not come back to life.
					return
				}
				expiry = &t
			case "EX":
				// Legacy relative form (whole seconds), kept for old files.
				seconds, err := strconv.Atoi(args[4])
				if err != nil {
					slog.Warn("aof replay: invalid EX", "raw", args[4])
					return
				}
				t := time.Now().Add(time.Duration(seconds) * time.Second)
				expiry = &t
			default:
				slog.Warn("aof replay: unknown SET expiry option", "option", args[3])
				return
			}
		}
		replay("SET", func() error { return s.Set(key, val, expiry) })
	case "PEXPIREAT":
		if len(args) < 3 {
			return
		}
		ms, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			slog.Warn("aof replay: invalid PEXPIREAT", "raw", args[2])
			return
		}
		t := time.UnixMilli(ms)
		if !time.Now().Before(t) {
			// Expiry already in the past: delete instead of reviving.
			replay("DEL", func() error { _, err := s.Del(args[1]); return err })
			return
		}
		replay("PEXPIREAT", func() error { _, err := s.Expire(args[1], time.Until(t)); return err })
	case "DEL":
		if len(args) >= 2 {
			replay("DEL", func() error { _, err := s.Del(args[1:]...); return err })
		}
	case "HSET":
		if len(args) >= 4 {
			replay("HSET", func() error { _, err := s.HSet(args[1], args[2], args[3]); return err })
		}
	case "HDEL":
		if len(args) >= 3 {
			replay("HDEL", func() error { _, err := s.HDel(args[1], args[2:]...); return err })
		}
	case "INCR":
		if len(args) >= 2 {
			replay("INCR", func() error { _, err := s.Incr(args[1]); return err })
		}
	case "LPUSH":
		if len(args) >= 3 {
			replay("LPUSH", func() error { _, err := s.LPush(args[1], args[2:]...); return err })
		}
	case "RPUSH":
		if len(args) >= 3 {
			replay("RPUSH", func() error { _, err := s.RPush(args[1], args[2:]...); return err })
		}
	case "LPOP":
		if len(args) >= 2 {
			replay("LPOP", func() error { _, err := s.LPop(args[1]); return err })
		}
	case "RPOP":
		if len(args) >= 2 {
			replay("RPOP", func() error { _, err := s.RPop(args[1]); return err })
		}
	case "LTRIM":
		if len(args) >= 4 {
			start, _ := strconv.Atoi(args[2])
			stop, _ := strconv.Atoi(args[3])
			replay("LTRIM", func() error { return s.LTrim(args[1], start, stop) })
		}
	default:
		slog.Warn("aof replay: skipping unknown command", "command", args[0])
	}
}

// EnableAOF creates a new AOFWriter and attaches it to the store.
// Subsequent mutating operations will be logged to the AOF.
func (s *Store) EnableAOF(filename string, policy FsyncPolicy) error {
	writer, err := NewAOFWriter(filename, policy)
	if err != nil {
		return err
	}
	s.aof = writer
	slog.Info("aof persistence enabled", "path", filename, "fsync_policy", policy.String(), "component", "aof")
	return nil
}

// DisableAOF closes the current AOF writer and detaches it from the store.
func (s *Store) DisableAOF() error {
	if s.aof != nil {
		if err := s.aof.Close(); err != nil {
			return err
		}
		s.aof = nil
	}
	return nil
}
