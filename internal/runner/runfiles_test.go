package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/perm"
	"github.com/qbitdevz/qbit-vault/internal/secret"
)

const fileFixture = "TESTSECRET_file_content"

func fileSpec(t *testing.T, home string, files map[string]secret.Secret) Spec {
	t.Helper()
	var list []secret.Secret
	for _, v := range files {
		list = append(list, v)
	}
	return Spec{Command: self(t), Files: files, Home: home, Redactor: redactorFor(t, list...), Timeout: time.Minute}
}

func runDirs(t *testing.T, home string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(home, "run"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, filepath.Join(home, "run", e.Name()))
	}
	return out
}

// noFixtureUnder fails when any file under home still holds a fixture.
func noFixtureUnder(t *testing.T, home string) {
	t.Helper()
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("TESTSECRET_")) {
				t.Errorf("a fixture is left on disk under home (%s)", d.Name())
			}
		}
		return nil
	})
}

func assertGone(t *testing.T, home string) {
	t.Helper()
	if left := runDirs(t, home); len(left) != 0 {
		t.Errorf("run directories left: %d", len(left))
	}
	noFixtureUnder(t, home)
}

func TestFilesContentAndTrailingNewline(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"no newline":   {fileFixture, fileFixture + "\n"},
		"has newline":  {fileFixture + "\n", fileFixture + "\n"},
		"two newlines": {fileFixture + "\n\n", fileFixture + "\n\n"},
		"multiline":    {"TESTSECRET_a\nTESTSECRET_b", "TESTSECRET_a\nTESTSECRET_b\n"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			helper(t, "filehash", "QBV_KEY")
			s := fileSpec(t, home, map[string]secret.Secret{"QBV_KEY": secret.New("KEY", []byte(tc.in))})
			res, err := Run(context.Background(), s)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("run: %v exit %d", err, res.ExitCode)
			}
			sum := sha256.Sum256([]byte(tc.want))
			want := fmt.Sprintf("%d %s", len(tc.want), hex.EncodeToString(sum[:]))
			if strings.TrimSpace(res.Stdout) != want {
				t.Fatalf("child saw %q, want %q", strings.TrimSpace(res.Stdout), want)
			}
			assertGone(t, home)
		})
	}
}

func TestFilesExistWhileChildRunsAndAreOwnerOnly(t *testing.T) {
	home := t.TempDir()
	helper(t, "filehash", "QBV_KEY")
	s := fileSpec(t, home, map[string]secret.Secret{
		"QBV_KEY":  secret.New("KEY", []byte(fileFixture)),
		"QBV_KEY2": secret.New("KEY2", []byte(fileFixture+"_2")),
	})
	checked := false
	s.OnStart = func() {
		dirs := runDirs(t, home)
		if len(dirs) != 1 {
			t.Errorf("want one run dir, got %d", len(dirs))
			return
		}
		if len(filepath.Base(dirs[0])) != 32 {
			t.Errorf("run dir name is not 128-bit hex: %q", filepath.Base(dirs[0]))
		}
		if ok, d := perm.Check(dirs[0]); !ok {
			t.Errorf("run dir not owner-only: %s", d)
		}
		files, _ := os.ReadDir(dirs[0])
		if len(files) != 2 {
			t.Errorf("want 2 files, got %d", len(files))
		}
		for _, f := range files {
			if f.Name() != "0" && f.Name() != "1" {
				t.Errorf("file name is not a counter: %q", f.Name())
			}
			if ok, d := perm.Check(filepath.Join(dirs[0], f.Name())); !ok {
				t.Errorf("file not owner-only: %s", d)
			}
		}
		checked = true
	}
	if _, err := Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("OnStart did not run")
	}
	assertGone(t, home)
}

func TestFilesEnvHoldsAbsolutePath(t *testing.T) {
	home := t.TempDir()
	helper(t, "env", "QBV_KEY")
	s := fileSpec(t, home, map[string]secret.Secret{"QBV_KEY": secret.New("KEY", []byte(fileFixture))})
	res, err := Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(strings.TrimPrefix(res.Stdout, "QBV_KEY="))
	if !filepath.IsAbs(got) || !strings.HasPrefix(filepath.Clean(got), filepath.Join(home, "run")) {
		t.Fatalf("env value is not an absolute path under home/run: %q", got)
	}
	if strings.Contains(filepath.Base(got), "KEY") {
		t.Fatal("file name carries the secret name")
	}
	assertGone(t, home)
}

func TestFilesCleanupOnEveryEndPath(t *testing.T) {
	t.Run("non-zero exit", func(t *testing.T) {
		home := t.TempDir()
		helper(t, "exit", "5")
		res, err := Run(context.Background(), fileSpec(t, home, map[string]secret.Secret{"QBV_KEY": secret.New("K", []byte(fileFixture))}))
		if err != nil || res.ExitCode != 5 {
			t.Fatalf("exit %d err %v", res.ExitCode, err)
		}
		assertGone(t, home)
	})
	t.Run("timeout", func(t *testing.T) {
		home := t.TempDir()
		helper(t, "sleep", "")
		s := fileSpec(t, home, map[string]secret.Secret{"QBV_KEY": secret.New("K", []byte(fileFixture))})
		s.Timeout = 300 * time.Millisecond
		res, err := Run(context.Background(), s)
		if err != nil || !res.TimedOut {
			t.Fatalf("timedOut=%v err=%v", res.TimedOut, err)
		}
		assertGone(t, home)
	})
	t.Run("cancel", func(t *testing.T) {
		home := t.TempDir()
		helper(t, "sleep", "")
		s := fileSpec(t, home, map[string]secret.Secret{"QBV_KEY": secret.New("K", []byte(fileFixture))})
		ctx, cancel := context.WithCancel(context.Background())
		s.OnStart = func() { time.AfterFunc(200*time.Millisecond, cancel) }
		if _, err := Run(ctx, s); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		assertGone(t, home)
	})
	t.Run("start failure", func(t *testing.T) {
		home := t.TempDir()
		s := fileSpec(t, home, map[string]secret.Secret{"QBV_KEY": secret.New("K", []byte(fileFixture))})
		s.Dir = filepath.Join(home, "no-such-dir")
		res, err := Run(context.Background(), s)
		if !errors.Is(err, ErrStart) || res.Started {
			t.Fatalf("started=%v err=%v", res.Started, err)
		}
		assertGone(t, home)
	})
}

func TestFilesCleanupNeverReports(t *testing.T) {
	// A missing directory and a nil receiver: cleanup must neither panic nor fail.
	(&runFiles{dir: filepath.Join(t.TempDir(), "missing")}).cleanup()
	(*runFiles)(nil).cleanup()
}

func TestWipeFileZeroesContent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "0")
	if err := os.WriteFile(p, []byte(fileFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	wipeFile(p, int64(len(fileFixture)))
	b, _ := os.ReadFile(p)
	if len(b) != len(fileFixture) || strings.Trim(string(b), "\x00") != "" {
		t.Fatalf("file not zeroed: %q", b)
	}
}

func TestFilesValidationWritesNothing(t *testing.T) {
	v := secret.New("K", []byte(fileFixture))
	many := map[string]secret.Secret{}
	for i := 0; i < MaxFiles+1; i++ {
		many[fmt.Sprintf("QBV_K%d", i)] = v
	}
	tests := map[string]struct {
		mut  func(*Spec)
		want error
	}{
		"bad name":    {func(s *Spec) { s.Files = map[string]secret.Secret{"A=B": v} }, ErrBadEnv},
		"empty name":  {func(s *Spec) { s.Files = map[string]secret.Secret{"": v} }, ErrBadEnv},
		"too many":    {func(s *Spec) { s.Files = many }, ErrTooManyFiles},
		"also in env": {func(s *Spec) { s.Env = map[string]secret.Secret{"QBV_K": v} }, ErrDuplicateEnv},
		"no home":     {func(s *Spec) { s.Home = "" }, ErrNoHome},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			s := fileSpec(t, home, map[string]secret.Secret{"QBV_K": v})
			tc.mut(&s)
			if _, err := Run(context.Background(), s); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(home, "run")); err == nil {
				t.Fatal("something was written before validation failed")
			}
		})
	}
	t.Run("eight is fine", func(t *testing.T) {
		home := t.TempDir()
		eight := map[string]secret.Secret{}
		for i := 0; i < MaxFiles; i++ {
			eight[fmt.Sprintf("QBV_K%d", i)] = v
		}
		helper(t, "exit", "0")
		if _, err := Run(context.Background(), fileSpec(t, home, eight)); err != nil {
			t.Fatal(err)
		}
		assertGone(t, home)
	})
}

func TestSweepRunDirs(t *testing.T) {
	home := t.TempDir()
	mk := func(name string, age time.Duration) string {
		d := filepath.Join(home, "run", name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "0"), []byte(fileFixture+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-age)
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
		return d
	}
	oldDir := mk("old", 3*time.Hour)
	freshDir := mk("fresh", time.Minute)
	n, err := SweepRunDirs(home, time.Hour, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("removed %d, err %v", n, err)
	}
	if _, err := os.Stat(oldDir); err == nil {
		t.Error("old run dir kept")
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Error("fresh run dir removed")
	}
	if n, err := SweepRunDirs(t.TempDir(), time.Hour, time.Now()); err != nil || n != 0 {
		t.Fatalf("no run dir: %d %v", n, err)
	}
	if _, err := SweepRunDirs(home, time.Hour, time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	assertGone(t, home)
}

func TestRunDirsCountsStaleAndFresh(t *testing.T) {
	home := t.TempDir()
	mk := func(name string, age time.Duration) {
		d := filepath.Join(home, "run", name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-age)
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}
	mk("a", 3*time.Hour)
	mk("b", 4*time.Hour)
	mk("c", time.Minute)
	if err := os.WriteFile(filepath.Join(home, "run", "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale, fresh, err := RunDirs(home, time.Hour, time.Now())
	if err != nil || stale != 2 || fresh != 1 {
		t.Fatalf("stale=%d fresh=%d err=%v", stale, fresh, err)
	}
	if s, f, err := RunDirs(t.TempDir(), time.Hour, time.Now()); err != nil || s != 0 || f != 0 {
		t.Fatalf("no run dir: %d %d %v", s, f, err)
	}
}

func TestRunReportsCleanupFailure(t *testing.T) {
	home := t.TempDir()
	helper(t, "env", "")
	old := removePath
	removePath = func(string) error { return errors.New("denied") }
	res, err := Run(context.Background(), fileSpec(t, home, map[string]secret.Secret{"KUBECONFIG": secret.New("F", []byte(fileFixture))}))
	removePath = old
	if err != nil || !res.Started {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !res.CleanupFailed {
		t.Fatal("CleanupFailed not set")
	}
	if strings.Contains(res.Stdout+res.Stderr, fileFixture) {
		t.Fatal("fixture in output")
	}
	// The failure is left for the sweep, which removes it.
	if _, err := SweepRunDirs(home, 0, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	assertGone(t, home)

	res, err = Run(context.Background(), fileSpec(t, home, map[string]secret.Secret{"KUBECONFIG": secret.New("F", []byte(fileFixture))}))
	if err != nil || res.CleanupFailed {
		t.Fatalf("clean run: res=%+v err=%v", res, err)
	}
}

// A write that fails partway is cleaned up; when that cleanup fails too, the
// Result says so (the sweep removes the leftover later).
func TestRunReportsCleanupFailureAfterAFailedWrite(t *testing.T) {
	home := t.TempDir()
	helper(t, "env", "")
	oldW, oldR := writeFile, removePath
	t.Cleanup(func() { writeFile, removePath = oldW, oldR })
	n := 0
	writeFile = func(p string, v secret.Secret) error {
		if n++; n == 2 {
			return errors.New("disk full")
		}
		return oldW(p, v)
	}
	two := map[string]secret.Secret{"A_FILE": secret.New("A", []byte(fileFixture)), "B_FILE": secret.New("B", []byte(fileFixture))}

	removePath = func(string) error { return errors.New("denied") }
	res, err := Run(context.Background(), fileSpec(t, home, two))
	if !errors.Is(err, ErrRunDir) || res.Started || !res.CleanupFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	removePath = oldR
	if _, err := SweepRunDirs(home, 0, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	assertGone(t, home)

	n = 0
	res, err = Run(context.Background(), fileSpec(t, home, two))
	if !errors.Is(err, ErrRunDir) || res.CleanupFailed {
		t.Fatalf("cleanup worked: res=%+v err=%v", res, err)
	}
	assertGone(t, home)
}
