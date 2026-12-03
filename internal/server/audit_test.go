package server

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// A6: a plain http:// public origin for a non-loopback host is refused at
// startup, the same rule remote.NewClient applies.
func TestNewRefusesPlainHTTPForPublicHost(t *testing.T) {
	for _, u := range []string{"http://vault.example.test", "http://203.0.113.9:8080"} {
		if _, err := New(Config{Data: t.TempDir(), PublicURL: u}); err == nil {
			t.Errorf("New accepted %s", u)
		}
	}
	for _, u := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080", "https://vault.example.test"} {
		if _, err := New(Config{Data: t.TempDir(), PublicURL: u}); err != nil {
			t.Errorf("New refused %s: %v", u, err)
		}
	}
}

// A13: two accounts created at once with one device id: exactly one wins.
func TestConcurrentCreateAccountSameDeviceIDOneWins(t *testing.T) {
	s, c := newServer(t)
	d := newDev("dsame")
	const n = 8
	invites := make([]string, n)
	for i := range invites {
		inv, err := s.Invite(24 * time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		invites[i] = inv
	}
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("%032x", i+1)
			cl := &client{t: t, base: c.base}
			codes[i], _ = cl.do("POST", "/v1/accounts", map[string]any{
				"invite": invites[i], "account_id": id,
				"device":       map[string]any{"id": d.id, "sign_pub": b64(d.pub), "box_pub": b64(make([]byte, 32))},
				"recovery":     map[string]any{"lookup_id": fmt.Sprintf("lk%d", i), "auth": b64([]byte("TESTSECRET_auth_secret_32_bytes!")), "envelope": "{}"},
				"key_envelope": "{}",
				"vault":        object(id, 1, 1),
			})
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, code := range codes {
		if code == 200 {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("%d accounts created with one device id, want exactly 1 (codes %v)", ok, codes)
	}
}

// A14: a device that deleted itself is told device_revoked on its next login.
func TestDeleteSelfMarksTheDeviceRevoked(t *testing.T) {
	s, c := newServer(t)
	d := newDev("d1")
	register(t, s, c, d)
	login(t, c, d)
	if code, _ := c.do("DELETE", "/v1/devices/self", nil); code != 200 {
		t.Fatalf("delete self: %d", code)
	}
	code, m := c.do("POST", "/v1/auth/challenge", map[string]any{"device_id": d.id})
	if code != 403 || errCode(m) != "device_revoked" {
		t.Fatalf("next login: %d %v", code, m)
	}
}

// A15: a retried putVersion overwrites an orphaned version file.
func TestPutVersionOverwritesAnOrphan(t *testing.T) {
	st := &store{dir: t.TempDir()}
	if err := st.putVersion("acc", 2, "orphan"); err != nil {
		t.Fatal(err)
	}
	if err := st.putVersion("acc", 2, "retry"); err != nil {
		t.Fatal(err)
	}
	if b, err := st.getVersion("acc", 2); err != nil || b != "retry" {
		t.Fatalf("version 2 = %q, %v", b, err)
	}
}
