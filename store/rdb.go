// Package store implements a sharded concurrent in-memory key-value store.
//
// RDB binary format (version 2):
//   - Magic bytes: "KACHE" (5 bytes)
//   - Version byte: 2 (1 byte); version 1 files remain readable
//   - Repeating entries until EOF:
//     key length    (uint32 BE)
//     key bytes
//     type byte     (0=string, 1=int64, 2=hash, 3=list)
//     value length  (uint32 BE)
//     value bytes
//     has_expiry    (1 byte: 0 or 1)
//     [expiry ns    (int64 BE) only if has_expiry == 1]
//     updated_at    (uint64 BE) — version 2 only; logical mutation timestamp
//
// Version 1 files have no updated_at field; entries loaded from them receive
// timestamp 0, so any journaled (AOF) mutation correctly supersedes them.
//
// Expiration is stored as an absolute Unix-nanosecond instant, which means a
// snapshot preserves each key's remaining TTL exactly.
package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"time"
)

const rdbMagic = "KACHE"
const rdbVersion = 2
const rdbVersionV1 = 1

// rdbErrSkipped signals that an entry's value type cannot be encoded in the
// RDB format. It is a control-flow sentinel, not a disk failure.
var rdbErrSkipped = errors.New("rdb: entry type not serializable")

// rdbEntry is an internal helper used during RDB serialization.
type rdbEntry struct {
	entry *Entry
	key   string
}

// rdbTmpPath returns the temp-file path for an atomic RDB save.
func rdbTmpPath(filename string) string {
	return filename + ".tmp." + strconv.Itoa(os.Getpid())
}

// SaveRDB writes the current store state to an RDB file using a custom binary
// format (see package docs). It iterates over shards progressively, acquiring
// a read lock on one shard at a time to avoid blocking writers across the
// entire store. Expired entries are skipped.
//
// The write goes to a temp file which is fsynced and then atomically renamed
// over the target, so a failed or partial save never corrupts the previous
// snapshot.
func (s *Store) SaveRDB(filename string) error {
	tmpPath := rdbTmpPath(filename)
	file, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("failed to create RDB temp file: %w", err)
	}

	abort := func(cause error) error {
		file.Close()
		if removeErr := os.Remove(tmpPath); removeErr != nil && !os.IsNotExist(removeErr) {
			slog.Warn("rdb save: failed to remove temp file", "path", tmpPath, "error", removeErr)
		}
		return cause
	}

	// Write header: magic bytes + version byte
	if _, err := file.Write([]byte(rdbMagic)); err != nil {
		return abort(fmt.Errorf("failed to write RDB header: %w", err))
	}
	if _, err := file.Write([]byte{rdbVersion}); err != nil {
		return abort(fmt.Errorf("failed to write RDB version: %w", err))
	}

	// Progressive shard-by-shard snapshot
	var allEntries []rdbEntry
	skippedUnsupported := 0
	for i := 0; i < NumShards; i++ {
		shard := s.shards[i]
		shard.mu.RLock()
		entries := make([]rdbEntry, 0, len(shard.data))
		for key, entry := range shard.data {
			if isExpired(entry.ExpiresAt) {
				continue
			}
			if !rdbSerializable(entry.Value) {
				skippedUnsupported++
				continue
			}
			entries = append(entries, rdbEntry{key: key, entry: entry})
		}
		shard.mu.RUnlock()
		allEntries = append(allEntries, entries...)
	}

	// Encode all entries
	for _, e := range allEntries {
		if err := writeEntry(file, e.key, e.entry); err != nil {
			if errors.Is(err, rdbErrSkipped) {
				skippedUnsupported++
				continue
			}
			return abort(fmt.Errorf("failed to write RDB entry: %w", err))
		}
	}

	if err := file.Sync(); err != nil {
		return abort(fmt.Errorf("failed to sync RDB temp file: %w", err))
	}
	if err := file.Close(); err != nil {
		return abort(fmt.Errorf("failed to close RDB temp file: %w", err))
	}

	if err := os.Rename(tmpPath, filename); err != nil {
		return fmt.Errorf("failed to rename RDB temp file: %w", err)
	}

	slog.Info("rdb snapshot saved",
		"keys", len(allEntries),
		"skipped_unsupported", skippedUnsupported,
		"path", filename,
		"component", "rdb")
	return nil
}

// rdbSerializable reports whether v is one of the value types the RDB format
// can encode. Entries failing this check are skipped before any bytes are
// written, so an unsupported type can never leave a half-written record that
// corrupts every entry following it.
func rdbSerializable(v interface{}) bool {
	switch v.(type) {
	case string, int64, *Hash, *List:
		return true
	default:
		return false
	}
}

// writeEntry serializes a single entry into the RDB stream. It returns
// rdbErrSkipped when the value type is not representable in the RDB format;
// the caller must treat that as "no bytes written", not as a fatal error.
func writeEntry(file *os.File, key string, entry *Entry) error {
	// Determine type and serialize value
	var typeByte byte
	var valueBytes []byte
	var err error

	switch v := entry.Value.(type) {
	case string:
		typeByte = 0
		valueBytes = []byte(v)
	case int64:
		typeByte = 1
		buf := make([]byte, 8)
		binary.BigEndian.PutUint64(buf, uint64(v))
		valueBytes = buf
	case *Hash:
		typeByte = 2
		valueBytes, err = serializeHash(v)
		if err != nil {
			return err
		}
	case *List:
		typeByte = 3
		elems := v.GetElements()
		buf := new(bytes.Buffer)
		if err := binary.Write(buf, binary.BigEndian, uint32(len(elems))); err != nil {
			return err
		}
		for _, e := range elems {
			eBytes := []byte(e)
			if err := binary.Write(buf, binary.BigEndian, uint32(len(eBytes))); err != nil {
				return err
			}
			buf.Write(eBytes)
		}
		valueBytes = buf.Bytes()
	default:
		// Unsupported type: skip without writing a single byte. The caller
		// filters these too; this guard keeps the invariant local as well.
		return rdbErrSkipped
	}

	// The value is encodable — only now begin emitting key bytes so a skipped
	// entry never leaves a half-written record on disk.
	if err := binary.Write(file, binary.BigEndian, uint32(len(key))); err != nil {
		return err
	}
	if _, err := file.WriteString(key); err != nil {
		return err
	}

	// Write type byte
	if _, err := file.Write([]byte{typeByte}); err != nil {
		return err
	}

	// Write value
	if err := binary.Write(file, binary.BigEndian, uint32(len(valueBytes))); err != nil {
		return err
	}
	if _, err := file.Write(valueBytes); err != nil {
		return err
	}

	// Write expiry (absolute Unix-nanosecond instant)
	if entry.ExpiresAt != nil {
		if _, err := file.Write([]byte{1}); err != nil {
			return err
		}
		if err := binary.Write(file, binary.BigEndian, entry.ExpiresAt.UnixNano()); err != nil {
			return err
		}
	} else {
		if _, err := file.Write([]byte{0}); err != nil {
			return err
		}
	}

	// Version 2: logical timestamp used for order-independent RDB/AOF merging.
	if err := binary.Write(file, binary.BigEndian, entry.UpdatedAt); err != nil {
		return err
	}

	return nil
}

func serializeHash(h *Hash) ([]byte, error) {
	fields := h.GetFields()
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.BigEndian, uint32(len(fields))); err != nil {
		return nil, err
	}
	for k, v := range fields {
		if err := binary.Write(buf, binary.BigEndian, uint32(len(k))); err != nil {
			return nil, err
		}
		if _, err := buf.WriteString(k); err != nil {
			return nil, err
		}
		if err := binary.Write(buf, binary.BigEndian, uint32(len(v))); err != nil {
			return nil, err
		}
		if _, err := buf.WriteString(v); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// LoadRDB loads the store state from an RDB file, validating the magic
// header and version byte. It supports both version 1 and version 2 files.
//
// Loading merges into the current dataset instead of wiping it: every entry
// carries a logical timestamp (version 1 entries get timestamp 0), and an
// entry is applied only when it is at least as new as the in-memory value and
// any recorded tombstone. Combined with LoadAOF's identical merge rule this
// makes the visible result independent of which persistence file is loaded
// first — an older snapshot value can never overwrite a newer journal value.
// Already-expired entries are skipped, so they cannot be resurrected.
func (s *Store) LoadRDB(filename string) error {
	file, err := os.Open(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to open RDB file: %w", err)
	}
	defer file.Close()

	// Read header
	header := make([]byte, 6)
	if _, err := io.ReadFull(file, header); err != nil {
		return fmt.Errorf("failed to read RDB header: %w", err)
	}
	if string(header[:5]) != rdbMagic {
		return fmt.Errorf("invalid RDB magic: %s", string(header[:5]))
	}
	version := header[5]
	if version != rdbVersionV1 && version != rdbVersion {
		return fmt.Errorf("unsupported RDB version: %d", version)
	}

	// Merge semantics stay active for the whole loading phase (which may
	// include an AOF replay and multiple RDB loads); EndLoading turns them off.
	s.loading = true

	// Read entries until EOF
	keyCount := 0
	skippedExpired := 0
	skippedStale := 0
	for {
		key, entry, err := readEntry(file, version)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("failed to read RDB entry: %w", err)
		}
		if entry == nil {
			break
		}

		if isExpired(entry.ExpiresAt) {
			skippedExpired++
			continue
		}

		shard := s.getShard(key)
		shard.mu.Lock()
		// mergePut replaces the entry only when the incoming timestamp wins;
		// pointer equality after the call tells us whether it was applied.
		s.mergePut(shard, key, entry)
		applied := shard.data[key] == entry
		shard.mu.Unlock()

		if applied {
			keyCount++
		} else {
			skippedStale++
		}
	}

	slog.Info("rdb file loaded",
		"keys", keyCount,
		"skipped_expired", skippedExpired,
		"skipped_stale", skippedStale,
		"version", version,
		"path", filename,
		"component", "rdb")
	return nil
}

func readEntry(file *os.File, version byte) (string, *Entry, error) {
	// Read key length
	var keyLen uint32
	if err := binary.Read(file, binary.BigEndian, &keyLen); err != nil {
		if errors.Is(err, io.EOF) {
			return "", nil, err
		}
		return "", nil, err
	}

	// Read key
	key := make([]byte, keyLen)
	if _, err := io.ReadFull(file, key); err != nil {
		return "", nil, err
	}

	// Read type byte
	typeByte := make([]byte, 1)
	if _, err := io.ReadFull(file, typeByte); err != nil {
		return "", nil, err
	}

	// Read value length
	var valueLen uint32
	if err := binary.Read(file, binary.BigEndian, &valueLen); err != nil {
		return "", nil, err
	}

	// Read value
	valueBytes := make([]byte, valueLen)
	if _, err := io.ReadFull(file, valueBytes); err != nil {
		return "", nil, err
	}

	var value interface{}
	switch typeByte[0] {
	case 0:
		value = string(valueBytes)
	case 1:
		if len(valueBytes) != 8 {
			return "", nil, fmt.Errorf("invalid int64 value length: %d", len(valueBytes))
		}
		value = int64(binary.BigEndian.Uint64(valueBytes))
	case 2:
		hash, err := deserializeHash(valueBytes)
		if err != nil {
			return "", nil, err
		}
		value = hash
	case 3: // List
		reader := bytes.NewReader(valueBytes)
		var numElems uint32
		if err := binary.Read(reader, binary.BigEndian, &numElems); err != nil {
			return "", nil, fmt.Errorf("failed to read list element count: %w", err)
		}
		list := NewList()
		for i := uint32(0); i < numElems; i++ {
			var elemLen uint32
			if err := binary.Read(reader, binary.BigEndian, &elemLen); err != nil {
				return "", nil, fmt.Errorf("failed to read list element length: %w", err)
			}
			elemBytes := make([]byte, elemLen)
			if _, err := io.ReadFull(reader, elemBytes); err != nil {
				return "", nil, fmt.Errorf("failed to read list element: %w", err)
			}
			list.elements = append(list.elements, string(elemBytes))
		}
		value = list
	default:
		return "", nil, fmt.Errorf("unknown type byte: %d", typeByte[0])
	}

	// Read has_expiry
	hasExpiry := make([]byte, 1)
	if _, err := io.ReadFull(file, hasExpiry); err != nil {
		return "", nil, err
	}

	var expiry *time.Time
	if hasExpiry[0] == 1 {
		var expiryNs int64
		if err := binary.Read(file, binary.BigEndian, &expiryNs); err != nil {
			return "", nil, err
		}
		t := time.Unix(0, expiryNs)
		expiry = &t
	}

	// Version 2 records carry the logical mutation timestamp.
	var updatedAt uint64
	if version == rdbVersion {
		if err := binary.Read(file, binary.BigEndian, &updatedAt); err != nil {
			return "", nil, err
		}
	}

	return string(key), &Entry{
		Value:     value,
		ExpiresAt: expiry,
		UpdatedAt: updatedAt,
	}, nil
}

func deserializeHash(data []byte) (*Hash, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("invalid hash data")
	}
	buf := bytes.NewReader(data)
	var numFields uint32
	if err := binary.Read(buf, binary.BigEndian, &numFields); err != nil {
		return nil, err
	}

	h := NewHash()
	for i := 0; i < int(numFields); i++ {
		var fkLen uint32
		if err := binary.Read(buf, binary.BigEndian, &fkLen); err != nil {
			return nil, err
		}
		fk := make([]byte, fkLen)
		if _, err := io.ReadFull(buf, fk); err != nil {
			return nil, err
		}
		var fvLen uint32
		if err := binary.Read(buf, binary.BigEndian, &fvLen); err != nil {
			return nil, err
		}
		fv := make([]byte, fvLen)
		if _, err := io.ReadFull(buf, fv); err != nil {
			return nil, err
		}
		h.Fields[string(fk)] = string(fv)
	}
	return h, nil
}
