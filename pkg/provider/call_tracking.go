package provider

import (
	"fmt"
	"sync"

	"github.com/zitadel/saml/pkg/provider/models"
)

// authRequestDeduplicator keeps the persisted pending login request for every
// (service provider, SAML request ID) pair. A service provider may deliver the
// same AuthnRequest more than once in a short time (retries, double submits),
// which must not create several pending login requests: every delivery has to
// point at the same persisted request.
//
// Entries are kept per key so that concurrent deliveries of different requests
// do not block each other while one of them talks to storage.
type authRequestDeduplicator struct {
	mu       sync.Mutex
	requests map[string]*authRequestEntry
}

type authRequestEntry struct {
	mu sync.Mutex
	// request is set once the pending request was persisted successfully.
	request models.AuthRequestInt
}

func newAuthRequestDeduplicator() *authRequestDeduplicator {
	return &authRequestDeduplicator{
		requests: make(map[string]*authRequestEntry),
	}
}

func authRequestDedupeKey(serviceProviderID, samlRequestID string) string {
	return serviceProviderID + "\x00" + samlRequestID
}

func (d *authRequestDeduplicator) entry(key string) *authRequestEntry {
	d.mu.Lock()
	defer d.mu.Unlock()

	entry, ok := d.requests[key]
	if !ok {
		entry = new(authRequestEntry)
		d.requests[key] = entry
	}
	return entry
}

// getOrCreate returns the already persisted request for key, if any. Otherwise
// it runs create while the entry is locked. Locking the lookup and the creation
// together means that even concurrent deliveries of the same request persist at
// most one pending auth request; the later deliveries observe the first one.
func (d *authRequestDeduplicator) getOrCreate(key string, create func() (models.AuthRequestInt, error)) (models.AuthRequestInt, error) {
	if create == nil {
		return nil, fmt.Errorf("no auth request creation function provided")
	}

	entry := d.entry(key)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	if entry.request != nil {
		return entry.request, nil
	}

	request, err := create()
	if err != nil {
		// Do not remember the failed attempt: a later delivery may retry and
		// recover once storage is available again.
		return nil, err
	}
	if request == nil {
		return nil, fmt.Errorf("storage returned no auth request")
	}

	entry.request = request
	return request, nil
}

// callbackCompletionGate serialises callbacks for a single request ID and
// remembers which requests already produced an assertion. It guarantees that
// concurrent callbacks for the same request yield exactly one success; every
// other callback is answered with a failure response.
type callbackCompletionGate struct {
	mu      sync.Mutex
	entries map[string]*callbackCompletionEntry
}

type callbackCompletionEntry struct {
	mu     sync.Mutex
	issued bool
}

func newCallbackCompletionGate() *callbackCompletionGate {
	return &callbackCompletionGate{
		entries: make(map[string]*callbackCompletionEntry),
	}
}

func (g *callbackCompletionGate) entry(requestID string) *callbackCompletionEntry {
	g.mu.Lock()
	defer g.mu.Unlock()

	entry, ok := g.entries[requestID]
	if !ok {
		entry = new(callbackCompletionEntry)
		g.entries[requestID] = entry
	}
	return entry
}

// acquire locks the entry for requestID. It returns ok == false when an
// assertion was already issued for that request; in that case the entry is not
// locked and the caller must answer with a failure response.
func (g *callbackCompletionGate) acquire(requestID string) (_ *callbackCompletionEntry, ok bool) {
	entry := g.entry(requestID)
	entry.mu.Lock()
	if entry.issued {
		entry.mu.Unlock()
		return nil, false
	}
	return entry, true
}

func (e *callbackCompletionEntry) markIssued() {
	e.issued = true
}

func (e *callbackCompletionEntry) release() {
	e.mu.Unlock()
}
