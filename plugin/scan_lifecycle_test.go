package plugin

import (
	"context"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
)

// These tests exercise the scan registry that backs cancellation on
// ClearConnectionCache. They use the clcInt prefix so their identifiers cannot
// collide with other test files in package plugin.

func clcIntWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// Registering a scan makes it visible; unregistering removes it and closes the
// handle's done channel.
func TestCLCIntScanRegistryRegisterUnregister(t *testing.T) {
	p := &Plugin{Name: "clc-int-registry"}

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	scan := p.registerActiveScan("conn-a", cancel)

	if got := p.activeScanCount("conn-a"); got != 1 {
		t.Fatalf("active scan count after register = %d, want 1", got)
	}
	if got := p.activeScanCount("other-conn"); got != 0 {
		t.Fatalf("active scan count for another connection = %d, want 0", got)
	}

	p.unregisterActiveScan("conn-a", scan)
	if got := p.activeScanCount("conn-a"); got != 0 {
		t.Fatalf("active scan count after unregister = %d, want 0", got)
	}
	clcIntWait(t, scan.done, "scan done channel to close after unregister")

	// Unregistering again must not panic (done is closed once).
	p.unregisterActiveScan("conn-a", scan)
}

// ClearConnectionCache cancels every active scan for the connection and waits
// for the scan's own cleanup to unregister it, mirroring the real
// executeForConnection defer chain.
func TestCLCIntClearConnectionCacheCancelsActiveScan(t *testing.T) {
	p := &Plugin{Name: "clc-int-clear"}
	p.initialise(hclog.NewNullLogger())

	scanCtx, scanCancel := context.WithCancel(context.Background())
	scan := p.registerActiveScan("conn-b", scanCancel)

	// Simulate the scan goroutine winding down when its context is cancelled:
	// executeForConnection's defer unregisters the scan, which closes done.
	go func() {
		<-scanCtx.Done()
		// give the cancel a moment to propagate, as in the real pipeline
		p.unregisterActiveScan("conn-b", scan)
	}()

	clearCtx, clearCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer clearCancel()

	start := time.Now()
	if err := p.ClearConnectionCache(clearCtx, "conn-b"); err != nil {
		t.Fatalf("ClearConnectionCache returned error: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("ClearConnectionCache took %s to converge the scan, want < 2s", d)
	}

	select {
	case <-scanCtx.Done():
	default:
		t.Fatal("the registered scan context was not cancelled by ClearConnectionCache")
	}
	if got := p.activeScanCount("conn-b"); got != 0 {
		t.Fatalf("active scan count after clear = %d, want 0", got)
	}
}

// Clearing a connection with no active scans and no cached entries is a no-op
// success and must not panic on a plugin that was never initialised.
func TestCLCIntClearConnectionCacheWithoutScans(t *testing.T) {
	p := &Plugin{Name: "clc-int-empty"}
	if err := p.ClearConnectionCache(context.Background(), "missing-conn"); err != nil {
		t.Fatalf("ClearConnectionCache on an empty plugin returned error: %v", err)
	}
}
