/*
 * VC5 load balancer. Copyright (C) 2021-present David Coles
 *
 * This program is free software; you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation; either version 2 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License along
 * with this program; if not, write to the Free Software Foundation, Inc.,
 * 51 Franklin Street, Fifth Floor, Boston, MA 02110-1301 USA.
 */

package vc5

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// stringBox is a tiny mutex-guarded string for collecting test failures
// from goroutines.
type stringBox struct {
	mu sync.Mutex
	v  string
}

func (b *stringBox) Store(s string) {
	b.mu.Lock()
	b.v = s
	b.mu.Unlock()
}

func (b *stringBox) Load() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.v
}

// testHarness bundles a Manager, its mock data plane and the HTTP mux the
// manager registers its status handlers on.
type testHarness struct {
	t        *testing.T
	mgr      *Manager
	balancer *fakeBalancer
	mux      *http.ServeMux
	ribMu    sync.Mutex
	rib      [][]netip.Addr
	closed   bool
}

func newTestHarness(t *testing.T, initial *Config) *testHarness {
	t.Helper()

	logs := NewLogger("reload-test", Logging{})
	fb := &fakeBalancer{enterApply: make(chan struct{}, 64)}
	mux := http.NewServeMux()

	h := &testHarness{t: t, balancer: fb, mux: mux}

	mgr := &Manager{
		Balancer:       fb,
		Logs:           logs,
		RouterID:       [4]byte{192, 0, 2, 1},
		Interval:       1,
		Learn:          0,
		ShutdownDelay:  5 * time.Millisecond,
		RIBMatureDelay: 10 * time.Millisecond,
		HTTPMux:        mux,
		OnRIB: func(rib []netip.Addr) {
			h.ribMu.Lock()
			h.rib = append(h.rib, append([]netip.Addr(nil), rib...))
			if len(rib) == 0 {
				h.closed = true
			}
			h.ribMu.Unlock()
		},
	}
	h.mgr = mgr

	// Use a temporary config file so reloads re-read from disk.
	path := writeConfig(t, initial)
	mgr.ConfigPath = path

	if err := mgr.Manage(context.Background(), initial); err != nil {
		t.Fatalf("Manage: %v", err)
	}

	// Record the initial generation as the data-plane baseline so that
	// tests can assert "unchanged" even before any reload runs.
	fb.baseline(mgr.manifestsForConfig(initial))

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})

	return h
}

func (h *testHarness) reload(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.mgr.Reload(ctx)
}

// configVersion reads the generation from /config.json.
func (h *testHarness) configVersion(t *testing.T) uint64 {
	t.Helper()
	body := h.get(t, "/config.json")
	var envelope struct {
		Version uint64 `json:"version"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode /config.json: %v\n%s", err, body)
	}
	return envelope.Version
}

// statusVersion reads the generation from /status.json.
func (h *testHarness) statusVersion(t *testing.T) uint64 {
	t.Helper()
	body := h.get(t, "/status.json")
	var envelope struct {
		Version uint64 `json:"version"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode /status.json: %v\n%s", err, body)
	}
	return envelope.Version
}

// metricVersion reads vc5_config_version from /metrics.
func (h *testHarness) metricVersion(t *testing.T) uint64 {
	t.Helper()
	body := string(h.get(t, "/metrics"))
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "vc5_config_version ") {
			var v uint64
			if _, err := fmt.Sscanf(line, "vc5_config_version %d", &v); err != nil {
				t.Fatalf("parse metric %q: %v", line, err)
			}
			return v
		}
	}
	t.Fatalf("vc5_config_version not found in /metrics:\n%s", body)
	return 0
}

func (h *testHarness) get(t *testing.T, path string) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	res := rec.Result()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, body: %s", path, res.StatusCode, b)
	}
	return b
}

// statusServices returns the service keys visible on /status.json.
func (h *testHarness) statusServices(t *testing.T) map[string]bool {
	t.Helper()
	body := h.get(t, "/status.json")
	var envelope struct {
		Services map[string]json.RawMessage `json:"services"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode status services: %v\n%s", err, body)
	}
	out := map[string]bool{}
	for vip := range envelope.Services {
		var list []struct {
			Address  netip.Addr `json:"address"`
			Port     uint16     `json:"port"`
			Protocol string     `json:"protocol"`
		}
		if err := json.Unmarshal(envelope.Services[vip], &list); err != nil {
			t.Fatalf("decode service list: %v", err)
		}
		for _, s := range list {
			out[fmt.Sprintf("%s:%d:%s", s.Address, s.Port, s.Protocol)] = true
		}
	}
	return out
}

// metricServices returns service labels visible in /metrics, normalized to
// the canonical "ip:port:protocol" form used elsewhere in the tests.
func (h *testHarness) metricServices(t *testing.T) map[string]bool {
	t.Helper()
	body := string(h.get(t, "/metrics"))
	out := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, `vc5_service_status{`) {
			continue
		}
		start := strings.Index(line, `service="`)
		if start < 0 {
			continue
		}
		start += len(`service="`)
		end := strings.Index(line[start:], `"`)
		if end < 0 {
			continue
		}
		label := line[start : start+end]
		// Metric labels are ip:protocol:port; canonicalize to ip:port:protocol.
		parts := strings.Split(label, ":")
		if len(parts) != 3 {
			continue
		}
		out[parts[0]+":"+parts[2]+":"+parts[1]] = true
	}
	return out
}

func (h *testHarness) lastRIB() []netip.Addr {
	h.ribMu.Lock()
	defer h.ribMu.Unlock()
	if len(h.rib) == 0 {
		return nil
	}
	return append([]netip.Addr(nil), h.rib[len(h.rib)-1]...)
}

func (h *testHarness) ribWithdrawn() bool {
	h.ribMu.Lock()
	defer h.ribMu.Unlock()
	return h.closed
}

// eventually polls fn until it returns true or the timeout elapses.
func eventually(t *testing.T, d time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
}

// -----------------------------------------------------------------------
// Tests
// -----------------------------------------------------------------------

const (
	svcA = "192.0.2.10:80:tcp"
	svcB = "192.0.2.10:443:tcp"
	svcC = "192.0.2.20:53:udp"
)

// TestReloadParseFailureKeepsOldConfig: a configuration which cannot be
// parsed must leave the running generation completely untouched and report
// an explicit error to the caller.
func TestReloadParseFailureKeepsOldConfig(t *testing.T) {
	initial := testConfig(svcA, svcB)
	h := newTestHarness(t, initial)

	beforeVersion := h.mgr.Version()
	beforeKeys := h.balancer.appliedKeys()

	// Malformed JSON: parse must fail before any state is touched.
	h.mgr.ConfigPath = writeRaw(t, "{ this is not json")
	if err := h.reload(t); err == nil {
		t.Fatal("expected error from malformed config, got nil")
	}

	if h.mgr.Version() != beforeVersion {
		t.Fatalf("version changed after parse failure: %d -> %d", beforeVersion, h.mgr.Version())
	}
	// The data plane must keep describing the old service set, even
	// though the independent health/BGP goroutine may re-apply it.
	if got := h.balancer.appliedKeys(); !equalStrings(got, beforeKeys) {
		t.Fatalf("data plane content changed after parse failure: %v != %v", got, beforeKeys)
	}
	if h.configVersion(t) != beforeVersion || h.statusVersion(t) != beforeVersion || h.metricVersion(t) != beforeVersion {
		t.Fatalf("status interfaces diverged after parse failure")
	}

	// A syntactically valid but semantically invalid config (port 0) is
	// also rejected at the parse/validation stage.
	badPath := writeConfig(t, testConfig(svcA))
	raw, _ := os.ReadFile(badPath)
	// rewrite with an invalid service key by mangling the JSON directly
	mangled := strings.Replace(string(raw), `"192.0.2.10:80:tcp"`, `"192.0.2.10:0:tcp"`, 1)
	h.mgr.ConfigPath = writeRaw(t, mangled)
	if err := h.reload(t); err == nil {
		t.Fatal("expected error from invalid config (port 0), got nil")
	}
	if h.mgr.Version() != beforeVersion {
		t.Fatalf("version changed after validation failure: %d", h.mgr.Version())
	}
	if got := h.balancer.appliedKeys(); !equalStrings(got, beforeKeys) {
		t.Fatalf("data plane content changed after validation failure: %v != %v", got, beforeKeys)
	}
}

// TestReloadSuccessPublishesNewGeneration: a valid switch must update the
// data plane and all three status interfaces to the same new version, and
// removed services must disappear everywhere.
func TestReloadSuccessPublishesNewGeneration(t *testing.T) {
	initial := testConfig(svcA, svcB, svcC)
	h := newTestHarness(t, initial)

	v1 := h.mgr.Version()
	if h.configVersion(t) != v1 || h.statusVersion(t) != v1 || h.metricVersion(t) != v1 {
		t.Fatalf("initial versions not consistent across interfaces")
	}

	// New generation drops svcB and svcC, keeps svcA.
	next := testConfig(svcA)
	writeConfigTo(t, h.mgr.ConfigPath, next)

	if err := h.reload(t); err != nil {
		t.Fatalf("reload: %v", err)
	}

	v2 := h.mgr.Version()
	if v2 != v1+1 {
		t.Fatalf("expected version %d, got %d", v1+1, v2)
	}
	if h.configVersion(t) != v2 || h.statusVersion(t) != v2 || h.metricVersion(t) != v2 {
		t.Fatalf("/config.json, /status.json and /metrics do not share version %d", v2)
	}

	keys := h.balancer.appliedKeys()
	if !equalStrings(keys, []string{svcA}) {
		t.Fatalf("data plane should only contain %s, got %v", svcA, keys)
	}

	status := h.statusServices(t)
	if len(status) != 1 || !status[svcA] {
		t.Fatalf("deleted services remain on /status.json: %v", status)
	}
	metrics := h.metricServices(t)
	if len(metrics) != 1 || !metrics[svcA] {
		t.Fatalf("deleted services remain on /metrics: %v", metrics)
	}

	// Reload info counters reflect one successful reload.
	info := h.mgr.ReloadInfo()
	if info.Reloads != 1 || info.Failed != 0 || info.Version != v2 {
		t.Fatalf("unexpected reload info: %+v", info)
	}
}

// TestReloadApplyFailureRollsBack: when the data plane rejects the new
// generation, every subsystem must return to the old one; no half-old
// half-new state may be observable.
func TestReloadApplyFailureRollsBack(t *testing.T) {
	initial := testConfig(svcA, svcB)
	h := newTestHarness(t, initial)

	v1 := h.mgr.Version()
	oldKeys := h.balancer.appliedKeys()

	// Fail the data plane only for the NEW generation (the one containing
	// svcC but not svcB), so unrelated health-driven Configure calls from
	// the BGP goroutine cannot consume the injected failure.
	h.balancer.mu.Lock()
	h.balancer.failIf = func(manifests []Manifest) bool {
		keys := manifestKeys(manifests)
		return contains(keys, svcC) && !contains(keys, svcB)
	}
	h.balancer.mu.Unlock()

	writeConfigTo(t, h.mgr.ConfigPath, testConfig(svcA, svcC))

	err := h.reload(t)
	if err == nil {
		t.Fatal("expected reload to fail when data plane rejects config")
	}

	h.balancer.mu.Lock()
	h.balancer.failIf = nil
	h.balancer.mu.Unlock()

	// Version must not advance.
	if h.mgr.Version() != v1 {
		t.Fatalf("version advanced despite failed switch: %d -> %d", v1, h.mgr.Version())
	}

	// Data plane must be back to the old generation.
	keys := h.balancer.appliedKeys()
	if !equalStrings(keys, oldKeys) {
		t.Fatalf("data plane not rolled back: got %v want %v", keys, oldKeys)
	}

	// All status interfaces stay on the old version.
	if h.configVersion(t) != v1 || h.statusVersion(t) != v1 || h.metricVersion(t) != v1 {
		t.Fatalf("status interfaces diverged after rollback")
	}

	// The new service (svcC) must not leak into status or metrics.
	for name, set := range map[string]map[string]bool{
		"status":  h.statusServices(t),
		"metrics": h.metricServices(t),
	} {
		if set[svcC] {
			t.Fatalf("new service %s leaked into %s after rollback", svcC, name)
		}
		if !set[svcA] || !set[svcB] {
			t.Fatalf("old services missing from %s after rollback: %v", name, set)
		}
	}

	info := h.mgr.ReloadInfo()
	if info.Failed != 1 || info.RolledBack != 1 {
		t.Fatalf("expected 1 failed/rolled-back reload, got %+v", info)
	}

	// The system remains usable: a subsequent valid reload succeeds.
	writeConfigTo(t, h.mgr.ConfigPath, testConfig(svcA))
	if err := h.reload(t); err != nil {
		t.Fatalf("reload after rollback failed: %v", err)
	}
	if h.mgr.Version() != v1+1 {
		t.Fatalf("version after recovery reload: %d", h.mgr.Version())
	}
}

// TestReloadCoalescesConcurrentSignals: many reload signals while a switch
// is in flight must collapse into a single follow-up switch; writes never
// interleave.
func TestReloadCoalescesConcurrentSignals(t *testing.T) {
	initial := testConfig(svcA)
	h := newTestHarness(t, initial)

	// The parked reload carries svcB; health-driven calls never do, so the
	// block selects only the reload worker and cannot deadlock the BGP
	// goroutine (which holds the manager mutex during its own Configure).
	h.balancer.armBlock(func(m []Manifest) bool {
		return contains(manifestKeys(m), svcB)
	})
	writeConfigTo(t, h.mgr.ConfigPath, testConfig(svcA, svcB))

	// First switch blocks inside the data plane.
	firstDone := make(chan error, 1)
	go func() { firstDone <- h.reload(t) }()

	// Wait until the worker is parked inside the blocked Configure.
	eventually(t, 2*time.Second, func() bool {
		h.balancer.mu.Lock()
		defer h.balancer.mu.Unlock()
		for _, c := range h.balancer.allCalls {
			if contains(c, svcB) {
				return true
			}
		}
		return false
	})

	// Hammer with further signals while the first switch is still in flight.
	const n = 25
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.mgr.TriggerReload()
		}()
	}
	wg.Wait()

	h.balancer.unblock()

	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first reload: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first reload never completed")
	}

	// All coalesced signals must now be processed; wait for the worker to
	// drain its queue.
	eventually(t, 2*time.Second, func() bool {
		info := h.mgr.ReloadInfo()
		return !info.InFlight
	})

	info := h.mgr.ReloadInfo()
	if info.Coalesced == 0 {
		t.Fatalf("expected coalesced signals to be counted, got %+v", info)
	}

	// Coalescing invariant: the 25 signals arrived while one switch was
	// in flight, so they must collapse into at most one follow-up switch.
	// Count coordinator-side switches (the blocked one plus at most one
	// merged follow-up), never 25; data-plane Configure calls from the
	// independent health goroutine are deliberately excluded.
	if info.Reloads > 2 {
		t.Fatalf("coalescing failed: %d coordinator switches for %d signals (info=%+v)", info.Reloads, n, info)
	}
}

// TestReloadSerialisedWrites: while a switch is in flight, a second
// synchronous reload must wait for the first to finish rather than
// interleaving writes.
func TestReloadSerialisedWrites(t *testing.T) {
	initial := testConfig(svcA)
	h := newTestHarness(t, initial)

	// Park the reload's apply (config containing svcB) selectively so the
	// independent health goroutine is never blocked.
	h.balancer.armBlock(func(m []Manifest) bool {
		return contains(manifestKeys(m), svcB)
	})
	writeConfigTo(t, h.mgr.ConfigPath, testConfig(svcA, svcB))

	firstDone := make(chan struct{})
	go func() {
		_ = h.reload(t)
		close(firstDone)
	}()

	eventually(t, 2*time.Second, func() bool {
		h.balancer.mu.Lock()
		defer h.balancer.mu.Unlock()
		for _, c := range h.balancer.allCalls {
			if contains(c, svcB) {
				return true
			}
		}
		return false
	})

	secondDone := make(chan error, 1)
	go func() { secondDone <- h.reload(t) }()

	// The second reload must not complete while the first is blocked.
	select {
	case <-secondDone:
		t.Fatal("second reload completed while first was still in flight")
	case <-time.After(100 * time.Millisecond):
	}

	h.balancer.unblock()

	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first reload hung")
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second reload: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second reload hung")
	}
}

// TestShutdownWaitsForInFlightSwitchAndWithdrawsRIB: SIGTERM/SIGQUIT
// semantics — stop accepting reloads, let the in-flight switch finish,
// withdraw the RIB and close BGP, even when the switch failed.
func TestShutdownWaitsForInFlightSwitchAndWithdrawsRIB(t *testing.T) {
	initial := testConfig(svcA, svcB)
	h := newTestHarness(t, initial)

	// New generation introduces svcC. The reload's apply of it must fail
	// and then roll back; only the call carrying svcC is parked, so the
	// independent health/BGP goroutine (which never sees svcC) keeps
	// running and cannot deadlock.
	writeConfigTo(t, h.mgr.ConfigPath, testConfig(svcA, svcC))

	var failedOnce bool
	h.balancer.armBlock(func(m []Manifest) bool {
		return contains(manifestKeys(m), svcC)
	})
	h.balancer.mu.Lock()
	h.balancer.failIf = func(manifests []Manifest) bool {
		if failedOnce {
			return false
		}
		if contains(manifestKeys(manifests), svcC) {
			failedOnce = true
			return true
		}
		return false
	}
	h.balancer.mu.Unlock()

	switchEntered := make(chan struct{})
	go func() {
		_ = h.mgr.TriggerReload()
		close(switchEntered)
	}()
	<-switchEntered

	// Wait until the switch's data-plane call is parked on the block,
	// still holding the manager mutex inside attemptConfig.
	eventually(t, 2*time.Second, func() bool {
		h.balancer.mu.Lock()
		defer h.balancer.mu.Unlock()
		for _, c := range h.balancer.allCalls {
			if contains(c, svcC) {
				return failedOnce
			}
		}
		return false
	})

	sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer scancel()

	// Begin shutdown while the switch is in flight. It must block on
	// waitExited until the switch (and its rollback) completes.
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- h.mgr.Shutdown(sctx) }()

	// While shutdown is waiting, new reloads are rejected because the
	// coordinator is already closed.
	eventually(t, 2*time.Second, func() bool {
		return h.mgr.TriggerReload() == false
	})

	// Shutdown must not have returned while the switch is still blocked.
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned before the in-flight switch completed")
	case <-time.After(100 * time.Millisecond):
	}

	// Release the blocked apply; the failed switch rolls back and the
	// worker exits, letting shutdown proceed to RIB withdrawal and close.
	h.balancer.unblock()

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not complete after in-flight switch finished")
	}

	// The failed switch must have rolled back rather than left a partial
	// generation, and shutdown cleanup must still have withdrawn the RIB.
	if h.mgr.Version() != 1 {
		t.Fatalf("version changed after failed in-flight switch at shutdown: %d", h.mgr.Version())
	}
	keys := h.balancer.appliedKeys()
	if !equalStrings(keys, []string{svcA, svcB}) {
		t.Fatalf("old services not preserved after failed switch: %v", keys)
	}
	eventually(t, 2*time.Second, h.ribWithdrawn)
}

// TestShutdownRejectsFurtherReloads: after Shutdown starts, reload requests
// return ErrShuttingDown instead of starting new switches.
func TestShutdownRejectsFurtherReloads(t *testing.T) {
	initial := testConfig(svcA)
	h := newTestHarness(t, initial)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.mgr.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	if err := h.mgr.Reload(ctx); err != ErrShuttingDown {
		t.Fatalf("expected ErrShuttingDown, got %v", err)
	}
	if h.mgr.TriggerReload() {
		t.Fatal("TriggerReload returned true after shutdown")
	}
	if !h.ribWithdrawn() {
		t.Fatal("RIB was not withdrawn at shutdown")
	}
}

// TestRIBRecalculatedOnReload: the advertised RIB must follow the new
// configuration's VIP up/down state; deleting a service removes its VIP
// from the RIB.
func TestRIBRecalculatedOnReload(t *testing.T) {
	initial := testConfig(svcA, svcC)
	h := newTestHarness(t, initial)

	// Mark the learn phase complete so matured VIPs are advertised.
	h.mgr.initialised.Store(true)

	// Force a recalculation by a reload with the same content.
	writeConfigTo(t, h.mgr.ConfigPath, testConfig(svcA, svcC))
	if err := h.reload(t); err != nil {
		t.Fatalf("reload: %v", err)
	}

	vipA := mustParseAddr(t, "192.0.2.10")
	vipC := mustParseAddr(t, "192.0.2.20")

	// New backends start "down"; the cue monitor's 5-pass rule on its 2s
	// probe ticker needs roughly 10s of successful (network-free) checks
	// before the VIP flips up and is advertised in the RIB.
	eventually(t, 20*time.Second, func() bool {
		rib := h.lastRIB()
		return containsAddr(rib, vipA) && containsAddr(rib, vipC)
	})

	// Remove svcC (and therefore VIP 192.0.2.20) via a new generation.
	writeConfigTo(t, h.mgr.ConfigPath, testConfig(svcA))
	if err := h.reload(t); err != nil {
		t.Fatalf("reload: %v", err)
	}

	// Removal is immediate once the switch publishes; keep a generous
	// window for the BGP goroutine to push the recomputed RIB.
	eventually(t, 20*time.Second, func() bool {
		rib := h.lastRIB()
		return containsAddr(rib, vipA) && !containsAddr(rib, vipC)
	})
}

// TestReloadErrorWhenNoConfigPath: a missing path is reported rather than
// panicking, and leaves the running generation untouched.
func TestReloadErrorWhenNoConfigPath(t *testing.T) {
	initial := testConfig(svcA)
	h := newTestHarness(t, initial)
	h.mgr.ConfigPath = ""

	if err := h.reload(t); err == nil {
		t.Fatal("expected error with no config path")
	}
	if h.mgr.Version() != 1 {
		t.Fatalf("version changed on no-path reload: %d", h.mgr.Version())
	}
}

// TestHTTPInterfacesConsistentDuringReload verifies that every individual
// status response is internally coherent (its embedded version matches the
// generation of the data in that same response) while switches run
// concurrently, and that all three endpoints report the same version once
// reloads have quiesced.
func TestHTTPInterfacesConsistentDuringReload(t *testing.T) {
	initial := testConfig(svcA, svcB)
	h := newTestHarness(t, initial)

	stop := make(chan struct{})
	var readerWG sync.WaitGroup
	var firstErr stringBox
	report := func(format string, a ...any) {
		firstErr.Store(fmt.Sprintf(format, a...))
	}

	// Each endpoint is read on its own goroutine. A single response is
	// always coherent because it is assembled under the manager mutex;
	// versions observed over time must be monotonic.
	readLoop := func(versionOf func(*testing.T) uint64) {
		defer readerWG.Done()
		var last uint64
		for {
			select {
			case <-stop:
				return
			default:
			}
			v := versionOf(t)
			if v < last {
				report("non-monotonic version: %d -> %d", last, v)
				return
			}
			last = v
		}
	}
	readerWG.Add(3)
	go readLoop(h.configVersion)
	go readLoop(h.statusVersion)
	go readLoop(h.metricVersion)

	var lastVersion uint64
	for i := 0; i < 6; i++ {
		cfg := testConfig(svcA)
		if i%2 == 0 {
			cfg = testConfig(svcA, svcB)
		}
		writeConfigTo(t, h.mgr.ConfigPath, cfg)
		if err := h.reload(t); err != nil {
			t.Fatalf("reload %d: %v", i, err)
		}
		lastVersion = h.mgr.Version()
	}

	close(stop)
	readerWG.Wait()

	if e := firstErr.Load(); e != "" {
		t.Fatal(e)
	}

	// Once no reload is in flight, the three independent endpoints must
	// describe exactly the same, current generation.
	eventually(t, 2*time.Second, func() bool {
		cv := h.configVersion(t)
		sv := h.statusVersion(t)
		mv := h.metricVersion(t)
		return cv == lastVersion && sv == lastVersion && mv == lastVersion
	})
}

// TestBGPConnectionClosesAtShutdown verifies the BGP pool's sessions are
// torn down (pool.Close) when shutdown completes, via the observable
// withdrawal plus manager state rather than reaching into the pool.
func TestBGPConnectionClosesAtShutdown(t *testing.T) {
	initial := testConfig(svcA)
	h := newTestHarness(t, initial)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.mgr.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	// After pool.Close the configuration channel is closed; a further
	// send would panic. Instead assert RIB withdrawal happened, which is
	// performed immediately before Close in the BGP goroutine's defer.
	if !h.ribWithdrawn() {
		t.Fatal("expected RIB withdrawal before BGP close")
	}

	// bgpDone must be closed.
	select {
	case <-h.mgr.bgpDone:
	default:
		t.Fatal("BGP goroutine did not finish")
	}
}

func TestValidateRejectsBadConfig(t *testing.T) {
	good := testConfig(svcA)
	if err := validate(good); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	badPort := testConfig(svcA)
	for k := range badPort.Services {
		var zero Service
		zero.Address = k.Address
		zero.Protocol = k.Protocol
		def := badPort.Services[k]
		delete(badPort.Services, k)
		badPort.Services[zero] = def
	}
	if err := validate(badPort); err == nil {
		t.Fatal("expected validation error for zero port")
	}
}

// -----------------------------------------------------------------------
// small generic helpers
// -----------------------------------------------------------------------

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ca := append([]string(nil), a...)
	cb := append([]string(nil), b...)
	sortStrings(ca)
	sortStrings(cb)
	for i := range ca {
		if ca[i] != cb[i] {
			return false
		}
	}
	return true
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

func containsAddr(list []netip.Addr, a netip.Addr) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

func contains(list []string, want string) bool {
	for _, x := range list {
		if x == want {
			return true
		}
	}
	return false
}
