package grpc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// Coordination tuning. These are vars (not consts) so tests can shrink them.
var (
	// healthLeaseTTL is the lifetime of a per-router probe-lease key. The
	// holder must renew before it lapses.
	healthLeaseTTL = 70 * time.Second
	// healthLeaseRenewInterval is how often the holder extends its lease.
	// It is deliberately well below healthLeaseTTL so a single missed or
	// failed renewal does not immediately forfeit the lease.
	healthLeaseRenewInterval = 20 * time.Second
	// healthStateTTL is the lifetime of a published per-router probe-outcome key.
	healthStateTTL = 5 * time.Minute
	// healthReleaseTimeout bounds the best-effort lease release on probe
	// completion or shutdown. It uses a detached context so the release
	// still runs when the probe context is already cancelled.
	healthReleaseTimeout = 5 * time.Second
)

// healthRedis is the optional shared coordination store; nil disables coordination.
var healthRedis *redis.Client

// nodeID identifies this process to peers via the coordination store.
var nodeID = func() string {
	host, _ := os.Hostname()
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s-%s", host, hex.EncodeToString(rnd[:]))
}()

// healthState is the JSON shape stored under [healthStateKey].
type healthState struct {
	Healthy bool      `json:"healthy"`
	Checked time.Time `json:"checked"`
	Source  string    `json:"source"`
}

// SetRedis registers c as the shared coordination store for the
// background health-check loop. A nil c disables coordination. Must
// be called before [Mux].
func SetRedis(c *redis.Client) {
	healthRedis = c
}

// healthLeaseKey returns the Redis key reserving the next probe slot for router.
func healthLeaseKey(router string) string {
	return "lg:health:lease:" + router
}

// healthStateKey returns the Redis key storing the last probe outcome for router.
func healthStateKey(router string) string {
	return "lg:health:state:" + router
}

// healthLeaseRenewScript extends the lease TTL only when the key still
// holds our token, so a lease that was taken over is never revived.
var healthLeaseRenewScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("pexpire", KEYS[1], ARGV[2])
end
return 0
`)

// healthLeaseReleaseScript deletes the lease key only when it still
// holds our token, so a handover to another replica is never undone.
var healthLeaseReleaseScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
end
return 0
`)

// healthLease is a held probe slot for one router. The renewal loop
// keeps the key alive for the duration of the probe; lost is set when
// renewal observes the lease is no longer ours.
type healthLease struct {
	key   string
	token string

	lost atomic.Bool
	stop context.CancelFunc
	done chan struct{}
}

// acquireHealthLease attempts to claim the probe slot for router and
// starts the renewal loop on success. It returns (nil, nil) when
// coordination is disabled or another replica holds the lease, and
// (nil, err) on Redis failure.
func acquireHealthLease(ctx context.Context, router string) (*healthLease, error) {
	if healthRedis == nil {
		return nil, nil
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	token := fmt.Sprintf("%s-%s", nodeID, hex.EncodeToString(rnd[:]))
	key := healthLeaseKey(router)
	ok, err := healthRedis.SetNX(ctx, key, token, healthLeaseTTL).Result()
	if err != nil || !ok {
		return nil, err
	}
	l := &healthLease{key: key, token: token, done: make(chan struct{})}
	l.startRenewal(ctx)
	return l, nil
}

// startRenewal launches the loop that extends the lease until ctx is
// cancelled or [healthLease.release] is called. A failed or rejected
// renewal marks the lease lost and ends the loop.
func (l *healthLease) startRenewal(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	l.stop = cancel
	go func() {
		defer close(l.done)
		ticker := time.NewTicker(healthLeaseRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				ok, err := l.renew(ctx)
				if err != nil || !ok {
					l.lost.Store(true)
					return
				}
			}
		}
	}()
}

// renew extends the lease TTL iff the key still carries our token.
func (l *healthLease) renew(ctx context.Context) (bool, error) {
	n, err := healthLeaseRenewScript.Run(ctx, healthRedis, []string{l.key},
		l.token, int64(healthLeaseTTL/time.Millisecond)).Int()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// verify confirms against the store that the lease is still ours. It
// must be called before publishing a probe outcome or flipping health
// state; a false result or an error means the outcome must not be
// written to shared state.
func (l *healthLease) verify(ctx context.Context) (bool, error) {
	if l.lost.Load() {
		return false, nil
	}
	v, err := healthRedis.Get(ctx, l.key).Result()
	if err == redis.Nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return v == l.token, nil
}

// release stops the renewal loop and deletes the lease key if it is
// still ours, letting the next replica take over immediately instead
// of waiting out the TTL. It runs on a detached context so it also
// works after the probe context was cancelled; the key's TTL bounds
// the worst case if the delete itself fails.
func (l *healthLease) release() {
	if l.stop != nil {
		l.stop()
		<-l.done
	}
	ctx, cancel := context.WithTimeout(context.Background(), healthReleaseTimeout)
	defer cancel()
	_ = healthLeaseReleaseScript.Run(ctx, healthRedis, []string{l.key}, l.token).Err()
}

// readHealthState returns the most recent probe outcome for router.
// The bool is false when no outcome has been published or when
// coordination is disabled.
func readHealthState(ctx context.Context, router string) (healthState, bool, error) {
	var s healthState
	if healthRedis == nil {
		return s, false, nil
	}
	raw, err := healthRedis.Get(ctx, healthStateKey(router)).Result()
	if err == redis.Nil {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return s, false, err
	}
	return s, true, nil
}

// writeHealthState publishes the probe outcome for router. A nil
// [healthRedis] is a no-op.
func writeHealthState(ctx context.Context, router string, s healthState) error {
	if healthRedis == nil {
		return nil
	}
	buf, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return healthRedis.Set(ctx, healthStateKey(router), buf, healthStateTTL).Err()
}
