package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bluvenr/hookrun/internal/logger"
)

// ErrRegistryFull is returned when the registry has reached its capacity.
var ErrRegistryFull = errors.New("relay registry is full")

// RegistryEntry represents a single registered relay target.
//
// TTL is the effective lease length in seconds (already capped by maxTTL).
// LastSeen is the time of the most recent registration/heartbeat and is the
// anchor for the lease: an entry is expired once now-LastSeen >= TTL. A TTL
// of 0 means the entry has no lease and never expires (legacy behavior).
type RegistryEntry struct {
	URL      string
	Token    string
	Tags     []string
	TTL      int // negotiated TTL in seconds
	LastSeen time.Time
}

// clone returns a deep copy so callers cannot mutate registry state (and the
// Tags backing array is never shared across the lock boundary).
func (e RegistryEntry) clone() RegistryEntry {
	out := e
	out.Tags = cloneTags(e.Tags)
	return out
}

// expired reports whether the entry's lease has run out at the given instant.
func (e *RegistryEntry) expired(now time.Time) bool {
	if e.TTL <= 0 {
		return false
	}
	return now.Sub(e.LastSeen) >= time.Duration(e.TTL)*time.Second
}

// TargetRegistry is an in-memory pool of dynamically registered relay targets.
//
// Lease semantics: TTL>0 entries stop participating in tag matching and
// disappear from List/Count once their lease expires, even before the periodic
// cleanup loop runs. Expired entries are purged lazily on every operation
// under a single lock together with capacity checks, so concurrent
// register/query/cleanup can never observe a half-updated entry.
//
// When a state file is configured, every mutation is persisted (atomically)
// so a process restart preserves both the registered targets and the lease
// timing (LastSeen) instead of starting empty. Hot reload updates limits via
// SetLimits without touching entries or their leases.
type TargetRegistry struct {
	mu         sync.Mutex
	entries    map[string]*RegistryEntry // key = URL
	maxEntries int
	maxTTL     int // max TTL cap in seconds, 0 = unlimited

	statePath string           // optional persistence file ("" = in-memory only)
	log       logger.LogWriter // optional diagnostics for persistence errors
	now       func() time.Time // injectable clock for tests
}

// registryState is the on-disk JSON representation of the registry.
type registryState struct {
	Version int                  `json:"version"`
	SavedAt time.Time            `json:"saved_at"`
	Entries []registryStateEntry `json:"entries"`
}

type registryStateEntry struct {
	URL      string    `json:"url"`
	Token    string    `json:"token,omitempty"`
	Tags     []string  `json:"tags"`
	TTL      int       `json:"ttl"`
	LastSeen time.Time `json:"last_seen"`
}

// NewTargetRegistry creates a new registry with the given capacity and TTL limits.
func NewTargetRegistry(maxEntries, maxTTL int) *TargetRegistry {
	return &TargetRegistry{
		entries:    make(map[string]*RegistryEntry),
		maxEntries: maxEntries,
		maxTTL:     maxTTL,
		now:        time.Now,
	}
}

// SetPersistence configures the optional state file and loads any previously
// persisted entries. Loading is non-destructive on parse failure: a corrupt or
// unreadable state file is logged and the registry starts empty. Expired
// entries are dropped on load; live entries keep their original LastSeen so
// the lease countdown is not reset by a restart.
func (r *TargetRegistry) SetPersistence(path string, log logger.LogWriter) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.statePath = path
	r.log = log
	return r.loadLocked()
}

// SetLimits updates capacity and TTL caps live (e.g. on hot reload) without
// clearing entries or resetting any lease anchors. Existing entries keep their
// negotiated TTL; new registrations use the new limits.
func (r *TargetRegistry) SetLimits(maxEntries, maxTTL int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.maxEntries = maxEntries
	r.maxTTL = maxTTL
}

// Limits returns the configured capacity and TTL cap.
func (r *TargetRegistry) Limits() (maxEntries, maxTTL int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxEntries, r.maxTTL
}

// Register adds or refreshes a target in the registry.
//
// An existing URL (live or expired-but-not-yet-purged) is refreshed in place:
// tags/token/TTL are replaced and LastSeen moves to now, so only one entry per
// address can ever exist. Expired entries are purged before the capacity check,
// so a pool full of dead targets still accepts new live ones. A genuinely full
// pool rejects new URLs with ErrRegistryFull instead of overwriting anything.
func (r *TargetRegistry) Register(entry RegistryEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	tags := normalizeTags(entry.Tags)
	entry.URL = strings.TrimSpace(entry.URL)

	// Refresh case: the URL is already present, even if its lease expired but
	// it has not been purged yet. Always allowed, even when full.
	if existing, ok := r.entries[entry.URL]; ok {
		existing.Token = entry.Token
		existing.Tags = tags
		existing.TTL = r.negotiateTTL(entry.TTL)
		existing.LastSeen = now
		r.persistLocked()
		return nil
	}

	// Purge other expired entries first so capacity reflects live entries only.
	purged := r.purgeLocked(now)

	// New entry — check capacity.
	if r.maxEntries > 0 && len(r.entries) >= r.maxEntries {
		if purged > 0 {
			r.persistLocked()
		}
		return ErrRegistryFull
	}

	entry.Tags = tags
	entry.TTL = r.negotiateTTL(entry.TTL)
	entry.LastSeen = now
	r.entries[entry.URL] = &entry
	r.persistLocked()
	return nil
}

// negotiateTTL applies the maxTTL cap. Returns the effective TTL.
func (r *TargetRegistry) negotiateTTL(ttl int) int {
	if r.maxTTL > 0 && (ttl == 0 || ttl > r.maxTTL) {
		return r.maxTTL
	}
	return ttl
}

// Unregister removes a target from the registry by URL. After this returns the
// target can no longer be matched by tag or listed.
func (r *TargetRegistry) Unregister(url string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := strings.TrimSpace(url)
	if _, ok := r.entries[key]; !ok {
		return
	}
	delete(r.entries, key)
	r.persistLocked()
}

// Get returns a copy of the live entry for the given URL (expired entries
// report false). Used by the API to echo the stored (capped) lease.
func (r *TargetRegistry) Get(url string) (RegistryEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if r.purgeLocked(now) > 0 {
		r.persistLocked()
	}
	key := strings.TrimSpace(url)
	entry, ok := r.entries[key]
	if !ok || entry.expired(now) {
		return RegistryEntry{}, false
	}
	return entry.clone(), true
}

// FindByTag returns copies of all live entries whose tags contain the given tag.
// Expired entries are purged atomically with the snapshot so a caller never
// sees a target whose lease already ran out.
func (r *TargetRegistry) FindByTag(tag string) []RegistryEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if r.purgeLocked(now) > 0 {
		r.persistLocked()
	}

	var result []RegistryEntry
	for _, entry := range r.entries {
		for _, t := range entry.Tags {
			if t == tag {
				result = append(result, entry.clone())
				break
			}
		}
	}
	sortRegistryEntries(result)
	return result
}

// List returns a snapshot of all live registered entries.
func (r *TargetRegistry) List() []RegistryEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if r.purgeLocked(now) > 0 {
		r.persistLocked()
	}

	result := make([]RegistryEntry, 0, len(r.entries))
	for _, entry := range r.entries {
		result = append(result, entry.clone())
	}
	sortRegistryEntries(result)
	return result
}

// Count returns the number of live (non-expired) registered entries.
func (r *TargetRegistry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if r.purgeLocked(now) > 0 {
		r.persistLocked()
	}
	return len(r.entries)
}

// Cleanup removes expired entries and returns how many were removed.
func (r *TargetRegistry) Cleanup() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	removed := r.purgeLocked(r.now())
	if removed > 0 {
		r.persistLocked()
	}
	return removed
}

// StartCleanupLoop runs a background goroutine that periodically cleans up expired entries.
func (r *TargetRegistry) StartCleanupLoop(interval time.Duration, stop <-chan struct{}) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				r.Cleanup()
			case <-stop:
				return
			}
		}
	}()
}

// --- internal helpers (callers must hold r.mu) ---

// purgeLocked deletes every expired entry and returns the number removed.
func (r *TargetRegistry) purgeLocked(now time.Time) int {
	removed := 0
	for url, entry := range r.entries {
		if entry.expired(now) {
			delete(r.entries, url)
			removed++
		}
	}
	return removed
}

// persistLocked atomically writes the current entries to the state file.
// Failures are logged but never propagated: the in-memory registry stays the
// source of truth and a subsequent successful write repairs the file.
func (r *TargetRegistry) persistLocked() {
	if r.statePath == "" {
		return
	}

	st := registryState{
		Version: 1,
		SavedAt: r.now().UTC(),
		Entries: make([]registryStateEntry, 0, len(r.entries)),
	}
	for _, e := range r.entries {
		st.Entries = append(st.Entries, registryStateEntry{
			URL:      e.URL,
			Token:    e.Token,
			Tags:     cloneTags(e.Tags),
			TTL:      e.TTL,
			LastSeen: e.LastSeen.UTC(),
		})
	}

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		r.logPersistError(fmt.Errorf("marshal registry state: %w", err))
		return
	}

	if err := os.MkdirAll(filepath.Dir(r.statePath), 0o700); err != nil {
		r.logPersistError(fmt.Errorf("create registry state dir: %w", err))
		return
	}

	tmp, err := os.CreateTemp(filepath.Dir(r.statePath), filepath.Base(r.statePath)+".tmp-*")
	if err != nil {
		r.logPersistError(fmt.Errorf("create temp state file: %w", err))
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		r.logPersistError(fmt.Errorf("write registry state: %w", err))
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		r.logPersistError(fmt.Errorf("close registry state: %w", err))
		return
	}
	// Best-effort hardening; a no-op on platforms without POSIX permissions.
	_ = os.Chmod(tmpName, 0o600)
	if err := os.Rename(tmpName, r.statePath); err != nil {
		os.Remove(tmpName)
		r.logPersistError(fmt.Errorf("replace registry state: %w", err))
	}
}

// loadLocked rebuilds the entries map from the state file.
func (r *TargetRegistry) loadLocked() error {
	if r.statePath == "" {
		return nil
	}

	data, err := os.ReadFile(r.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read registry state %q: %w", r.statePath, err)
	}

	var st registryState
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("parse registry state %q: %w", r.statePath, err)
	}

	now := r.now()
	entries := make(map[string]*RegistryEntry, len(st.Entries))
	for _, se := range st.Entries {
		url := strings.TrimSpace(se.URL)
		tags := normalizeTags(se.Tags)
		if url == "" || len(tags) == 0 || se.LastSeen.IsZero() {
			continue // malformed record
		}
		entry := &RegistryEntry{
			URL:      url,
			Token:    se.Token,
			Tags:     tags,
			TTL:      r.negotiateTTL(se.TTL),
			LastSeen: se.LastSeen,
		}
		if entry.expired(now) {
			continue // lease ran out while the process was down
		}
		entries[url] = entry // duplicate URLs collapse to the last record
	}

	// If the pool shrank below the persisted set (config change), keep the most
	// recently seen entries up to the new capacity.
	if r.maxEntries > 0 && len(entries) > r.maxEntries {
		kept := make([]*RegistryEntry, 0, len(entries))
		for _, e := range entries {
			kept = append(kept, e)
		}
		sort.Slice(kept, func(i, j int) bool {
			return kept[i].LastSeen.After(kept[j].LastSeen)
		})
		entries = make(map[string]*RegistryEntry, r.maxEntries)
		for _, e := range kept[:r.maxEntries] {
			entries[e.URL] = e
		}
	}

	r.entries = entries
	return nil
}

func (r *TargetRegistry) logPersistError(err error) {
	if r.log != nil {
		r.log.Warn("Relay registry: persistence failed: %v", err)
	}
}

// normalizeTags trims whitespace, drops empty tags and de-duplicates while
// preserving input order. The returned slice is never shared with callers.
func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, len(tags))
	copy(out, tags)
	return out
}

func sortRegistryEntries(entries []RegistryEntry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].URL < entries[j].URL })
}
