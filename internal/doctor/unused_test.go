package doctor

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/qbitdevz/qbit-vault/internal/hosts"
	"github.com/qbitdevz/qbit-vault/internal/secret"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

func unusedReport(t *testing.T, open func() (Opened, error)) Report {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	if _, err := vault.Init(home, vault.NewID(), secret.New("key", bytes.Repeat([]byte{7}, 32))); err != nil {
		t.Fatal(err)
	}
	return Run(Inputs{Home: home, Env: hosts.Env{VaultHome: home, UserHome: home}, Open: open})
}

func find(r Report, name string) (Check, bool) {
	for _, c := range r.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return Check{}, false
}

func TestUnusedCheckIsInformational(t *testing.T) {
	r := unusedReport(t, func() (Opened, error) {
		return Opened{Keychain: "os", UnusedDetail: "2 not used for 90+ days on this device: A (global), B (shop)"}, nil
	})
	c, ok := find(r, "unused")
	if !ok || c.Status != OK || c.Detail != "2 not used for 90+ days on this device: A (global), B (shop)" {
		t.Fatalf("check = %+v ok=%v", c, ok)
	}
}

func TestUnusedCheckIsAbsentWhenTheVaultIsLockedOrNothingToSay(t *testing.T) {
	r := unusedReport(t, func() (Opened, error) { return Opened{}, ErrLocked })
	if _, ok := find(r, "unused"); ok {
		t.Fatal("a locked vault reports unused secrets")
	}
	r = unusedReport(t, func() (Opened, error) { return Opened{Keychain: "os"}, nil })
	if _, ok := find(r, "unused"); ok {
		t.Fatal("an empty detail adds a check")
	}
}
