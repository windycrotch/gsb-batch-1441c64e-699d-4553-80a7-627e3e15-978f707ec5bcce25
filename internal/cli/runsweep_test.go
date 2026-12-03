package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/broker"
)

// leftoverRun makes <home>/run/<name>/0 holding a fixture, last changed at mod.
func (w *world) leftoverRun(name string, mod time.Time) string {
	w.t.Helper()
	d := filepath.Join(w.home, "run", name)
	if err := os.MkdirAll(d, 0o700); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "0"), []byte("TESTSECRET_leftover\n"), 0o600); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Chtimes(d, mod, mod); err != nil {
		w.t.Fatal(err)
	}
	return d
}

func TestRunSweepAgeIsTheLongestJobPlusTenMinutes(t *testing.T) {
	if want := time.Duration(broker.MaxTimeoutMS)*time.Millisecond + 10*time.Minute; runSweepAge != want {
		t.Fatalf("runSweepAge = %v, want %v", runSweepAge, want)
	}
	if runSweepAge < maxExecTimeout+10*time.Minute {
		t.Fatalf("runSweepAge %v is shorter than the longest exec", runSweepAge)
	}
}

// A command that opens the vault removes the leftovers of a crash and leaves
// the run directories of commands that may still be running.
func TestOpeningTheVaultSweepsOldRunDirectories(t *testing.T) {
	w := newWorld(t)
	old := w.leftoverRun("00old", time.Now().Add(-runSweepAge-time.Hour))
	fresh := w.leftoverRun("11fresh", time.Now().Add(-time.Minute))
	if code, out, errs := w.run("", "--json", "list"); code != 0 {
		t.Fatalf("list: code=%d out=%q err=%q", code, out, errs)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the old run directory is still there: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("a fresh run directory was removed: %v", err)
	}
	if hits := fixtureFilesUnder(t, filepath.Join(w.home, "run", "00old")); len(hits) != 0 {
		t.Fatal("old fixture still on disk")
	}
}

// A sweep that cannot run never fails the command.
func TestSweepFailureNeverFailsTheCommand(t *testing.T) {
	w := newWorld(t)
	if err := os.WriteFile(filepath.Join(w.home, "run"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := w.run("", "--json", "list"); code != 0 {
		t.Fatalf("list: code=%d out=%q err=%q", code, out, errs)
	}
}

func TestDoctorReportsRunDirectories(t *testing.T) {
	w := newWorld(t)
	check := func() (status, detail string) {
		_, out, _ := w.run("", "--json", "doctor")
		var body struct {
			Checks []struct{ Name, Status, Detail string }
		}
		if err := json.Unmarshal([]byte(out), &body); err != nil {
			t.Fatalf("doctor json: %v %q", err, out)
		}
		for _, c := range body.Checks {
			if c.Name == "run" {
				return c.Status, c.Detail
			}
		}
		t.Fatalf("no run check in %q", out)
		return
	}
	if st, d := check(); st != "ok" || d != "none" {
		t.Fatalf("empty: %s %q", st, d)
	}
	w.leftoverRun("fresh", time.Now().Add(-time.Minute))
	if st, d := check(); st != "ok" || d != "1 in use" {
		t.Fatalf("fresh: %s %q", st, d)
	}
	old := w.leftoverRun("stale", time.Now().Add(-runSweepAge-time.Hour))
	st, d := check()
	if st != "warn" || !strings.HasPrefix(d, "1 left over") {
		t.Fatalf("stale: %s %q", st, d)
	}
	// doctor only reports: the leftover is still there until a command that opens the vault.
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("doctor removed the leftover: %v", err)
	}
	w.mustRun("", "--json", "list")
	if st, d := check(); st != "ok" || d != "1 in use" {
		t.Fatalf("after the sweep: %s %q", st, d)
	}
}
