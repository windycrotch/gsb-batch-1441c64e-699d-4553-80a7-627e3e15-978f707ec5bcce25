package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const movedHintFmt = "hint: project secrets \"shop-api\" were saved for a folder that no longer exists and match this repository; run 'qbit-vault relink %s .'\n"

// movedWorld has a project layer saved for originA at a folder that is then
// deleted, and a new checkout of the same origin elsewhere (the cwd).
func movedWorld(t *testing.T) (w *world, oldRoot, newRepo string) {
	t.Helper()
	w = newWorld(t)
	w.setOrigin(originA)
	w.inRepo()
	w.mustRun(fxVal, "set", "DB", "--project", "--stdin")
	oldRoot = w.root
	w.outRepo()
	if err := os.RemoveAll(filepath.Join(w.repo, ".git")); err != nil {
		t.Fatal(err)
	}
	newRepo = filepath.Join(filepath.Dir(w.outside), "moved", "shop-api")
	if err := os.MkdirAll(filepath.Join(newRepo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := "[remote \"origin\"]\n\turl = " + originA + "\n"
	if err := os.WriteFile(filepath.Join(newRepo, ".git", "config"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(newRepo)
	return w, oldRoot, newRepo
}

// TestListSuggestsRelinkForAMovedFolder covers S2: a hint on stderr in human
// mode only, never an automatic relink.
func TestListSuggestsRelinkForAMovedFolder(t *testing.T) {
	w, oldRoot, _ := movedWorld(t)
	hint := strings.Replace(movedHintFmt, "%s", oldRoot, 1)
	for _, args := range [][]string{{"list"}, {"list", "--layer", "all"}, {"list", "--layer", "global"}} {
		code, _, errs := w.run("", args...)
		if code != 0 || errs != hint {
			t.Fatalf("%v: code=%d err=%q want %q", args, code, errs, hint)
		}
	}
	if _, _, errs := w.run("", "--json", "list"); errs != "" {
		t.Fatalf("json mode printed the hint: %q", errs)
	}
	_, _, raw := w.broker("list", envelope("list", w.repo, ""))
	if strings.Contains(raw, "relink") || strings.Contains(raw, "no longer exists") {
		t.Fatalf("broker list mentions the move: %s", raw)
	}
	// Never automatic: the layer is still bound to the old root.
	if out := w.mustRun("", "list"); out != "no secrets\n" {
		t.Fatalf("list linked something: %q", out)
	}
}

func TestMovedHintStaysSilentWhenNotSure(t *testing.T) {
	t.Run("the old folder still exists", func(t *testing.T) {
		w := newWorld(t)
		w.setOrigin(originA)
		w.inRepo()
		w.mustRun(fxVal, "set", "DB", "--project", "--stdin")
		other := w.mkRepo("copy")
		cfg := "[remote \"origin\"]\n\turl = " + originA + "\n"
		if err := os.WriteFile(filepath.Join(other, ".git", "config"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(other)
		if _, _, errs := w.run("", "list"); errs != "" {
			t.Fatalf("err=%q", errs)
		}
	})
	t.Run("no origin", func(t *testing.T) {
		w, _, newRepo := movedWorld(t)
		if err := os.WriteFile(filepath.Join(newRepo, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, errs := w.run("", "list"); errs != "" {
			t.Fatalf("err=%q", errs)
		}
	})
	t.Run("the repository already has its own layer", func(t *testing.T) {
		w, _, _ := movedWorld(t)
		w.mustRun(fxVal, "set", "OWN", "--project", "--stdin")
		if _, _, errs := w.run("", "list"); errs != "" {
			t.Fatalf("err=%q", errs)
		}
	})
	t.Run("several layers match", func(t *testing.T) {
		w, _, _ := movedWorld(t)
		// A second dead layer for the same origin.
		second := filepath.Join(filepath.Dir(w.outside), "second", "shop-api")
		if err := os.MkdirAll(filepath.Join(second, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := "[remote \"origin\"]\n\turl = " + originA + "\n"
		if err := os.WriteFile(filepath.Join(second, ".git", "config"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		here, _ := os.Getwd()
		t.Chdir(second)
		w.mustRun(fxVal, "set", "DB2", "--project", "--stdin")
		t.Chdir(here)
		w.outRepo()
		if err := os.RemoveAll(filepath.Join(second, ".git")); err != nil {
			t.Fatal(err)
		}
		t.Chdir(here)
		if _, _, errs := w.run("", "list"); errs != "" {
			t.Fatalf("err=%q", errs)
		}
	})
}
