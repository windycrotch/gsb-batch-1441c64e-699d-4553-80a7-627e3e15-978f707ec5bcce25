// Copyright 2026 Dunkel Cloud GmbH
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/DunkelCloud/ToolMesh/internal/backend"
	"github.com/DunkelCloud/ToolMesh/internal/dadl"
	"github.com/DunkelCloud/ToolMesh/internal/health"
)

// healthTargetReplacer is the part of the health monitor a reload uses.
type healthTargetReplacer interface {
	Replace(ctx context.Context, targets []health.Target)
}

// backendsReloader applies a changed backends.yaml to the running server.
//
// backends.yaml describes only part of the composite's children. The echo
// backend and the units are added once at startup and are not rebuilt by a
// reload, so the reloader puts them back into every new state. Units are
// kept, not loaded again: the watcher follows backends.yaml only, and a
// unit's sub-backend sessions should not restart because an unrelated entry
// changed. Changes to the units themselves take a restart.
//
// A reload is an atomic switch with an all-or-nothing build. Everything the
// new configuration needs — MCP sessions, REST and SSH adapters, the
// credential-name division and the health targets — is built and checked
// first, while the running backends keep serving the old configuration.
// Only when the whole build succeeded does one critical section publish it:
// the composite swaps its children, the credential owners swap their table
// and the health monitor swaps its target set, one after another, with no
// build or publish of another reload in between. A build that fails to
// parse, loads a refused backend or cannot connect an MCP backend is
// discarded entirely: its sessions are closed and the old configuration
// stays in force on every surface.
//
// Every successful rebuild opens new sessions to all MCP backends, in an
// MCPAdapter of its own. The reloader closes the adapter a reload replaces,
// once the calls already running on it have returned (see retireLocked),
// and close ends the adapter in use at shutdown.
type backendsReloader struct {
	// build rebuilds the backends from backends.yaml (buildBackends).
	build     func(ctx context.Context) (*backendsResult, error)
	composite *backend.CompositeBackend
	echo      backend.ToolBackend
	// units are the units loaded at startup, by name.
	units        map[string]backend.ToolBackend
	userBackends *userBackendRegistry
	health       healthTargetReplacer
	// owners is the credential-name division every backend in force is
	// bound to. A reload swaps its table in the same critical section as
	// the composite, so the ownership a call decides with always matches
	// the adapters that serve it.
	owners *dadl.CredentialOwners
	// logger records the outcome of every reload; nil keeps a reload quiet.
	logger *slog.Logger
	// applied, when set, runs after a new state has been published.
	applied func(ctx context.Context, res *backendsResult)

	// buildMu serializes rebuilds: a backends.yaml saved again while a
	// rebuild (its MCP connects can take seconds) is in flight is built by
	// the reload that starts afterwards, and only a successful rebuild
	// publishes. The watcher is single-goroutine; tests reload in parallel.
	buildMu sync.Mutex

	// mu guards the fields below.
	mu sync.Mutex
	// adapter is the MCPAdapter of the backends the composite routes to
	// now: set at startup, replaced by every successful reload.
	adapter *backend.MCPAdapter
	// retiring holds the adapters of replaced backends that still run calls.
	retiring map[*backend.MCPAdapter]struct{}
	// stop is closed by close, which ends the waits for retiring adapters.
	stop chan struct{}
	// closed is set by close; a reload after it publishes nothing.
	closed bool
	// closing counts the waits for retiring adapters, for the tests.
	closing sync.WaitGroup
}

// reload rebuilds the backends from backends.yaml and switches them in,
// together with the echo backend, the units, the credential-name division
// and the health targets, as one atomic change. Until the switch completes,
// every tool call, tools/list and health check runs against the old
// configuration; afterwards everything runs against the new one — no state
// is ever half old and half new.
//
// The rebuild is all-or-nothing. A backends.yaml that does not parse, a
// REST or SSH backend that is refused, or an MCP backend that does not
// connect makes build fail: the sessions the build opened are closed
// (discard), the failure is logged with its reason, and the composite, the
// credential owners, the user backend registry and the health monitor keep
// exactly what they had. Several rapid edits therefore leave the last
// successful rebuild in force; the failed ones overwrite nothing.
//
// A configuration that loads a backend under the name of a running unit is
// refused as a whole, and the MCP sessions it opened are closed (see
// discard). Applying it would either take the name away from the unit or
// leave the backend shadowed by it. On a restart the backend wins and the
// unit is skipped, as loadUnits does at startup.
//
// After a successful reload the MCPAdapter of the previous backends is
// closed once the calls running on it have returned; a failed reload leaves
// it running.
func (r *backendsReloader) reload(ctx context.Context) error {
	// Serialize rebuilds so two file changes detected close together build
	// and publish in the order the files were saved, and a slow build can
	// never publish after a newer one. The old configuration serves while
	// the build runs.
	r.buildMu.Lock()
	defer r.buildMu.Unlock()

	res, err := r.build(ctx)
	if err != nil {
		r.logReloadFailure("backends.yaml rebuild failed; the previous configuration stays in force", err)
		return err
	}
	// Defense in depth: buildBackends refuses a unit-name clash before it
	// connects anything. A reloader with a custom build (the tests) reaches
	// this check instead, and the handling is identical.
	if clashes := unitNameClashes(res, r.units); len(clashes) > 0 {
		err := fmt.Errorf("backends.yaml loads a backend under the name of a running unit (%s): rename the entry, or restart ToolMesh to let the entry replace the unit", strings.Join(clashes, ", "))
		r.discard(res)
		r.logReloadFailure("backends.yaml rebuild refused; the previous configuration stays in force", err)
		return err
	}
	// Every configured MCP backend must have a session: a configuration
	// with an unreachable MCP backend is not published at all, so a call
	// can never meet a backend the new file promised. This runs after the
	// clash check so a file that has both problems reports the clash an
	// operator can fix by renaming the entry.
	if len(res.disconnected) > 0 {
		err := fmt.Errorf("MCP backends did not connect: %s", strings.Join(res.disconnected, ", "))
		r.discard(res)
		r.logReloadFailure("backends.yaml rebuild failed; the previous configuration stays in force", err)
		return err
	}

	// The echo backend replaces an entry of the same name, as at startup.
	res.named["echo"] = r.echo
	for name, u := range r.units {
		res.named[name] = u
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		r.discard(res)
		return errors.New("ToolMesh is shutting down")
	}
	// The observable atomic switch. Every reader of the composite takes its
	// state with one atomic load, so it sees either the whole old child set
	// or the whole new one; the credential table and the health targets are
	// replaced in the same critical section, before the lock is released.
	drained := r.composite.Swap(res.named, res.passthroughs)
	if r.owners != nil && res.owners != nil {
		r.owners.Replace(res.owners)
	}
	previous := r.adapter
	r.adapter = res.mcpAdapter
	r.userBackends.set(res.named)
	r.health.Replace(ctx, res.healthTargets)
	r.retireLocked(previous, drained)
	r.mu.Unlock()

	if r.applied != nil {
		r.applied(ctx, res)
	}
	if r.logger != nil {
		r.logger.Info("backends.yaml rebuilt and switched atomically",
			"backends", len(res.named), "health_targets", len(res.healthTargets))
	}
	return nil
}

// logReloadFailure writes one diagnostic line for a rebuild that was
// abandoned, with the reason operators can act on.
func (r *backendsReloader) logReloadFailure(msg string, err error) {
	if r.logger != nil {
		r.logger.Error(msg, "error", err)
	}
}

// retireLocked closes a, the MCPAdapter of backends a reload has replaced,
// once drained is closed: when every call the composite routed to a before
// the swap has returned. Calls that start after the swap reach the new
// adapter, a script in execute_code included, so the wait ends with the
// slowest call that was running, at the latest after the call timeout
// (TOOLMESH_EXEC_TIMEOUT) the executor sets for each backend call. Closing
// earlier, after a fixed grace period, would cut off a longer call, and the
// adapter's reconnect on a closed session would open a new one that nobody
// closes. Once a is closed, the adapter in use asks its sessions whether they
// still answer (MCPAdapter.CheckSessions). The caller holds r.mu.
func (r *backendsReloader) retireLocked(a *backend.MCPAdapter, drained <-chan struct{}) {
	if a == nil {
		return
	}
	if r.retiring == nil {
		r.retiring = make(map[*backend.MCPAdapter]struct{})
	}
	r.retiring[a] = struct{}{}
	stop := r.stopLocked()
	r.closing.Add(1)
	go func() {
		defer r.closing.Done()
		select {
		case <-drained:
		case <-stop:
			return // close has taken the adapter over
		}
		r.mu.Lock()
		_, ok := r.retiring[a]
		delete(r.retiring, a)
		r.mu.Unlock()
		if ok {
			a.Close()
			// A server that serves all of its sessions over one connection
			// lets go of it when the replaced session ends, and then
			// answers the session in use no more: the adapter in use asks
			// its sessions now instead of at its next periodic reading.
			if current := r.currentAdapter(); current != nil {
				current.CheckSessions()
			}
		}
	}()
}

// stopLocked returns r.stop, made on first use. The caller holds r.mu.
func (r *backendsReloader) stopLocked() chan struct{} {
	if r.stop == nil {
		r.stop = make(chan struct{})
	}
	return r.stop
}

// close closes the MCPAdapter of the current backends and those of replaced
// backends whose calls have not all returned yet. A reload that finishes
// afterwards closes the adapter it built and publishes nothing. main runs
// close at shutdown.
func (r *backendsReloader) close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	adapters := make([]*backend.MCPAdapter, 0, len(r.retiring)+1)
	if r.adapter != nil {
		adapters = append(adapters, r.adapter)
	}
	for a := range r.retiring {
		adapters = append(adapters, a)
	}
	r.adapter, r.retiring = nil, nil
	close(r.stopLocked())
	r.mu.Unlock()
	for _, a := range adapters {
		a.Close()
	}
}

// currentAdapter returns the MCPAdapter of the backends the composite
// routes to now.
func (r *backendsReloader) currentAdapter() *backend.MCPAdapter {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.adapter
}

// discard closes the MCPAdapter of a rebuild that is not put in place, with
// the sessions it opened to the MCP backends. A server that serves all of
// its sessions over one connection lets go of it when one of them is
// closed, and then answers the session in use no more: the adapter in use
// asks its sessions whether they still answer, instead of at its next
// periodic reading.
func (r *backendsReloader) discard(res *backendsResult) {
	if res.mcpAdapter == nil {
		return
	}
	res.mcpAdapter.Close()
	if current := r.currentAdapter(); current != nil {
		current.CheckSessions()
	}
}

// unitNameClashes returns, sorted, the names of units that a rebuilt
// configuration also routes: a named REST or SSH backend, or an MCP backend
// of a passthrough. These are the names loadUnits refuses at startup.
func unitNameClashes(res *backendsResult, units map[string]backend.ToolBackend) []string {
	if len(units) == 0 {
		return nil
	}
	taken := make(map[string]struct{}, len(res.named))
	for name := range res.named {
		taken[name] = struct{}{}
	}
	for _, p := range res.passthroughs {
		sum, ok := p.(backend.BackendSummarizer)
		if !ok {
			continue
		}
		for _, info := range sum.BackendSummaries() {
			taken[info.Name] = struct{}{}
		}
	}
	var clashes []string
	for name := range units {
		if _, ok := taken[name]; ok {
			clashes = append(clashes, name)
		}
	}
	sort.Strings(clashes)
	return clashes
}

// configuredUnitClashes is the same refusal before the build connects
// anything: it works from the parsed entries instead of the built
// adapters, so a clash is reported even when an entry's MCP server cannot be
// reached. It covers every transport, including the MCP entries whose
// backend names are only known after a connect.
func configuredUnitClashes(cfg *backend.BackendConfig, units map[string]backend.ToolBackend) []string {
	if len(units) == 0 {
		return nil
	}
	taken := make(map[string]struct{}, len(cfg.Backends))
	for _, e := range cfg.Backends {
		if name := strings.TrimSpace(e.Name); name != "" {
			taken[name] = struct{}{}
		}
	}
	var clashes []string
	for name := range units {
		if _, ok := taken[name]; ok {
			clashes = append(clashes, name)
		}
	}
	sort.Strings(clashes)
	return clashes
}
