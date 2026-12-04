package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Operational semantics for device revocation and monotonic version writes
// (docs/REMOTE_SYNC.md § 4, 10). Every test drives the real HTTP handler via
// httptest, including the "process restart" cases that open a second Server
// over the same data directory. Tokens and challenges stay in memory, so a
// restart naturally invalidates them; the revocation marker and every vault
// version live on disk and must survive it.

// httpServer opens a fresh server over dir behind a real HTTP listener.
func httpServer(t *testing.T, dir string) (*Server, *client) {
	t.Helper()
	s, err := New(Config{Data: dir, PublicURL: origin, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, &client{t: t, base: ts.URL}
}

// loginOn logs d in against c and returns a client carrying its token.
func loginOn(t *testing.T, base string, d dev) *client {
	t.Helper()
	c := &client{t: t, base: base}
	login(t, c, d)
	return c
}

// ---- revocation: durable across a restart ----

// DELETE /v1/devices/self invalidates the token at once, and after a process
// restart the device still cannot log in: the answer is 403 device_revoked,
// never 401 unknown device.
func TestRevokedDeviceStaysRevokedAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	s, c := httpServer(t, dir)
	d := newDev("drevoke")
	register(t, s, c, d)
	login(t, c, d)

	if code, m := c.do("DELETE", "/v1/devices/self", nil); code != 200 || m["deleted"] != true {
		t.Fatalf("delete self: %d %v", code, m)
	}
	// The token is dead immediately, in this process.
	if code, m := c.do("GET", "/v1/vault", nil); code != 401 || errCode(m) != "unauthorized" {
		t.Fatalf("token survived revocation: %d %v", code, m)
	}
	// The challenge already names the cause in this process.
	if code, m := c.do("POST", "/v1/auth/challenge", map[string]any{"device_id": d.id}); code != 403 || errCode(m) != "device_revoked" {
		t.Fatalf("challenge before restart: %d %v", code, m)
	}
	// The marker is durable state, not an in-memory flag.
	if !s.st.isRevoked(d.id) {
		t.Fatal("no revoked marker on disk")
	}
	if got := entries(t, dir, "revoked"); len(got) != 1 {
		t.Fatalf("revoked dir: %v", got)
	}

	// "Restart": a brand new Server over the same data directory. Its token
	// and nonce maps start empty, as in a real process restart.
	s2, c2 := httpServer(t, dir)
	if s2.st.isPending(d.id) {
		t.Fatal("revocation state leaked through memory")
	}
	code, m := c2.do("POST", "/v1/auth/challenge", map[string]any{"device_id": d.id})
	if code != 403 || errCode(m) != "device_revoked" {
		t.Fatalf("challenge after restart: %d %v, want 403 device_revoked", code, m)
	}
	// A device the server never knew is still 401, not 403.
	if code, m := c2.do("POST", "/v1/auth/challenge", map[string]any{"device_id": "never-seen-device"}); code != 401 || errCode(m) != "unauthorized" {
		t.Fatalf("unknown device after restart: %d %v", code, m)
	}
	// The durable revocation marker distinguishes the two ids directly on
	// disk too, so the decision cannot be an in-memory accident.
	if !s2.st.isRevoked(d.id) {
		t.Fatal("revoked marker missing after restart")
	}
	if s2.st.isRevoked("never-seen-device") {
		t.Fatal("an unknown device was marked revoked")
	}
}

// A signed token exchange is also refused with 403 device_revoked once the
// device is gone from the account. A challenge cannot be issued for a revoked
// id, so the test seeds the same in-memory nonce record the challenge handler
// would have written, then drives POST /v1/auth/token over real HTTP: no
// session can ever be minted for a revoked device even with a valid signature.
func TestTokenExchangeForARevokedDeviceIs403(t *testing.T) {
	s, c := newServer(t)
	d := newDev("dtokrev")
	register(t, s, c, d)
	login(t, c, d)
	if code, _ := c.do("DELETE", "/v1/devices/self", nil); code != 200 {
		t.Fatalf("revoke: %d", code)
	}

	// Recreate the exact nonce record challenge() stores (it refuses to issue
	// one itself now); nonces stay in-memory by design.
	nonce := make([]byte, 32)
	nonceB64 := b64(nonce)
	s.mu.Lock()
	s.nonces[nonceB64] = nonceRec{device: d.id, expires: s.cfg.Now().Add(nonceTTL)}
	s.mu.Unlock()

	sig := ed25519.Sign(d.priv, AuthMessage(origin, nonce))
	code, m := c.do("POST", "/v1/auth/token", map[string]any{
		"device_id": d.id, "nonce": nonceB64, "sig": b64(sig),
	})
	if code != 403 || errCode(m) != "device_revoked" {
		t.Fatalf("token exchange: %d %v, want 403 device_revoked", code, m)
	}
	// The nonce was consumed even on refusal, as for any token attempt.
	s.mu.Lock()
	_, present := s.nonces[nonceB64]
	s.mu.Unlock()
	if present {
		t.Fatal("the refused exchange did not consume its nonce")
	}
	// And no token was ever created.
	s.mu.Lock()
	n := len(s.tokens)
	s.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d tokens exist after a revoked exchange", n)
	}
}

// ---- revocation vs concurrent uploads ----

// A device whose DELETE /v1/devices/self completes cannot land a vault write
// afterwards: its token is dropped at the revocation so the next request is
// refused, and re-login is 403 device_revoked. A second, untouched device
// keeps writing with its own token.
func TestRevocationStopsInterleavedWritesButNotOtherDevices(t *testing.T) {
	s, c1 := newServer(t)
	d1 := newDev("d1")
	register(t, s, c1, d1)
	login(t, c1, d1)

	// A second device on the same account, via recovery.
	anon := &client{t: t, base: c1.base}
	_, m := anon.do("POST", "/v1/recovery/token", map[string]any{"lookup_id": "aa", "auth": b64([]byte("TESTSECRET_auth_secret_32_bytes!"))})
	rc := &client{t: t, base: c1.base, tok: m["token"].(string)}
	d2 := newDev("d2")
	if code, m := rc.do("POST", "/v1/devices", map[string]any{
		"device":       map[string]any{"id": d2.id, "sign_pub": b64(d2.pub), "box_pub": b64(make([]byte, 32))},
		"key_envelope": "{}",
	}); code != 200 {
		t.Fatalf("register d2: %d %v", code, m)
	}
	c2 := loginOn(t, c1.base, d2)

	// d1 advances the vault to version 2 before it is revoked.
	if code, m := c1.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)}); code != 200 || m["version"] != float64(2) {
		t.Fatalf("d1 put v2: %d %v", code, m)
	}

	// Revoke d1. Its token is invalid immediately: every later request with it
	// is refused at the auth layer (401), and a fresh login is 403.
	if code, _ := c1.do("DELETE", "/v1/devices/self", nil); code != 200 {
		t.Fatalf("revoke d1: %d", code)
	}
	for attempt := 0; attempt < 3; attempt++ {
		if code, m := c1.do("PUT", "/v1/vault", map[string]any{"base_version": 2, "blob": object(acct, 1, 3)}); code == 200 {
			t.Fatalf("attempt %d: a revoked device's write was accepted: %d %v", attempt, code, m)
		} else if code != 401 && code != 403 {
			t.Fatalf("attempt %d: write was %d %v, want a 401/403 refusal", attempt, code, m)
		}
	}
	if code, m := c1.do("POST", "/v1/auth/challenge", map[string]any{"device_id": d1.id}); code != 403 || errCode(m) != "device_revoked" {
		t.Fatalf("revoked challenge: %d %v", code, m)
	}

	// The other device's token and writes are unaffected and stay monotonic.
	if code, m := c2.do("PUT", "/v1/vault", map[string]any{"base_version": 2, "blob": object(acct, 1, 3)}); code != 200 || m["version"] != float64(3) {
		t.Fatalf("d2 write after d1 was revoked: %d %v", code, m)
	}
	if code, m := c2.do("GET", "/v1/vault", nil); code != 200 || m["version"] != float64(3) {
		t.Fatalf("vault head: %d %v", code, m)
	}
	// Nothing the revoked device sent ever became a stored version.
	vs, err := s.st.versions(acct)
	if err != nil || len(vs) != 3 || vs[0] != 3 {
		t.Fatalf("versions after interleaving: %v %v", vs, err)
	}
}

// Defense in depth for the revoke/write race: a request that already passed
// token authentication and is waiting on the per-account lock when the
// revocation lands must still be refused. To make the ordering deterministic
// the test reproduces the persisted effect of DELETE (the device gone from
// the account) while leaving this one token in memory, as an in-flight request
// would still hold it. The handler's membership check answers 403, and the
// version never moves.
func TestInFlightWriteAfterRevocationIsRefused403(t *testing.T) {
	s, c := newServer(t)
	d := newDev("dinflight")
	register(t, s, c, d)
	login(t, c, d)

	// Persist exactly what deleteSelf persists, without touching in-memory
	// tokens, so c still carries a live session for a device no longer listed.
	unlock := s.lock(acct)
	a, err := s.st.loadAccount(acct)
	if err != nil {
		t.Fatal(err)
	}
	delete(a.Devices, d.id)
	if err := s.st.saveAccount(a); err != nil {
		t.Fatal(err)
	}
	if err := s.st.markRevoked(d.id); err != nil {
		t.Fatal(err)
	}
	unlock()

	code, m := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)})
	if code != 403 || errCode(m) != "device_revoked" {
		t.Fatalf("in-flight write: %d %v, want 403 device_revoked", code, m)
	}
	a, err = s.st.loadAccount(acct)
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != 1 {
		t.Fatalf("the revoked in-flight write moved the version to %d", a.Version)
	}
	if _, err := s.st.getVersion(acct, 2); err == nil {
		t.Fatal("a version file was written for a revoked device")
	}
	// Anchors use the same membership gate.
	if code, m := c.do("PUT", "/v1/anchors", map[string]any{"blob": `{"n":1}`}); code != 403 || errCode(m) != "device_revoked" {
		t.Fatalf("in-flight anchor: %d %v", code, m)
	}
}

// Truly concurrent revoke-vs-upload: goroutines interleave DELETE and PUT for
// one device. A PUT that finishes before the DELETE may legitimately commit;
// the requirement is that once any DELETE completes, no further write from the
// device can land. The post-join assertions pin that ordering-independent
// invariant: the device is revoked, the version is a gapless sequence of at
// most one committed write, and every subsequent request fails closed.
func TestConcurrentRevokeAndUpload(t *testing.T) {
	s, c1 := newServer(t)
	d1 := newDev("d1conc")
	register(t, s, c1, d1)
	login(t, c1, d1)

	const racers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make([]int, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cl := &client{t: t, base: c1.base, tok: c1.tok}
			<-start
			if i%2 == 0 {
				// A PUT racing the revoke: 200 only if it wins the lock first.
				codes[i], _ = cl.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)})
			} else {
				codes[i], _ = cl.do("DELETE", "/v1/devices/self", nil)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	// Every observed response is an allowed code for its route; a PUT is either
	// committed (it beat the revoke) or refused (401 token gone / 403 member),
	// never a 409/500 that would indicate a broken write path.
	for i, code := range codes {
		if i%2 == 0 && code != 200 && code != 401 && code != 403 {
			t.Fatalf("PUT racer %d returned unexpected %d", i, code)
		}
		if i%2 != 0 && code != 200 && code != 401 && code != 403 {
			t.Fatalf("DELETE racer %d returned unexpected %d", i, code)
		}
	}
	// At least one DELETE committed, so the device is now durably revoked.
	if code, m := c1.do("POST", "/v1/auth/challenge", map[string]any{"device_id": d1.id}); code != 403 || errCode(m) != "device_revoked" {
		t.Fatalf("final challenge: %d %v", code, m)
	}
	a, err := s.st.loadAccount(acct)
	if err != nil {
		t.Fatal(err)
	}
	// At most the one pre-revocation write (version 2) could have landed; the
	// number of 200 PUTs cannot exceed one because they all share base 1.
	committed := 0
	for i, code := range codes {
		if i%2 == 0 && code == 200 {
			committed++
		}
	}
	if committed > 1 || a.Version != 1+int64(committed) {
		t.Fatalf("committed PUTs=%d but record version=%d", committed, a.Version)
	}
	vs, err := s.st.versions(acct)
	if err != nil || len(vs) != int(a.Version) {
		t.Fatalf("version files %v do not match record %d: %v", vs, a.Version, err)
	}
	// The stored versions are exactly 1..N with no gaps.
	for i, v := range vs {
		if want := int64(len(vs) - i); v != want {
			t.Fatalf("version files have a gap: %v", vs)
		}
	}
	// Post-completion guarantee: no write from the revoked device can land now,
	// regardless of which request "won" the race.
	for attempt := 0; attempt < 3; attempt++ {
		code, m := c1.do("PUT", "/v1/vault", map[string]any{"base_version": a.Version, "blob": object(acct, 1, a.Version+1)})
		if code != 401 && code != 403 {
			t.Fatalf("post-revoke write %d: %d %v, want 401/403", attempt, code, m)
		}
	}
	if after, _ := s.st.loadAccount(acct); after.Version != a.Version {
		t.Fatalf("a post-revoke write moved the version %d -> %d", a.Version, after.Version)
	}
}

// ---- compare-and-swap under concurrency ----

// Two requests carrying the same base_version race: exactly one succeeds, the
// other gets 409 carrying the current version number. Repeating many races
// never produces two files for one version or a skipped version.
func TestConcurrentSameBaseVersionOnlyOneWins(t *testing.T) {
	s, c := newServer(t)
	d := newDev("dcas")
	register(t, s, c, d)
	login(t, c, d)

	// keepVersions (10) files are retained, so stay within that window to
	// assert the full on-disk layout alongside the record.
	const rounds = int64(8)
	for round := int64(1); round <= rounds; round++ {
		const racers = 6
		var wg sync.WaitGroup
		start := make(chan struct{})
		codes := make([]int, racers)
		versions := make([]float64, racers)
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				cl := &client{t: t, base: c.base, tok: c.tok}
				<-start
				code, m := cl.do("PUT", "/v1/vault", map[string]any{
					"base_version": round, "blob": object(acct, 1, round+1),
				})
				codes[i] = code
				if v, ok := m["version"].(float64); ok {
					versions[i] = v
				}
			}(i)
		}
		close(start)
		wg.Wait()

		wins, conflicts := 0, 0
		for i, code := range codes {
			switch code {
			case 200:
				wins++
				if versions[i] != float64(round+1) {
					t.Fatalf("round %d winner reported %v", round, versions[i])
				}
			case 409:
				conflicts++
				if versions[i] != float64(round+1) {
					t.Fatalf("round %d 409 did not carry current version %d, got %v", round, round+1, versions[i])
				}
			default:
				t.Fatalf("round %d racer %d: unexpected code %d", round, i, code)
			}
		}
		if wins != 1 || conflicts != racers-1 {
			t.Fatalf("round %d: wins=%d conflicts=%d, want 1 and %d", round, wins, conflicts, racers-1)
		}
		a, err := s.st.loadAccount(acct)
		if err != nil {
			t.Fatal(err)
		}
		if a.Version != round+1 {
			t.Fatalf("round %d record version = %d, want %d", round, a.Version, round+1)
		}
	}
	// Final on-disk layout: one file per version, 1..rounds+1, contiguous and
	// newest first, with no duplicates or gaps.
	vs, err := s.st.versions(acct)
	if err != nil || len(vs) != int(rounds+1) {
		t.Fatalf("versions %v: %v", vs, err)
	}
	for i, v := range vs {
		if want := int64(len(vs) - i); v != want {
			t.Fatalf("non-monotonic version files: %v", vs)
		}
	}
}

// ---- partial-write failure: version file durable, account save fails ----

// withFailingAccountSave makes the next failN account-record saves return
// errSimulated, while the version-file write still succeeds. It restores the
// seam on cleanup, so tests stay isolated.
var errSimulated = errors.New("simulated account-save failure")

func withFailingAccountSave(t *testing.T, failN int) {
	t.Helper()
	prev := saveAccountFile
	failsLeft := failN
	saveAccountFile = func(st *store, a *account) error {
		if failsLeft > 0 {
			failsLeft--
			return errSimulated
		}
		return prev(st, a)
	}
	t.Cleanup(func() { saveAccountFile = prev })
}

// A durable file written by a different request (same base and AAD label, a
// different ciphertext) is not the idempotent retry of this request: it must
// not be adopted as this request's success. The normal compare-and-swap runs
// instead, overwrites the file once, and still commits a single version.
func TestADifferentBlobAtTheFailedVersionIsNotAdoptedAsARetry(t *testing.T) {
	s, c := newServer(t)
	newEnv(t, s, c)

	// Two distinct blobs with identical AAD (same next-version label), only the
	// ciphertext differs, like two competing clients.
	blobA := strings.Replace(object(acct, 1, 2), "Y2lwaGVydGV4dA==", "Y2lwaGVydGV4dDE=", 1)
	blobB := strings.Replace(object(acct, 1, 2), "Y2lwaGVydGV4dA==", "Y2lwaGVydGV4dDI=", 1)
	if blobA == blobB {
		t.Fatal("test blobs must differ")
	}

	// A's version file becomes durable but its account save fails.
	withFailingAccountSave(t, 1)
	if code, m := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": blobA}); code != 500 {
		t.Fatalf("A faulted put: %d %v", code, m)
	}
	// B arrives with the same base but a different blob: it must not be told
	// that A's durable file is B's success. It overwrites and commits itself.
	code, m := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": blobB})
	if code != 200 || m["version"] != float64(2) {
		t.Fatalf("B put: %d %v", code, m)
	}
	if got, _ := s.st.getVersion(acct, 2); got != blobB {
		t.Fatalf("stored version 2 is not B's blob")
	}
	// A now retries its own blob with a stale base: a plain 409 carrying the
	// current version, not a second 200 — exactly one request won.
	if code, m := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": blobA}); code != 409 || m["version"] != float64(2) {
		t.Fatalf("A retry: %d %v, want 409 version 2", code, m)
	}
	a, _ := s.st.loadAccount(acct)
	if a.Version != 2 {
		t.Fatalf("record = %d, want 2", a.Version)
	}
}

// The exact operational fault: the version-2 file is written and durable, then
// saving account.json fails. The client retries with the SAME base_version;
// the server re-aligns the record with the durable file and answers 200, the
// version advances exactly once, and no orphan is left behind.
func TestPutRetryAfterAccountSaveFailureRealignsOnce(t *testing.T) {
	s, c := newServer(t)
	newEnv(t, s, c)

	withFailingAccountSave(t, 1)
	// First attempt: putVersion succeeds, saveAccount fails -> 500, and the
	// version-2 file is now on disk while the record still says version 1.
	code, m := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)})
	if code != 500 || errCode(m) != "internal" {
		t.Fatalf("first put: %d %v, want 500 from the injected save failure", code, m)
	}

	// The misalignment the requirement describes: file ahead of the record.
	a, err := s.st.loadAccount(acct)
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != 1 {
		t.Fatalf("account moved to %d despite the failed save", a.Version)
	}
	if blob, err := s.st.getVersion(acct, 2); err != nil || blob != object(acct, 1, 2) {
		t.Fatalf("the durable version-2 file is missing: %v", err)
	}

	// The client retries unchanged: same base_version, same labelled blob.
	code, m = c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)})
	if code != 200 || m["version"] != float64(2) {
		t.Fatalf("retry: %d %v, want 200 version 2", code, m)
	}

	// The record caught up and the version advanced exactly once: no v3 file,
	// no duplicate, and a fresh reader sees version 2.
	a, err = s.st.loadAccount(acct)
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != 2 {
		t.Fatalf("record version = %d, want 2", a.Version)
	}
	vs, err := s.st.versions(acct)
	if err != nil || len(vs) != 2 || vs[0] != 2 || vs[1] != 1 {
		t.Fatalf("version files after retry: %v %v", vs, err)
	}
	if code, m := c.do("GET", "/v1/vault", nil); code != 200 || m["version"] != float64(2) || m["blob"] != object(acct, 1, 2) {
		t.Fatalf("head after retry: %d %v", code, m)
	}
	// The retry must not have been treated as a new write: pushing base 1 now
	// conflicts and reports the current version, rather than creating another 2.
	if code, m := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)}); code != 409 || m["version"] != float64(2) {
		t.Fatalf("stale base after realignment: %d %v", code, m)
	}
}

// The same misalignment, but the process restarts before the client retries:
// opening the data directory re-aligns the account with its durable
// next-version file, so after restart the retry still succeeds and there is no
// permanent 409 and no permanent orphan.
func TestRestartRealignsAccountWithDurableVersionFile(t *testing.T) {
	dir := t.TempDir()
	s, c := httpServer(t, dir)
	d := newEnv(t, s, c)

	// Inject the fault and leave the crashed state behind, then drop the
	// server: its in-memory token and the fault seam die with the process.
	withFailingAccountSave(t, 1)
	if code, m := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)}); code != 500 {
		t.Fatalf("faulted put: %d %v", code, m)
	}

	// Restart over the same directory. New() must reconcile before serving.
	s2, c2 := httpServer(t, dir)
	a, err := s2.st.loadAccount(acct)
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != 2 {
		t.Fatalf("startup did not re-align: record at %d, want 2", a.Version)
	}
	vs, err := s2.st.versions(acct)
	if err != nil || len(vs) != 2 || vs[0] != 2 {
		t.Fatalf("versions after restart: %v %v", vs, err)
	}

	// Tokens are in-memory and so are gone; the device simply logs in again
	// (it was not revoked) and its retry now succeeds against version 2.
	c2 = loginOn(t, c2.base, d)
	code, m := c2.do("PUT", "/v1/vault", map[string]any{"base_version": 2, "blob": object(acct, 1, 3)})
	if code != 200 || m["version"] != float64(3) {
		t.Fatalf("post-restart write: %d %v", code, m)
	}
	a, _ = s2.st.loadAccount(acct)
	if a.Version != 3 {
		t.Fatalf("record = %d, want 3", a.Version)
	}
	// And the original faulted file is version 2, served intact, no orphan.
	if code, m := c2.do("GET", "/v1/vault?version=2", nil); code != 200 || m["blob"] != object(acct, 1, 2) {
		t.Fatalf("durable v2 after restart: %d %v", code, m)
	}
}

// A durable file whose AAD does not label this account/version is a genuine
// orphan (not an interrupted write): reconciliation must not adopt it, and the
// client's correctly-labelled retry still overwrites it and advances once.
func TestUnlabelledOrphanIsNotAdoptedButRetryOverwritesIt(t *testing.T) {
	s, c := newServer(t)
	newEnv(t, s, c)

	// Plant an unlabelled file at the next version number, as a crash outside
	// the server could leave behind.
	orphanPath := s.st.path("accounts", acct, "vault", fmt.Sprintf("%020d.json", 2))
	if err := os.MkdirAll(filepath.Dir(orphanPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphanPath, []byte(`{"format":"qbit-vault-remote/1","aad":{"account_id":"00000000000000000000000000000000","generation":1,"version":99}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	withFailingAccountSave(t, 1)
	if code, _ := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)}); code != 500 {
		t.Fatalf("faulted put over the orphan: %d", code)
	}
	// Reconciliation on retry must not adopt the mislabelled file: the record
	// stays at 1 until a correctly labelled write completes.
	if code, m := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)}); code != 200 || m["version"] != float64(2) {
		t.Fatalf("retry over the orphan: %d %v", code, m)
	}
	a, _ := s.st.loadAccount(acct)
	if a.Version != 2 {
		t.Fatalf("record = %d, want 2", a.Version)
	}
	if blob, _ := s.st.getVersion(acct, 2); blob != object(acct, 1, 2) {
		t.Fatalf("the orphan was not overwritten by the labelled blob")
	}
}

// A crashed rekey leaves a next-version file labelled with generation+1, not
// the account's current generation. Reconciliation must not adopt it (that
// would move the version under the old key), and a process restart keeps the
// record untouched so the rekey can be retried atomically.
func TestCrashedRekeyOrphanIsNotAdoptedOnRestart(t *testing.T) {
	dir := t.TempDir()
	s, c := httpServer(t, dir)
	d := newEnv(t, s, c)

	// Put the rekey's durable-but-uncommitted file in place directly: version
	// 2, but generation 2 while the account record is still (v1, gen 1).
	rekeyBlob := object(acct, 2, 2)
	if err := s.st.putVersion(acct, 2, rekeyBlob); err != nil {
		t.Fatal(err)
	}
	if a, err := s.st.loadAccount(acct); err != nil || a.Version != 1 || a.Generation != 1 {
		t.Fatalf("unexpected starting point: %v %v", a, err)
	}

	// Restart: the generation-mismatched file must not move the record.
	s2, c2 := httpServer(t, dir)
	a, err := s2.st.loadAccount(acct)
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != 1 || a.Generation != 1 {
		t.Fatalf("reconciliation adopted a rekey orphan: v%d g%d", a.Version, a.Generation)
	}
	// The file is still on disk for the rekey retry to overwrite, not pruned.
	if blob, err := s2.st.getVersion(acct, 2); err != nil || blob != rekeyBlob {
		t.Fatalf("the rekey orphan was lost: %q %v", blob, err)
	}
	// The store-level reconciliation must also refuse it on a same-base retry.
	if aligned, err := s2.st.reconcileAccount(a); err != nil || aligned {
		t.Fatalf("reconcileAccount adopted the gen-2 orphan: aligned=%v err=%v", aligned, err)
	}
	// And a normal same-generation vault PUT (the client recovered from the
	// failed rekey by re-syncing) still commits cleanly through real HTTP.
	c2 = loginOn(t, c2.base, d)
	if code, m := c2.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)}); code != 200 || m["version"] != float64(2) {
		t.Fatalf("same-generation put over the rekey orphan: %d %v", code, m)
	}
	a, _ = s2.st.loadAccount(acct)
	if a.Version != 2 || a.Generation != 1 {
		t.Fatalf("record after overwrite: v%d g%d, want v2 g1", a.Version, a.Generation)
	}
}

// ---- monotonicity across repeated fault/retry cycles ----

// Every one of many uploads can suffer the save failure; the sequence must
// still end at exactly the final version, with each number appearing once,
// proving retries never double-advance or leave permanent 409s.
func TestRepeatedFailuresStillProduceAGaplessSequence(t *testing.T) {
	s, c := newServer(t)
	newEnv(t, s, c)

	// Fail every other account save, forcing a retry on half the writes.
	prev := saveAccountFile
	calls := 0
	saveAccountFile = func(st *store, a *account) error {
		calls++
		if calls%2 == 0 {
			return errSimulated
		}
		return prev(st, a)
	}
	t.Cleanup(func() { saveAccountFile = prev })

	const target = int64(10)
	for v := int64(2); v <= target; v++ {
		body := map[string]any{"base_version": v - 1, "blob": object(acct, 1, v)}
		var code int
		var m map[string]any
		for attempt := 0; attempt < 5; attempt++ {
			code, m = c.do("PUT", "/v1/vault", body)
			if code == 200 {
				break
			}
			if code != 500 {
				t.Fatalf("v%d attempt %d: unexpected %d %v", v, attempt, code, m)
			}
		}
		if code != 200 || m["version"] != float64(v) {
			t.Fatalf("v%d never succeeded: %d %v", v, code, m)
		}
	}
	a, err := s.st.loadAccount(acct)
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != target {
		t.Fatalf("final record = %d, want %d", a.Version, target)
	}
	vs, err := s.st.versions(acct)
	if err != nil || len(vs) != int(target) {
		t.Fatalf("version files: %v %v", vs, err)
	}
	for i, v := range vs {
		if want := int64(len(vs) - i); v != want {
			t.Fatalf("non-gapless sequence: %v", vs)
		}
	}
	// Each stored blob labels its own version; nothing was overwritten twice.
	for v := int64(1); v <= target; v++ {
		blob, err := s.st.getVersion(acct, v)
		if err != nil || blob != object(acct, 1, v) {
			t.Fatalf("version %d blob mismatch: %q %v", v, blob, err)
		}
	}
}

// newEnv registers and logs in a fresh device for a brand-new account,
// returning the device (the client is left authenticated).
func newEnv(t *testing.T, s *Server, c *client) dev {
	t.Helper()
	d := newDev("denv")
	register(t, s, c, d)
	login(t, c, d)
	return d
}

// A real serve/restart cycle through Main: an interrupted write is re-aligned
// when a fresh process opens the data directory, /healthz keeps answering, and
// cancelling the context still shuts the server down cleanly.
func TestServeRestartReconcilesAndHealthzAndShutdownUnchanged(t *testing.T) {
	dir := t.TempDir()

	// First "process": create the account, then leave an interrupted write.
	s, c := httpServer(t, dir)
	d := newDev("dserve")
	register(t, s, c, d)
	login(t, c, d)
	withFailingAccountSave(t, 1)
	if code, _ := c.do("PUT", "/v1/vault", map[string]any{"base_version": 1, "blob": object(acct, 1, 2)}); code != 500 {
		t.Fatal("could not create the interrupted-write state")
	}

	// Restart through the actual command entry point, on a free port.
	addr := freePort(t)
	e := env(map[string]string{
		"QBV_SERVER_DATA":       dir,
		"QBV_SERVER_LISTEN":     addr,
		"QBV_SERVER_PUBLIC_URL": origin,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- Main(ctx, []string{"serve"}, e, &bytes.Buffer{}, &logs) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if res, err := http.Get("http://" + addr + "/healthz"); err == nil {
			if res.StatusCode != 200 {
				t.Fatalf("healthz status %d", res.StatusCode)
			}
			res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("restarted server did not become healthy")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Reconciliation ran during New, before the listener accepted traffic:
	// read the record straight from the shared data directory.
	st := &store{dir: dir}
	if a, err := st.loadAccount(acct); err != nil || a.Version != 2 {
		t.Fatalf("post-restart record: %v %v", a, err)
	}

	// A normal device logs in again (tokens are intentionally in-memory) and
	// continues from the re-aligned version.
	rc := &client{t: t, base: "http://" + addr}
	login(t, rc, d)
	if code, m := rc.do("PUT", "/v1/vault", map[string]any{"base_version": 2, "blob": object(acct, 1, 3)}); code != 200 || m["version"] != float64(3) {
		t.Fatalf("write after restart: %d %v", code, m)
	}

	// Graceful shutdown is unchanged: cancelling the context exits 0.
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve exit code %d, logs=%s", code, logs.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("server did not shut down on context cancel")
	}
}
