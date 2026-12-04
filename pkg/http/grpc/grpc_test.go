package grpc

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/AS203038/looking-glass/pkg/utils"
)

// TestMuxAndHealthcheck verifies Mux mounting and healthcheck loop behavior.
func TestMuxAndHealthcheck(t *testing.T) {
	SetRedis(nil)
	mux := http.NewServeMux()
	rts := utils.RouterMap{
		{
			Config:      &utils.RouterConfig{Name: "router1"},
			HealthCheck: &utils.HealthCheck{Healthy: false},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	<-Mux(ctx, mux, rts)

	ctx2, cancel2 := context.WithCancel(context.Background())
	healthcheckInterval = 2 * time.Millisecond
	defer func() {
		healthcheckInterval = time.Minute
	}()

	mux2 := http.NewServeMux()
	done := Mux(ctx2, mux2, rts)
	time.Sleep(10 * time.Millisecond)
	cancel2()
	<-done
}

// TestMuxHealthcheckCoordinated drives the real Mux healthcheck loop
// against a fake Redis and verifies the loop publishes probe outcomes
// through the coordination path and releases the lease on shutdown.
func TestMuxHealthcheckCoordinated(t *testing.T) {
	f := newFakeRedis(t)
	f.hlen = 1 // BMP active: probeLocal reports healthy
	useRedis(t, f)

	healthcheckInterval = 2 * time.Millisecond
	defer func() { healthcheckInterval = time.Minute }()

	rts := utils.RouterMap{
		{
			Config:      &utils.RouterConfig{Name: "router-mux"},
			HealthCheck: &utils.HealthCheck{Healthy: false},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := Mux(ctx, http.NewServeMux(), rts)

	waitFor(t, 2*time.Second, "coordinated state publish", func() bool {
		_, ok := f.get(healthStateKey("router-mux"))
		return ok
	})
	waitFor(t, 2*time.Second, "local health bit", func() bool {
		return rts[0].HealthCheck.Healthy
	})

	cancel()
	<-done

	if _, ok := f.get(healthLeaseKey("router-mux")); ok {
		t.Fatal("lease left behind after healthcheck loop shutdown")
	}
}

// TestProbeRouterOnce verifies the probeRouterOnce reachability state machine.
func TestProbeRouterOnce(t *testing.T) {
	log := slog.Default()
	ctx := context.Background()

	// No Redis: single-replica behavior, probed locally.
	SetRedis(nil)
	r := newRouter("router-noredis", false)
	probeRouterOnce(ctx, log, r)
	if r.HealthCheck.Healthy {
		t.Errorf("expected router to be unhealthy on SSH failure when Redis is nil")
	}

	// Lease holder with BMP active: probes locally and publishes.
	f := newFakeRedis(t)
	f.hlen = 1
	useRedis(t, f)

	r2 := newRouter("router-bmp", false)
	probeRouterOnce(ctx, log, r2)
	if !r2.HealthCheck.Healthy {
		t.Errorf("expected router to be healthy due to active BMP override")
	}
	if _, ok := f.get(healthStateKey("router-bmp")); !ok {
		t.Errorf("expected lease holder to publish its probe outcome")
	}
	if _, ok := f.get(healthLeaseKey("router-bmp")); ok {
		t.Errorf("expected lease to be released after the probe")
	}

	// Lease held by a peer with published state: adopt the peer state.
	f2 := newFakeRedis(t)
	f2.hlen = 0
	useRedis(t, f2)
	f2.set(healthLeaseKey("router-peer"), "peer-node", 30*time.Second)
	f2.set(healthStateKey("router-peer"),
		`{"healthy":true,"checked":"2026-06-05T08:00:00Z","source":"peer-node"}`, 30*time.Second)

	r3 := newRouter("router-peer", false)
	probeRouterOnce(ctx, log, r3)
	if !r3.HealthCheck.Healthy {
		t.Errorf("expected router to adopt peer health check state and be healthy")
	}

	// Lease held by a peer, state read fails: local fallback probe.
	f3 := newFakeRedis(t)
	f3.hlen = 0
	useRedis(t, f3)
	f3.set(healthLeaseKey("router-readfail"), "peer-node", 30*time.Second)
	f3.setFailReads(true)

	r4 := newRouter("router-readfail", true)
	probeRouterOnce(ctx, log, r4)
	if r4.HealthCheck.Healthy {
		t.Errorf("expected router to fall back to local probe (unhealthy) on state read failure")
	}
	if f3.countCmd("SET", healthStateKey("router-readfail")) != 0 {
		t.Errorf("expected fallback probe to not write shared state")
	}

	// Lease held by a peer, nothing published yet: skip.
	f4 := newFakeRedis(t)
	f4.hlen = 0
	useRedis(t, f4)
	f4.set(healthLeaseKey("router-pending"), "peer-node", 30*time.Second)

	r5 := newRouter("router-pending", false)
	probeRouterOnce(ctx, log, r5)
	if r5.HealthCheck.Healthy {
		t.Errorf("expected router to skip state transition and remain unhealthy when peer state is not yet published")
	}
}

// TestProbeRouterOnceNoCredentials verifies healthcheck when SSH credentials are not configured.
func TestProbeRouterOnceNoCredentials(t *testing.T) {
	log := slog.Default()

	// No SSH credentials, BMP is active (hlen > 0). Router should be healthy.
	f := newFakeRedis(t)
	f.hlen = 1
	useRedis(t, f)

	rActive := newRouter("router_active", false)
	probeRouterOnce(context.Background(), log, rActive)
	if !rActive.HealthCheck.Healthy {
		t.Errorf("expected router to be healthy when SSH credentials are not configured but BMP is active")
	}

	// No SSH credentials, BMP is inactive (hlen = 0). Router should be unhealthy.
	f2 := newFakeRedis(t)
	f2.hlen = 0
	useRedis(t, f2)

	rInactive := newRouter("router_inactive", true)
	probeRouterOnce(context.Background(), log, rInactive)
	if rInactive.HealthCheck.Healthy {
		t.Errorf("expected router to be unhealthy when SSH credentials are not configured and BMP is inactive")
	}
}
