package models

import "context"

// CoreSystem defines an interface for components that need their own initialization and lifecycle.
type CoreSystem interface {
	// Name returns the identifier for this core system
	Name() string
	// Init performs the core system's initialization logic (e.g. starting background jobs)
	Init(ctx context.Context) error
	// Close performs cleanup for the core system
	Close() error
}

// SystemWithContext is an optional CoreSystem capability for shutdown paths
// that must bound how long they wait for background work. Implementations stop
// accepting new rounds immediately, cancel the context of a round still in
// flight, and wait for that round to finish. The returned error wraps
// context.DeadlineExceeded when the wait budget expires before the system
// drained. Close must remain safe to call more than once; the first call
// drives the shutdown and subsequent calls return the same result.
type SystemWithContext interface {
	CoreSystem
	CloseWithContext(ctx context.Context) error
}
