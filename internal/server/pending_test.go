package server

import (
	"os"
	"testing"
)

const otherAcct = "fedcba9876543210fedcba9876543210"

// isPending reports whether a request in this process still holds a claim on
// device (test-only view of store.pendingDev).
func (s *store) isPending(device string) bool {
	s.devMu.Lock()
	defer s.devMu.Unlock()
	return s.pendingDev[device]
}

// A claim whose account is not saved yet looks stale on disk (no account
// record); a second claim must still be refused, not take it over.
func TestPendingClaimIsNotTakenOverAsStale(t *testing.T) {
	s, _ := newServer(t)
	const d = "dpending"
	if !s.st.claimDevice(d, acct) {
		t.Fatal("first claim refused")
	}
	if !s.st.isPending(d) {
		t.Fatal("first claim is not marked pending")
	}
	if s.st.claimDevice(d, otherAcct) {
		t.Fatal("second claim took over a pending claim")
	}
	if got, _ := s.st.accountOfDevice(d); got != acct {
		t.Fatalf("index entry is %q, want the first claimant %q", got, acct)
	}
}

// Settling after the account save releases the mark: the device logs in, and
// the entry is judged by its account record from then on (live: refused;
// record gone: free), never as pending forever.
func TestSettleReleasesPendingClaim(t *testing.T) {
	s, c := newServer(t)
	d := newDev("dsettle")
	register(t, s, c, d) // createAccount: claim, save, settle
	if s.st.isPending(d.id) {
		t.Fatal("device still pending after the account was saved")
	}
	login(t, c, d)
	if s.st.claimDevice(d.id, otherAcct) {
		t.Fatal("claimed a device held by a live account")
	}
	// Were the mark still set, this claim would be refused as pending.
	if err := os.Remove(s.st.path("accounts", acct, "account.json")); err != nil {
		t.Fatal(err)
	}
	if !s.st.claimDevice(d.id, otherAcct) {
		t.Fatal("a settled device with no account record stayed pending")
	}
}

// A claim undone because its save failed releases the mark.
func TestUndoneClaimReleasesPending(t *testing.T) {
	s, _ := newServer(t)
	const d = "dundo"
	if !s.st.claimDevice(d, acct) {
		t.Fatal("claim refused")
	}
	s.st.unindexDevice(d) // what a handler does when saveAccount fails
	if s.st.isPending(d) {
		t.Fatal("device still pending after the claim was undone")
	}
	if _, err := s.st.accountOfDevice(d); err == nil {
		t.Fatal("index entry survived the undo")
	}
	if !s.st.claimDevice(d, otherAcct) {
		t.Fatal("device cannot be claimed again after an undone claim")
	}
}

// approvePairing and recoveryDevice end their claim once the account is saved.
func TestApprovePairingSettlesItsClaim(t *testing.T) {
	s, c := newServer(t)
	old := newDev("d1")
	register(t, s, c, old)
	login(t, c, old)
	nd := newDev("dpair")
	box := make([]byte, 32)
	anon := &client{t: t, base: c.base}
	code, m := anon.do("POST", "/v1/pairings", pairBody(nd, box))
	if code != 200 {
		t.Fatalf("create pairing: %d %v", code, m)
	}
	pcode := m["pairing_id"].(string)
	if code, m := c.do("POST", "/v1/pairings/"+pcode+"/approve", map[string]any{"envelope": "{}"}); code != 200 {
		t.Fatalf("approve: %d %v", code, m)
	}
	if s.st.isPending(nd.id) {
		t.Fatal("approvePairing left the device pending")
	}
}

func TestRecoveryDeviceSettlesItsClaim(t *testing.T) {
	s, c := newServer(t)
	register(t, s, c, newDev("d1"))
	anon := &client{t: t, base: c.base}
	code, m := anon.do("POST", "/v1/recovery/token", map[string]any{"lookup_id": "aa", "auth": b64([]byte("TESTSECRET_auth_secret_32_bytes!"))})
	if code != 200 {
		t.Fatalf("recovery token: %d %v", code, m)
	}
	rc := &client{t: t, base: c.base, tok: m["token"].(string)}
	nd := newDev("drecov")
	if code, m := rc.do("POST", "/v1/devices", map[string]any{"device": map[string]any{"id": nd.id, "sign_pub": b64(nd.pub), "box_pub": b64(make([]byte, 32))}, "key_envelope": "{}"}); code != 200 {
		t.Fatalf("register by recovery: %d %v", code, m)
	}
	if s.st.isPending(nd.id) {
		t.Fatal("recoveryDevice left the device pending")
	}
}
