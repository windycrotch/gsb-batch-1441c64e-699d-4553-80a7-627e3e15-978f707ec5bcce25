package grpc

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/grpchealth/v2"
	"github.com/AS203038/looking-glass/pkg/utils"
	"github.com/AS203038/looking-glass/protobuf/lookingglass/v0/lookingglassconnect"
	"github.com/redis/go-redis/v9"
)

// redisClient returns a go-redis client connected to f.
func redisClient(f *fakeRedis) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: f.addr(), Protocol: 2})
}

// useRedis installs a client to f as the coordination store for the
// duration of the test.
func useRedis(t *testing.T, f *fakeRedis) {
	t.Helper()
	c := redisClient(f)
	SetRedis(c)
	t.Cleanup(func() {
		SetRedis(nil)
		c.Close()
	})
}

// fastLease shrinks the lease timing for the duration of the test.
func fastLease(t *testing.T, ttl, renewInterval time.Duration) {
	t.Helper()
	origTTL, origInterval := healthLeaseTTL, healthLeaseRenewInterval
	healthLeaseTTL, healthLeaseRenewInterval = ttl, renewInterval
	t.Cleanup(func() {
		healthLeaseTTL, healthLeaseRenewInterval = origTTL, origInterval
	})
}

// stubProbe replaces the local probe for the duration of the test.
func stubProbe(t *testing.T, fn func(context.Context, *utils.RouterInstance) (bool, error)) {
	t.Helper()
	orig := healthProbe
	healthProbe = fn
	t.Cleanup(func() { healthProbe = orig })
}

// healthyStub returns a probe stub reporting healthy and recording the
// outcome on the router's HealthCheck, like probeLocal does.
func healthyStub(healthy bool) func(context.Context, *utils.RouterInstance) (bool, error) {
	return func(_ context.Context, r *utils.RouterInstance) (bool, error) {
		r.HealthCheck.Checked = time.Now()
		r.HealthCheck.Healthy = healthy
		if healthy {
			return true, nil
		}
		return false, errors.New("stub probe failure")
	}
}

func newRouter(name string, healthy bool) *utils.RouterInstance {
	return &utils.RouterInstance{
		Config:      &utils.RouterConfig{Name: name},
		HealthCheck: &utils.HealthCheck{Healthy: healthy},
	}
}

// routerHealth returns the gRPC health status registered for router.
func routerHealth(t *testing.T, router string) (grpchealth.Status, bool) {
	t.Helper()
	resp, err := Health.Check(context.Background(), &grpchealth.CheckRequest{
		Service: lookingglassconnect.LookingGlassServiceName + "/" + router,
	})
	if err != nil {
		return 0, false
	}
	return resp.Status, true
}

// TestHealthCoordination exercises the Redis coordination primitives:
// acquire, renew, verify, release, handover, and state read/write.
func TestHealthCoordination(t *testing.T) {
	f := newFakeRedis(t)
	useRedis(t, f)
	fastLease(t, 10*time.Second, time.Hour) // no background renewal here

	ctx := context.Background()

	// Acquire stores a unique token.
	l1, err := acquireHealthLease(ctx, "router1")
	if err != nil {
		t.Fatalf("acquireHealthLease: %v", err)
	}
	if l1 == nil {
		t.Fatal("expected to hold the lease")
	}
	if v, ok := f.get(healthLeaseKey("router1")); !ok || v != l1.token {
		t.Fatalf("lease key holds %q, want our token", v)
	}

	// A second acquirer is denied while we hold it.
	l2, err := acquireHealthLease(ctx, "router1")
	if err != nil || l2 != nil {
		t.Fatalf("second acquire: lease=%v err=%v, want nil,nil", l2, err)
	}

	// Verify and renew confirm ownership.
	owned, err := l1.verify(ctx)
	if err != nil || !owned {
		t.Fatalf("verify: owned=%v err=%v", owned, err)
	}
	f.set(healthLeaseKey("router1"), l1.token, 50*time.Millisecond)
	ok, err := l1.renew(ctx)
	if err != nil || !ok {
		t.Fatalf("renew: ok=%v err=%v", ok, err)
	}
	if d := f.expireIn(healthLeaseKey("router1")); d <= 5*time.Second {
		t.Fatalf("renew did not extend TTL, remaining %v", d)
	}

	// Losing the key to another token fails verify and renew, and
	// release must not delete the other replica's lease.
	f.set(healthLeaseKey("router1"), "other-node", 30*time.Second)
	owned, err = l1.verify(ctx)
	if err != nil || owned {
		t.Fatalf("verify after takeover: owned=%v err=%v", owned, err)
	}
	ok, err = l1.renew(ctx)
	if err != nil || ok {
		t.Fatalf("renew after takeover: ok=%v err=%v", ok, err)
	}
	l1.release()
	if v, ok := f.get(healthLeaseKey("router1")); !ok || v != "other-node" {
		t.Fatalf("release deleted another replica's lease: %q ok=%v", v, ok)
	}

	// Releasing our own lease hands the slot over immediately.
	l3, err := acquireHealthLease(ctx, "router-handover")
	if err != nil || l3 == nil {
		t.Fatalf("acquire handover lease: %v", err)
	}
	l3.release()
	if _, ok := f.get(healthLeaseKey("router-handover")); ok {
		t.Fatal("lease key still present after release")
	}
	l4, err := acquireHealthLease(ctx, "router-handover")
	if err != nil || l4 == nil {
		t.Fatalf("immediate re-acquire after release: %v", err)
	}
	l4.release()

	// State write/read roundtrip.
	want := healthState{Healthy: true, Checked: time.Now().Truncate(time.Millisecond), Source: "test-node"}
	if err := writeHealthState(ctx, "router1", want); err != nil {
		t.Fatalf("writeHealthState: %v", err)
	}
	got, ok, err := readHealthState(ctx, "router1")
	if err != nil || !ok {
		t.Fatalf("readHealthState: ok=%v err=%v", ok, err)
	}
	if !got.Healthy || got.Source != "test-node" || !got.Checked.Equal(want.Checked) {
		t.Fatalf("state mismatch: %+v want %+v", got, want)
	}
	if _, ok, err := readHealthState(ctx, "never-published"); err != nil || ok {
		t.Fatalf("readHealthState missing: ok=%v err=%v", ok, err)
	}

	// Nil client disables coordination.
	SetRedis(nil)
	if l, err := acquireHealthLease(ctx, "router1"); l != nil || err != nil {
		t.Fatalf("nil redis acquire: %v %v", l, err)
	}
	if _, ok, _ := readHealthState(ctx, "router1"); ok {
		t.Fatal("nil redis readHealthState reported state")
	}
	if err := writeHealthState(ctx, "router1", healthState{}); err != nil {
		t.Fatalf("nil redis writeHealthState: %v", err)
	}
}

// TestHealthLeaseRenewedDuringProbe verifies that a probe outliving the
// bare lease TTL keeps the lease via renewal, publishes its result, and
// releases the lease at the end.
func TestHealthLeaseRenewedDuringProbe(t *testing.T) {
	f := newFakeRedis(t)
	useRedis(t, f)
	fastLease(t, 300*time.Millisecond, 60*time.Millisecond)
	stubProbe(t, func(_ context.Context, r *utils.RouterInstance) (bool, error) {
		time.Sleep(350 * time.Millisecond) // outlives the un-renewed TTL
		r.HealthCheck.Healthy = true
		r.HealthCheck.Checked = time.Now()
		return true, nil
	})

	r := newRouter("router-renew", false)
	probeRouterOnce(context.Background(), slog.Default(), r)

	if n := f.countCmd("EVAL", "pexpire"); n < 2 {
		t.Fatalf("expected lease renewals during probe, got %d", n)
	}
	if _, ok := f.get(healthStateKey("router-renew")); !ok {
		t.Fatal("probe outcome was not published")
	}
	if _, ok := f.get(healthLeaseKey("router-renew")); ok {
		t.Fatal("lease was not released after the probe")
	}
	if !r.HealthCheck.Healthy {
		t.Fatal("local health bit not applied")
	}
	status, registered := routerHealth(t, "router-renew")
	if !registered || status != grpchealth.StatusServing {
		t.Fatalf("gRPC health not flipped to serving: %v registered=%v", status, registered)
	}
}

// TestHealthLeaseLostDuringProbe verifies that a replica losing its
// lease mid-probe neither publishes the outcome nor flips health, and
// does not delete the other replica's lease.
func TestHealthLeaseLostDuringProbe(t *testing.T) {
	f := newFakeRedis(t)
	useRedis(t, f)
	fastLease(t, 10*time.Second, 20*time.Millisecond)

	proceed := make(chan struct{})
	stubProbe(t, func(_ context.Context, r *utils.RouterInstance) (bool, error) {
		<-proceed // the test steals the lease while we "probe"
		return true, nil
	})

	r := newRouter("router-lost", false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		probeRouterOnce(context.Background(), slog.Default(), r)
	}()

	waitFor(t, 2*time.Second, "lease acquire", func() bool {
		_, ok := f.get(healthLeaseKey("router-lost"))
		return ok
	})
	f.set(healthLeaseKey("router-lost"), "other-node", 30*time.Second)
	close(proceed)
	<-done

	if _, ok := f.get(healthStateKey("router-lost")); ok {
		t.Fatal("outcome published despite lost lease")
	}
	if f.countCmd("SET", healthStateKey("router-lost")) != 0 {
		t.Fatal("state key written despite lost lease")
	}
	if v, ok := f.get(healthLeaseKey("router-lost")); !ok || v != "other-node" {
		t.Fatalf("other replica's lease removed: %q ok=%v", v, ok)
	}
	if _, registered := routerHealth(t, "router-lost"); registered {
		t.Fatal("gRPC health flipped despite lost lease")
	}
}

// TestHealthRedisFailureFallbackAndRecovery verifies that a Redis
// outage falls back to a local probe without touching shared state, and
// that the next sweep after recovery coordinates again.
func TestHealthRedisFailureFallbackAndRecovery(t *testing.T) {
	f := newFakeRedis(t)
	useRedis(t, f)
	fastLease(t, 10*time.Second, time.Hour)
	stubProbe(t, healthyStub(true))

	r := newRouter("router-outage", false)

	// Redis writes fail: lease acquire errors, local fallback kicks in.
	f.setFailWrites(true)
	probeRouterOnce(context.Background(), slog.Default(), r)

	if !r.HealthCheck.Healthy {
		t.Fatal("fallback probe result not applied locally")
	}
	if _, ok := f.get(healthStateKey("router-outage")); ok {
		t.Fatal("fallback wrote to shared state")
	}
	if f.countCmd("SET", healthStateKey("router-outage")) != 0 {
		t.Fatal("state key written during outage")
	}

	// Redis recovers: the next sweep coordinates and publishes.
	f.setFailWrites(false)
	probeRouterOnce(context.Background(), slog.Default(), r)

	if _, ok := f.get(healthStateKey("router-outage")); !ok {
		t.Fatal("post-recovery sweep did not publish state")
	}
	if _, ok := f.get(healthLeaseKey("router-outage")); ok {
		t.Fatal("lease not released after post-recovery sweep")
	}
}

// TestHealthStateReadFailureFallback verifies that a replica not
// holding the lease falls back to a local probe when the shared state
// cannot be read, without writing anything back.
func TestHealthStateReadFailureFallback(t *testing.T) {
	f := newFakeRedis(t)
	useRedis(t, f)
	fastLease(t, 10*time.Second, time.Hour)
	stubProbe(t, healthyStub(false))

	// Another replica holds the lease; no state published yet.
	f.set(healthLeaseKey("router-readerr"), "peer-node", 30*time.Second)
	f.setFailReads(true)

	r := newRouter("router-readerr", true)
	probeRouterOnce(context.Background(), slog.Default(), r)

	if r.HealthCheck.Healthy {
		t.Fatal("fallback probe result not applied locally")
	}
	if _, ok := f.get(healthStateKey("router-readerr")); ok {
		t.Fatal("fallback wrote to shared state")
	}
	if f.countCmd("SET", healthStateKey("router-readerr")) != 0 {
		t.Fatal("state key written during read outage")
	}
}

// TestHealthProbeCancellation verifies that cancelling mid-probe stops
// renewal, skips the write-back, and still releases the lease.
func TestHealthProbeCancellation(t *testing.T) {
	f := newFakeRedis(t)
	useRedis(t, f)
	fastLease(t, 300*time.Millisecond, 50*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	stubProbe(t, func(ctx context.Context, _ *utils.RouterInstance) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	})

	r := newRouter("router-cancel", false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		probeRouterOnce(ctx, slog.Default(), r)
	}()

	waitFor(t, 2*time.Second, "lease acquire", func() bool {
		_, ok := f.get(healthLeaseKey("router-cancel"))
		return ok
	})
	cancel()
	<-done

	if _, ok := f.get(healthLeaseKey("router-cancel")); ok {
		t.Fatal("lease not released after cancellation")
	}
	if _, ok := f.get(healthStateKey("router-cancel")); ok {
		t.Fatal("outcome published despite cancellation")
	}
	if f.countCmd("SET", healthStateKey("router-cancel")) != 0 {
		t.Fatal("state key written despite cancellation")
	}
	// Renewal stopped: no further renew calls after a grace period.
	n := f.countCmd("EVAL", "pexpire")
	time.Sleep(150 * time.Millisecond)
	if m := f.countCmd("EVAL", "pexpire"); m != n {
		t.Fatalf("renewal continued after cancellation: %d -> %d", n, m)
	}
}
