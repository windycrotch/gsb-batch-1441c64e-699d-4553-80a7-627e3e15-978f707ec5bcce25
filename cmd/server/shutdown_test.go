package main

import (
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/middleware"
)

// newTestServer starts a real HTTP server on a loopback port with the
// given handler. It returns the server and a function that closes the
// listener once the test is done.
func newTestServer(t *testing.T, handler http.Handler) (*http.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		_ = srv.Close()
	})
	return srv, ln.Addr().String()
}

// Sending one SIGTERM makes the server stop accepting new requests
// (the listener is closed) and finish the ones already in flight. The
// in-flight handler completes before gracefulShutdown returns cleaned,
// and the rate-limit sweeper is stopped on the way.
func TestGracefulShutdownStopsAcceptingButFinishesInFlight(t *testing.T) {
	gin.SetMode(gin.TestMode)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	r := gin.New()
	r.GET("/slow", func(c *gin.Context) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		c.Status(http.StatusOK)
	})
	srv, addr := newTestServer(t, r)

	// Fire one in-flight request and wait until the handler is running.
	reqDone := make(chan int, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/slow")
		if err != nil {
			reqDone <- -1
			return
		}
		resp.Body.Close()
		reqDone <- resp.StatusCode
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight handler never started")
	}

	// SIGTERM path. main blocks on the first signal, then hands the
	// channel to gracefulShutdown to watch for a repeat; mirror that.
	quit := make(chan os.Signal, 2)
	quit <- syscall.SIGTERM
	<-quit

	var sweeperStopped atomic.Bool
	stopRateLimit := func() { sweeperStopped.Store(true) }

	// Run gracefulShutdown in the background: it drains, so it must not
	// block the test's release below.
	done := make(chan int, 1)
	go func() {
		done <- gracefulShutdown(srv, quit, func() {}, stopRateLimit, 3*time.Second, discardLogger())
	}()

	// Give Shutdown a moment to close the listener, then confirm a new
	// request is refused rather than served.
	time.Sleep(50 * time.Millisecond)
	if _, err := net.Dial("tcp", addr); err == nil {
		// The OS may accept a brief backlog; a completed HTTP request
		// is the real check. Use a short timeout client.
		client := &http.Client{Timeout: 200 * time.Millisecond}
		if resp, err := client.Get("http://" + addr + "/slow"); err == nil {
			resp.Body.Close()
			t.Fatal("new request was served after shutdown began")
		}
	}

	if !sweeperStopped.Load() {
		t.Fatal("rate-limit sweeper was not stopped during shutdown")
	}

	// Let the in-flight request finish; Shutdown should then return
	// clean.
	close(release)
	select {
	case code := <-reqDone:
		if code != http.StatusOK {
			t.Fatalf("in-flight request = %d, want 200 (it must finish)", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
	select {
	case code := <-done:
		if code != shutdownClean {
			t.Fatalf("gracefulShutdown = %d, want clean", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gracefulShutdown did not return after the drain completed")
	}
}

// A second termination signal ends the shutdown immediately, even with a
// handler still stuck: the process must not hang.
func TestRepeatSignalForcesShutdown(t *testing.T) {
	gin.SetMode(gin.TestMode)

	block := make(chan struct{})
	defer close(block)
	r := gin.New()
	r.GET("/stuck", func(c *gin.Context) { <-block })

	srv, addr := newTestServer(t, r)
	go func() {
		_, _ = http.Get("http://" + addr + "/stuck")
	}()
	// Wait for the handler to be in flight.
	time.Sleep(100 * time.Millisecond)

	// A second signal after the first has been consumed (main's drain)
	// forces an immediate exit.
	quit := make(chan os.Signal, 2)
	quit <- syscall.SIGTERM // the first signal main blocks on, then drains
	<-quit
	quit <- syscall.SIGTERM // the repeat, which gracefulShutdown watches for

	// Use a generous deadline; the repeat signal should beat it.
	start := time.Now()
	code := gracefulShutdown(srv, quit, func() {}, func() {}, time.Minute, discardLogger())
	if code != shutdownForced {
		t.Fatalf("repeat signal returned %d, want forced", code)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("repeat signal took %v to return; it should be immediate", elapsed)
	}
}

// A stuck in-flight request past the deadline forces the exit: the
// shutdown must not wait forever.
func TestShutdownDeadlineForcesExit(t *testing.T) {
	gin.SetMode(gin.TestMode)

	block := make(chan struct{})
	defer close(block)
	r := gin.New()
	r.GET("/stuck", func(c *gin.Context) { <-block })

	srv, addr := newTestServer(t, r)
	go func() {
		_, _ = http.Get("http://" + addr + "/stuck")
	}()
	time.Sleep(100 * time.Millisecond)

	quit := make(chan os.Signal, 2)
	quit <- syscall.SIGTERM // the first signal, consumed by main's drain
	<-quit

	// A short deadline so the test does not wait a real 15s. No second
	// signal: only the deadline can end this.
	start := time.Now()
	code := gracefulShutdown(srv, quit, func() {}, func() {}, 150*time.Millisecond, discardLogger())
	if code != shutdownForced {
		t.Fatalf("deadline returned %d, want forced", code)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("deadline shutdown took %v; it should end near the 150ms deadline", elapsed)
	}
}

// The in-process limiter's sweeper really exits on Stop, so no
// rate-limit goroutine outlives a shutdown. This exercises the exact
// hook main calls: installing a backend stops the one it replaces, and
// StopRateLimitBackend stops the installed one.
func TestRateLimitSweeperExitsOnShutdown(t *testing.T) {
	a := &recordingBackend{}
	b := &recordingBackend{}
	// Leave the package default on a fresh backend afterwards, so this
	// test's global swaps cannot affect another test's limiter.
	t.Cleanup(func() { middleware.SetRateLimitBackend(middleware.NewMemoryBackend()) })

	middleware.SetRateLimitBackend(a)
	middleware.SetRateLimitBackend(b) // installing b must stop a
	if !a.stopped.Load() {
		t.Fatal("the replaced backend's sweeper was not stopped")
	}

	middleware.StopRateLimitBackend() // must stop b
	if !b.stopped.Load() {
		t.Fatal("StopRateLimitBackend did not stop the installed backend")
	}
}

// recordingBackend records whether its sweeper was stopped; it grants
// everything so it is usable as a stand-in.
type recordingBackend struct{ stopped atomic.Bool }

func (r *recordingBackend) Allow(string, int, time.Duration) bool { return true }
func (r *recordingBackend) Stop()                                 { r.stopped.Store(true) }
