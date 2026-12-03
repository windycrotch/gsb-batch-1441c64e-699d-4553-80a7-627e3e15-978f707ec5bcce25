package runner

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/perm"
	"github.com/qbitdevz/qbit-vault/internal/secret"
)

// MaxFiles is the most secret files one command may get.
const MaxFiles = 8

// RunSubdir is the directory under the vault home that holds the private run
// directories of commands that use secret files.
const RunSubdir = "run"

// Typed failures of the file injection. None contains a path or a value.
var (
	ErrTooManyFiles = errors.New("runner: too many secret files")
	ErrDuplicateEnv = errors.New("runner: environment variable named twice")
	ErrNoHome       = errors.New("runner: a vault home is required for secret files")
	ErrRunDir       = errors.New("runner: cannot create the private run directory")
)

// validateFiles checks the file entries and their names against env before
// anything is written.
func validateFiles(files, env map[string]secret.Secret, home string) error {
	if len(files) == 0 {
		return nil
	}
	if len(files) > MaxFiles {
		return ErrTooManyFiles
	}
	if home == "" {
		return ErrNoHome
	}
	seen := make(map[string]bool, len(files)+len(env))
	for n := range env {
		seen[envKey(n)] = true
	}
	for n := range files {
		if n == "" || strings.ContainsAny(n, "=\x00") {
			return ErrBadEnv
		}
		if seen[envKey(n)] {
			return ErrDuplicateEnv
		}
		seen[envKey(n)] = true
	}
	return nil
}

// runFiles is a private run directory with the files written into it.
type runFiles struct {
	dir   string
	paths []string
	env   []string // NAME=path, in file order
}

// writeRunFiles creates <home>/run/<random>/ owner-only and one owner-only
// file per entry, named by a counter. On failure it wipes and removes what it
// made; left reports that this cleanup failed too, so the
// caller can say so (the sweep removes it later).
func writeRunFiles(home string, files map[string]secret.Secret) (rf *runFiles, left bool, err error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, false, ErrRunDir
	}
	base := filepath.Join(home, RunSubdir)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, false, ErrRunDir
	}
	if err := perm.EnsureDir(base); err != nil {
		return nil, false, ErrRunDir
	}
	dir, err := filepath.Abs(filepath.Join(base, hex.EncodeToString(id[:])))
	if err != nil {
		return nil, false, ErrRunDir
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, false, ErrRunDir
	}
	rf = &runFiles{dir: dir}
	if err := perm.EnsureDir(dir); err != nil {
		return nil, !rf.cleanup(), ErrRunDir
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, n := range names {
		p := filepath.Join(dir, strconv.Itoa(i))
		rf.paths = append(rf.paths, p)
		rf.env = append(rf.env, n+"="+p)
		if err := writeFile(p, files[n]); err != nil {
			return nil, !rf.cleanup(), ErrRunDir
		}
	}
	return rf, false, nil
}

// writeFile is writeOne; tests replace it to make a write fail.
var writeFile = writeOne

// writeOne creates the file empty, makes it owner-only, and only then writes.
func writeOne(path string, v secret.Secret) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := perm.EnsureFile(path); err != nil {
		_ = f.Close()
		return err
	}
	raw := v.Reveal()
	defer clear(raw)
	buf := make([]byte, 0, len(raw)+1)
	defer func() { clear(buf) }()
	buf = append(buf, raw...)
	if len(buf) == 0 || buf[len(buf)-1] != '\n' {
		buf = append(buf, '\n')
	}
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// removePath removes a file or an empty directory; tests replace it to
// simulate a removal that keeps failing.
var removePath = os.Remove

// cleanup wipes and removes the files and the directory. A removal that still
// fails after one retry is left for the sweep; cleanup reports it as false.
func (rf *runFiles) cleanup() bool {
	if rf == nil {
		return true
	}
	return wipeDir(rf.dir)
}

// wipeDir overwrites every regular file in dir with zeros, syncs, removes it,
// then removes dir, retrying each removal once. It reports whether everything
// was removed.
func wipeDir(dir string) bool {
	ok := true
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			wipeFile(p, fi.Size())
		}
		if !removeRetry(p) {
			ok = false
		}
	}
	if !removeRetry(dir) {
		ok = false
	}
	return ok
}

func removeRetry(p string) bool {
	if removePath(p) == nil {
		return true
	}
	time.Sleep(20 * time.Millisecond)
	err := removePath(p)
	return err == nil || os.IsNotExist(err)
}

func wipeFile(path string, size int64) {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	zero := make([]byte, 4096)
	for left := size; left > 0; {
		n := int64(len(zero))
		if left < n {
			n = left
		}
		if _, err := f.Write(zero[:n]); err != nil {
			break
		}
		left -= n
	}
	_ = f.Sync()
	_ = f.Close()
}

// staleRunDirs lists the run directories under <home>/run older than maxAge at
// now and counts the younger ones (a command may still be running there).
// Entries that are not directories, and symlinks, are ignored. A missing run
// directory is none.
func staleRunDirs(home string, maxAge time.Duration, now time.Time) (stale []string, fresh int, err error) {
	base := filepath.Join(home, RunSubdir)
	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, errors.New("runner: cannot read the run directory")
	}
	for _, e := range entries {
		p := filepath.Join(base, e.Name())
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			continue
		}
		if now.Sub(fi.ModTime()) > maxAge {
			stale = append(stale, p)
		} else {
			fresh++
		}
	}
	return stale, fresh, nil
}

// RunDirs counts the run directories under <home>/run: stale ones, whose last
// change is older than maxAge at now (left over by a command that did not
// finish), and fresh ones (possibly in use). It removes nothing.
func RunDirs(home string, maxAge time.Duration, now time.Time) (stale, fresh int, err error) {
	dirs, fresh, err := staleRunDirs(home, maxAge, now)
	return len(dirs), fresh, err
}

// SweepRunDirs removes the stale run directories (see RunDirs), wiping their
// files first. It returns how many directories it removed.
func SweepRunDirs(home string, maxAge time.Duration, now time.Time) (int, error) {
	dirs, _, err := staleRunDirs(home, maxAge, now)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, p := range dirs {
		wipeDir(p)
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			removed++
		}
	}
	return removed, nil
}
