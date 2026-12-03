package server

import (
	"bytes"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func createBody(t *testing.T, s *Server, d dev, account, lookup string) map[string]any {
	t.Helper()
	inv, err := s.Invite(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"invite": inv, "account_id": account,
		"device":       map[string]any{"id": d.id, "sign_pub": b64(d.pub), "box_pub": b64(make([]byte, 32))},
		"recovery":     map[string]any{"lookup_id": lookup, "auth": b64([]byte("TESTSECRET_auth_secret_32_bytes!")), "envelope": "{}"},
		"key_envelope": "{}",
		"vault":        object(account, 1, 1),
	}
}

// A later failure (the recovery-lookup write) after the account was saved must
// not unindex the device the saved account lists.
func TestCreateAccountLateFailureKeepsDeviceIndexed(t *testing.T) {
	s, c := newServer(t)
	d := newDev("dlate")
	// A directory where the lookup file goes makes that write fail.
	if err := os.MkdirAll(s.st.path("recovery", hash("lkfail")), 0o700); err != nil {
		t.Fatal(err)
	}
	code, _ := c.do("POST", "/v1/accounts", createBody(t, s, d, acct, "lkfail"))
	if code != 500 {
		t.Fatalf("create: %d, want 500 from the failing lookup write", code)
	}
	if _, err := os.Stat(s.st.path("accounts", acct, "account.json")); err != nil {
		t.Fatalf("the account was not saved: %v", err)
	}
	login(t, c, d)
}

// An index entry whose account record does not exist (a crash between the
// claim and the save) is free.
func TestClaimDeviceTakesOverStaleIndexEntry(t *testing.T) {
	s, c := newServer(t)
	d := newDev("dstale")
	if err := s.st.indexDevice(d.id, "ffffffffffffffffffffffffffffffff"); err != nil {
		t.Fatal(err)
	}
	if code, m := c.do("POST", "/v1/accounts", createBody(t, s, d, acct, "lkstale")); code != 200 {
		t.Fatalf("create over a stale entry: %d %v", code, m)
	}
	login(t, c, d)
}

// A live entry (account exists) is still taken.
func TestClaimDeviceRefusesLiveIndexEntry(t *testing.T) {
	s, c := newServer(t)
	d := newDev("dlive")
	register(t, s, c, d)
	if s.st.claimDevice(d.id, "ffffffffffffffffffffffffffffffff") {
		t.Fatal("claimed a device held by an existing account")
	}
}

// One warning, once per process, when X-Forwarded-For arrives with no trusted proxy.
func TestWarnsOnceWhenBehindProxyWithoutTrust(t *testing.T) {
	var log bytes.Buffer
	dir := t.TempDir()
	s, err := New(Config{Data: dir, PublicURL: origin, Now: time.Now, Log: &syncWriter{b: &log}})
	if err != nil {
		t.Fatal(err)
	}
	c := httpClient(t, s)
	for i := 0; i < 3; i++ {
		c.do("GET", "/healthz", nil, "X-Forwarded-For", "203.0.113.77")
	}
	out := log.String()
	if n := strings.Count(out, "QBV_SERVER_TRUST_PROXY=1"); n != 1 {
		t.Fatalf("%d warnings, want 1:\n%s", n, out)
	}
	for _, bad := range []string{"203.0.113.77", "X-Forwarded-For: "} {
		if strings.Contains(out, bad) {
			t.Fatalf("log holds %q", bad)
		}
	}
}

func TestNoWarningWithTrustProxyOrWithoutHeader(t *testing.T) {
	var log bytes.Buffer
	s, err := New(Config{Data: t.TempDir(), PublicURL: origin, Now: time.Now, TrustProxy: 1, Log: &syncWriter{b: &log}})
	if err != nil {
		t.Fatal(err)
	}
	httpClient(t, s).do("GET", "/healthz", nil, "X-Forwarded-For", "203.0.113.77")
	s2, _ := New(Config{Data: t.TempDir(), PublicURL: origin, Now: time.Now, Log: &syncWriter{b: &log}})
	httpClient(t, s2).do("GET", "/healthz", nil)
	if strings.Contains(log.String(), "TRUST_PROXY") {
		t.Fatalf("unexpected warning:\n%s", log.String())
	}
}

type syncWriter struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func httpClient(t *testing.T, s *Server) *client {
	t.Helper()
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &client{t: t, base: ts.URL}
}
