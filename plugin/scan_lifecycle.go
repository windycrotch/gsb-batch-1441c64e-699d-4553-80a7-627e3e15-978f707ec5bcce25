package plugin

import (
	"context"
	"log"
	"sync"
)

// activeScan tracks one in-progress connection scan: a single
// executeForConnection invocation together with the cancel function that stops
// its working context. It lets lifecycle events that are not tied to the gRPC
// stream — notably ClearConnectionCache — cancel scans on a connection and
// wait for them to converge before the cache clear is reported complete.
type activeScan struct {
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

func newActiveScan(cancel context.CancelFunc) *activeScan {
	return &activeScan{cancel: cancel, done: make(chan struct{})}
}

// finish signals that the scan has fully returned. It is safe to call once.
func (s *activeScan) finish() {
	s.once.Do(func() { close(s.done) })
}

// registerActiveScan records a running scan for connectionName and returns its
// handle. The caller must call unregisterActiveScan when the scan returns.
func (p *Plugin) registerActiveScan(connectionName string, cancel context.CancelFunc) *activeScan {
	scan := newActiveScan(cancel)

	p.activeScansLock.Lock()
	if p.activeScans == nil {
		p.activeScans = make(map[string]map[*activeScan]struct{})
	}
	scans := p.activeScans[connectionName]
	if scans == nil {
		scans = make(map[*activeScan]struct{})
		p.activeScans[connectionName] = scans
	}
	scans[scan] = struct{}{}
	p.activeScansLock.Unlock()

	return scan
}

// unregisterActiveScan removes the scan from the registry and signals its done
// channel, unblocking any lifecycle operation waiting on the scan.
func (p *Plugin) unregisterActiveScan(connectionName string, scan *activeScan) {
	p.activeScansLock.Lock()
	if scans := p.activeScans[connectionName]; scans != nil {
		delete(scans, scan)
		if len(scans) == 0 {
			delete(p.activeScans, connectionName)
		}
	}
	p.activeScansLock.Unlock()
	scan.finish()
}

// cancelConnectionScans cancels every active scan for connectionName and waits
// for each one to finish. ClearConnectionCache uses this so that when the clear
// returns no scan for the connection is still fetching, building rows or
// writing results: a scan cannot write pre-clear entries back into the cache
// (or stream stale rows) after the clear, and the next scan starts from a
// clean lifecycle.
//
// The wait is bounded by ctx; plugin list/get and hydrate calls are expected
// to honour the cancelled context and converge promptly.
func (p *Plugin) cancelConnectionScans(ctx context.Context, connectionName string) {
	p.activeScansLock.Lock()
	scans := make([]*activeScan, 0, len(p.activeScans[connectionName]))
	for scan := range p.activeScans[connectionName] {
		scans = append(scans, scan)
	}
	p.activeScansLock.Unlock()

	for _, scan := range scans {
		if scan.cancel != nil {
			scan.cancel()
		}
	}

	for _, scan := range scans {
		select {
		case <-scan.done:
		case <-ctx.Done():
			log.Printf("[WARN] cancelConnectionScans: timed out waiting for a scan on connection '%s' to finish: %v", connectionName, ctx.Err())
		}
	}
}

// activeScanCount returns the number of scans currently registered for a
// connection. It is used by tests and diagnostics.
func (p *Plugin) activeScanCount(connectionName string) int {
	p.activeScansLock.Lock()
	defer p.activeScansLock.Unlock()
	return len(p.activeScans[connectionName])
}
