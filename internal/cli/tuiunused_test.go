package cli

import (
	"testing"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/vault"
)

// The TUI gets the last use and the unused notice from the same predicate as
// list (odd/tasks/stale-secrets.md).
func TestTUISecretCarriesLastUseAndUnusedNotice(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	old := vault.Entry{Name: "OLD", Record: vault.Record{ID: "r1", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}}
	recent := vault.Entry{Name: "NEW", Record: vault.Record{ID: "r2", CreatedAt: "2026-11-30T00:00:00Z", UpdatedAt: "2026-11-30T00:00:00Z"}}
	usage := map[string]vault.Usage{"r1": {LastUsedAt: "2026-08-12T10:00:00Z"}}

	s := tuiSecretAt(old, usage, now, 90)
	if s.LastUsedAt != "2026-08-12T10:00:00Z" || s.UnusedNote != "unused since 2026-08-12" {
		t.Fatalf("old = %+v", s)
	}
	if s := tuiSecretAt(recent, usage, now, 90); s.LastUsedAt != "" || s.UnusedNote != "" {
		t.Fatalf("recent, never used = %+v", s)
	}
	if s := tuiSecretAt(old, nil, now, 90); s.LastUsedAt != "" || s.UnusedNote != "never used here, saved 2026-01-01" {
		t.Fatalf("old, never used = %+v", s)
	}
	if s := tuiSecretAt(old, usage, now, 0); s.UnusedNote != "" {
		t.Fatalf("notice off = %+v", s)
	}
	// A last use with an offset and fractions is shown in UTC.
	off := map[string]vault.Usage{"r1": {LastUsedAt: "2026-08-12T07:00:00.5-03:00"}}
	if s := tuiSecretAt(old, off, now, 90); s.LastUsedAt != "2026-08-12T10:00:00Z" || s.UnusedNote != "unused since 2026-08-12" {
		t.Fatalf("offset entry = %+v", s)
	}
	// An entry the predicate cannot read is no use: no last-use line that
	// would contradict "never used here".
	bad := map[string]vault.Usage{"r1": {LastUsedAt: "not a time"}}
	if s := tuiSecretAt(old, bad, now, 90); s.LastUsedAt != "" || s.UnusedNote != "never used here, saved 2026-01-01" {
		t.Fatalf("unreadable entry = %+v", s)
	}
}
