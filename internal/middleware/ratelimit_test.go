package middleware

import (
	"testing"
	"time"
)

func TestMemoryBackendAllow(t *testing.T) {
	mb := mustMemory(t)

	for i := range 3 {
		if !mb.Allow("test-key", 3, time.Minute) {
			t.Fatalf("request %d should be allowed", i+1)
		}
	}

	if mb.Allow("test-key", 3, time.Minute) {
		t.Fatal("4th request should be denied")
	}
}

func TestMemoryBackendDifferentKeys(t *testing.T) {
	mb := mustMemory(t)

	if !mb.Allow("key-a", 2, time.Minute) {
		t.Fatal("key-a request 1 should be allowed")
	}
	if !mb.Allow("key-a", 2, time.Minute) {
		t.Fatal("key-a request 2 should be allowed")
	}
	if mb.Allow("key-a", 2, time.Minute) {
		t.Fatal("key-a request 3 should be denied")
	}

	if !mb.Allow("key-b", 2, time.Minute) {
		t.Fatal("key-b request 1 should be allowed")
	}
}

// Windows are aligned to the epoch, so the next window begins at a
// fixed boundary. A caller who overspends one window gets a fresh
// allowance in the next, and the counter does not reset relative to
// the first request.
func TestMemoryBackendWindowReset(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	mb := newMemoryBackend(0, clock.Now)
	defer mb.Stop()

	window := 50 * time.Millisecond

	clock.Set(time.Unix(0, 0))
	for range 2 {
		if !mb.Allow("key", 2, window) {
			t.Fatal("within the limit, should be allowed")
		}
	}
	if mb.Allow("key", 2, window) {
		t.Fatal("over the limit, should be denied")
	}

	clock.Advance(window)
	if !mb.Allow("key", 2, window) {
		t.Fatal("should be allowed in the next window")
	}
}

func TestMemoryBackendCleanup(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	mb := newMemoryBackend(0, clock.Now)
	defer mb.Stop()

	mb.Allow("old-key", 10, 50*time.Millisecond)

	// Ten minutes on: the window closed long ago.
	clock.Advance(10 * time.Minute)

	mb.cleanup()

	mb.mu.Lock()
	_, exists := mb.visitors[visitorKey("old-key", 50*time.Millisecond)]
	mb.mu.Unlock()

	if exists {
		t.Fatal("old-key should be cleaned up")
	}
}

// The sweeper runs on a fixed one-minute tick, so it has to look at
// each entry's own window. Deleting a counter whose window is still
// open resets the caller's allowance early — with the old flat
// five-minute threshold, an hour-long budget refilled twelve times an
// hour.
func TestMemoryBackendCleanupKeepsLiveLongWindows(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	mb := newMemoryBackend(0, clock.Now)
	defer mb.Stop()

	base := time.Unix(0, 0)
	clock.Set(base)
	mb.Allow("otp:1.2.3.4", 2, time.Hour)
	mb.Allow("otp:1.2.3.4", 2, time.Hour)

	// Twenty minutes in: past any flat threshold, nowhere near the
	// window's end.
	clock.Advance(20 * time.Minute)
	mb.cleanup()

	if mb.Allow("otp:1.2.3.4", 2, time.Hour) {
		t.Fatal("counter was swept mid-window — the caller got a fresh allowance")
	}
}

// A caller who never stops sending must still roll over when the
// window ends. The previous idle-based reset kept them locked out for
// as long as they kept trying.
func TestMemoryBackendWindowRollsOverWhileBusy(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	mb := newMemoryBackend(0, clock.Now)
	defer mb.Stop()

	window := time.Minute
	for range 2 {
		mb.Allow("busy", 2, window)
	}
	if mb.Allow("busy", 2, window) {
		t.Fatal("third request should be denied")
	}

	// Hit it throughout the window, then check the next one opens.
	for range 10 {
		clock.Advance(window / 10)
		mb.Allow("busy", 2, window)
	}
	// Still the same window until it crosses the boundary; now move to
	// the next one.
	clock.Advance(window)
	if !mb.Allow("busy", 2, window) {
		t.Fatal("still denied after the window closed — reset depends on going idle")
	}
}

// Different-window scopes never share a counter even when they arrive
// on the same key prefix.
func TestMemoryBackendScopesDoNotShare(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	mb := newMemoryBackend(0, clock.Now)
	defer mb.Stop()

	minuteKey := "ip:auth:1.2.3.4"
	hourKey := "ip:otp_send:1.2.3.4"

	for range 3 {
		mb.Allow(minuteKey, 3, time.Minute)
	}
	if mb.Allow(minuteKey, 3, time.Minute) {
		t.Fatal("minute scope should be exhausted")
	}
	if !mb.Allow(hourKey, 3, time.Hour) {
		t.Fatal("hour scope must not be affected by the minute scope")
	}
}

// A window id mismatch on the injected window is a fresh counter, not
// a silently reused one: the map keys on (key, windowStart), so a
// shorter window nested inside a longer one does not steal its budget.
func TestMemoryBackendWindowLengthsAreIsolated(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	mb := newMemoryBackend(0, clock.Now)
	defer mb.Stop()

	// Same key, two window lengths. The shorter one resets first.
	for range 2 {
		mb.Allow("k", 2, 10*time.Minute)
	}
	clock.Advance(5 * time.Minute)
	for range 2 {
		mb.Allow("k", 2, time.Minute)
	}
	if mb.Allow("k", 2, 10*time.Minute) {
		t.Fatal("the 10-minute budget must not be refilled by the 1-minute one")
	}
}

// Stop is idempotent and ends the sweeper goroutine.
func TestMemoryBackendSweeperStops(t *testing.T) {
	mb := newMemoryBackend(time.Hour, time.Now)
	mb.Stop()
	select {
	case <-mb.Stopped():
	case <-time.After(time.Second):
		t.Fatal("sweeper did not exit after Stop")
	}
	mb.Stop() // second call must not panic or block
}
