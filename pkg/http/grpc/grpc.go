// Package grpc wires the LookingGlassService into a [http.ServeMux]
// and drives the background router health-check loop.
package grpc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/grpchealth/v2"
	"github.com/AS203038/looking-glass/pkg/bmp"
	"github.com/AS203038/looking-glass/pkg/logging"
	"github.com/AS203038/looking-glass/pkg/utils"
	"github.com/AS203038/looking-glass/protobuf/lookingglass/v0/lookingglassconnect"
)

// Health is the process-wide [grpchealth.Checker].
var Health = grpchealth.NewStaticChecker(lookingglassconnect.LookingGlassServiceName)

// maxRequestBytes bounds the size of a single inbound RPC message. Requests
// carry a router id plus a target, peer, or AS-path expression, so 1 MiB is
// orders of magnitude above any legitimate payload.
const maxRequestBytes = 1 << 20

var healthcheckInterval = time.Minute

// Mux mounts the LookingGlassService and the gRPC health endpoint onto
// mux, marks the service as Serving, and launches the [healthcheck] loop.
// The returned channel is closed when the loop returns after ctx is cancelled.
func Mux(ctx context.Context, mux *http.ServeMux, rts utils.RouterMap) <-chan struct{} {
	server := newServer(NewLookingGlassService(ctx, rts))
	grpchealth.Register(server, Health)
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(maxRequestBytes))
	Health.SetStatus(lookingglassconnect.LookingGlassServiceName, grpchealth.StatusServing)
	done := make(chan struct{})
	go func() {
		defer close(done)
		healthcheck(ctx, rts)
	}()
	return done
}

// newServer returns a Connect server with svc registered and the error codes of publicErrors.
func newServer(svc lookingglassconnect.LookingGlassServiceHandler) *connect.Server {
	server := connect.NewServer(publicErrorInterceptor)
	lookingglassconnect.RegisterLookingGlassServiceHandler(server, svc)
	return server
}

// healthcheck runs one [probeRouterOnce] sweep per minute over rts
// and returns when ctx is cancelled.
func healthcheck(ctx context.Context, rts utils.RouterMap) {
	log := logging.Component("health")
	if healthRedis != nil {
		log.Info("healthcheck coordinated via redis",
			slog.String("node", nodeID),
			slog.Duration("lease_ttl", healthLeaseTTL),
			slog.Duration("state_ttl", healthStateTTL))
	} else {
		log.Info("healthcheck uncoordinated; every replica probes every router")
	}
	ticker := time.NewTicker(healthcheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			log.Debug("healthcheck tick", slog.Int("routers", len(rts)))
			for _, r := range rts {
				probeRouterOnce(ctx, log, r)
			}
		}
	}
}

// healthProbe performs one local probe of r. It is a var so tests can
// substitute a controlled probe; production always uses [probeLocal].
var healthProbe = probeLocal

// probeLocal performs a single local probe on r. It returns whether the probe succeeded (is healthy) and any associated error.
func probeLocal(ctx context.Context, r *utils.RouterInstance) (bool, error) {
	r.HealthCheck.Checked = time.Now()
	if r.Config.HasSSHCredentials() {
		probeErr := r.Healthcheck(ctx)
		healthy := probeErr == nil
		if !healthy && bmp.IsBMPActive(ctx, healthRedis, r.Config.Name) {
			r.HealthCheck.Healthy = true
			return true, nil
		}
		// r.HealthCheck.Healthy is already set by r.Healthcheck()
		return healthy, probeErr
	}

	// No SSH credentials configured. We rely solely on BMP activity.
	if bmp.IsBMPActive(ctx, healthRedis, r.Config.Name) {
		r.HealthCheck.Healthy = true
		return true, nil
	}
	r.HealthCheck.Healthy = false
	return false, errors.New("no SSH credentials configured and BMP is inactive")
}

// probeRouterOnce runs one health sweep for r. With [healthRedis]
// configured the probe is coordinated: the replica holding the lease
// probes, renews the lease for the whole probe, and publishes via
// [writeHealthState] only after confirming the lease is still its own;
// every other replica adopts the published state via [readHealthState].
// Redis failures fall back to a local probe whose result is applied
// locally but never written to shared state. Without [healthRedis] r
// is probed locally, exactly as an uncoordinated single replica.
// The resulting Healthy bit is applied to r's [utils.HealthCheck]
// record and the gRPC health checker.
func probeRouterOnce(ctx context.Context, log *slog.Logger, r *utils.RouterInstance) {
	prev := r.HealthCheck.Healthy

	if healthRedis == nil {
		probeStart := time.Now()
		healthy, probeErr := healthProbe(ctx, r)
		logProbeOutcome(log, r, healthy, probeErr, time.Since(probeStart))
		applyHealthTransition(log, r, prev, healthy, probeErr, "local")
		return
	}

	lease, err := acquireHealthLease(ctx, r.Config.Name)
	if err != nil {
		log.Warn("healthcheck lease acquire failed; probing locally",
			slog.String("router", r.Config.Name),
			slog.Any("err", err))
		probeLocalFallback(ctx, log, r, prev)
		return
	}

	if lease == nil {
		state, ok, err := readHealthState(ctx, r.Config.Name)
		if err != nil {
			log.Warn("healthcheck state read failed; probing locally",
				slog.String("router", r.Config.Name),
				slog.Any("err", err))
			probeLocalFallback(ctx, log, r, prev)
			return
		}
		if !ok {
			log.Debug("healthcheck state not yet published; skipping",
				slog.String("router", r.Config.Name))
			return
		}
		log.Debug("healthcheck adopted peer state",
			slog.String("router", r.Config.Name),
			slog.String("peer", state.Source),
			slog.Bool("healthy", state.Healthy),
			slog.Time("checked", state.Checked))
		r.HealthCheck.Healthy = state.Healthy
		r.HealthCheck.Checked = state.Checked
		applyHealthTransition(log, r, prev, state.Healthy, nil, "peer:"+state.Source)
		return
	}

	// Lease held: probe while the renewal loop keeps the lease alive,
	// then publish only if the lease is verifiably still ours. The
	// deferred release hands the slot to the next replica immediately,
	// including on cancellation.
	defer lease.release()

	probeStart := time.Now()
	healthy, probeErr := healthProbe(ctx, r)
	probeDur := time.Since(probeStart)
	logProbeOutcome(log, r, healthy, probeErr, probeDur)

	if ctx.Err() != nil {
		log.Debug("healthcheck probe cancelled; discarding result",
			slog.String("router", r.Config.Name))
		return
	}

	owned, verr := lease.verify(ctx)
	switch {
	case verr != nil:
		// Redis trouble: apply the probe outcome locally only; the
		// next sweep re-enters the coordination path.
		log.Warn("healthcheck lease verify failed; applying result locally only",
			slog.String("router", r.Config.Name),
			slog.Any("err", verr))
		applyHealthTransition(log, r, prev, healthy, probeErr, "fallback")
		return
	case !owned:
		log.Warn("healthcheck lease lost during probe; discarding result",
			slog.String("router", r.Config.Name),
			slog.Duration("duration", probeDur))
		return
	}

	if werr := writeHealthState(ctx, r.Config.Name, healthState{
		Healthy: healthy,
		Checked: time.Now(),
		Source:  nodeID,
	}); werr != nil {
		log.Warn("healthcheck state publish failed",
			slog.String("router", r.Config.Name),
			slog.Any("err", werr))
	}
	applyHealthTransition(log, r, prev, healthy, probeErr, "local")
}

// probeLocalFallback probes r directly after a coordination failure.
// The outcome is applied to the local health records only; nothing is
// written to shared state, so a Redis failure is never recorded as a
// router being healthy or unhealthy for other replicas.
func probeLocalFallback(ctx context.Context, log *slog.Logger, r *utils.RouterInstance, prev bool) {
	probeStart := time.Now()
	healthy, probeErr := healthProbe(ctx, r)
	if ctx.Err() != nil {
		return
	}
	log.Debug("healthcheck fallback probe complete",
		slog.String("router", r.Config.Name),
		slog.Duration("duration", time.Since(probeStart)),
		slog.Bool("healthy", healthy))
	applyHealthTransition(log, r, prev, healthy, probeErr, "fallback")
}

// logProbeOutcome emits the per-probe debug line.
func logProbeOutcome(log *slog.Logger, r *utils.RouterInstance, healthy bool, probeErr error, dur time.Duration) {
	if healthy {
		log.Debug("healthcheck probe ok",
			slog.String("router", r.Config.Name),
			slog.Duration("duration", dur))
		return
	}
	log.Debug("healthcheck probe failed",
		slog.String("router", r.Config.Name),
		slog.Duration("duration", dur),
		slog.Any("err", probeErr))
}

// applyHealthTransition flips the gRPC health status for r when its
// healthy bit changed between prev and now, emitting source and err
// as context on the transition log line.
func applyHealthTransition(log *slog.Logger, r *utils.RouterInstance, prev, now bool, err error, source string) {
	if prev == now {
		return
	}
	if now {
		Health.SetStatus(lookingglassconnect.LookingGlassServiceName+"/"+r.Config.Name, grpchealth.StatusServing)
		log.Info("router healthy",
			slog.String("router", r.Config.Name),
			slog.String("source", source))
		return
	}
	Health.SetStatus(lookingglassconnect.LookingGlassServiceName+"/"+r.Config.Name, grpchealth.StatusNotServing)
	log.Warn("router unhealthy",
		slog.String("router", r.Config.Name),
		slog.String("source", source),
		slog.Any("err", err))
}
