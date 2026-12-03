// Package acceptance contains hermetic end-to-end acceptance tests for the
// replication-stall lifecycle and the dead-letter triage contracts. Every
// scenario is driven with local fakes only: an in-memory dead-letter store,
// scripted downstream sinks and an httptest server. No PostgreSQL, Redis or
// other external service is involved.
package acceptance
