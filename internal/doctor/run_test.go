package doctor

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/hosts"
	"github.com/qbitdevz/qbit-vault/internal/secret"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

func runWith(t *testing.T, home string, setup func(home string), now time.Time, age time.Duration) Report {
	t.Helper()
	if _, err := vault.Init(home, vault.NewID(), secret.New("key", bytes.Repeat([]byte{7}, 32))); err != nil {
		t.Fatal(err)
	}
	setup(home)
	return Run(Inputs{Home: home, Env: hosts.Env{VaultHome: home, UserHome: home}, RunMaxAge: age, Now: func() time.Time { return now },
		Open: func() (Opened, error) { return Opened{Keychain: "os"}, nil }})
}

func TestRunCheck(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	age := 70 * time.Minute
	mkdir := func(home, name string, mod time.Time) {
		d := filepath.Join(home, "run", name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "0"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(d, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name       string
		setup      func(home string)
		status     Status
		detail     string
		wantAbsent bool
	}{
		{"no run dir", func(string) {}, OK, "none", false},
		{"empty run dir", func(h string) { _ = os.MkdirAll(filepath.Join(h, "run"), 0o700) }, OK, "none", false},
		{"two in use", func(h string) {
			mkdir(h, "a", now.Add(-time.Minute))
			mkdir(h, "b", now.Add(-69*time.Minute))
		}, OK, "2 in use", false},
		{"leftovers", func(h string) {
			mkdir(h, "a", now.Add(-time.Minute))
			mkdir(h, "b", now.Add(-71*time.Minute))
			mkdir(h, "c", now.Add(-5*time.Hour))
		}, Warn, "2 left over by a command that did not finish (the next command that opens the vault removes them); 1 in use", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			r := runWith(t, home, tc.setup, now, age)
			c, ok := find(r, "run")
			if !ok || c.Status != tc.status || c.Detail != tc.detail {
				t.Fatalf("check = %+v ok=%v", c, ok)
			}
			if tc.status == Warn && r.OK {
				t.Fatal("a leftover must make the report unhealthy")
			}
		})
	}
}
