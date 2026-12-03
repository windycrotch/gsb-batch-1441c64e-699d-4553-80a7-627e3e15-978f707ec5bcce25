/*
 * VC5 load balancer. Copyright (C) 2021-present David Coles
 *
 * This program is free software; you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation; either version 2 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License along
 * with this program; if not, write to the Free Software Foundation, Inc.,
 * 51 Franklin Street, Fifth Floor, Boston, MA 02110-1301 USA.
 */

package vc5

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"
)

// Errors returned by the reload machinery.
var (
	ErrShuttingDown = errors.New("shutting down: reload requests are no longer accepted")
	ErrNoConfigPath = errors.New("no configuration file path configured")
)

// ReloadInfo describes the state of the atomic reload coordinator. The
// numeric Version is the configuration generation currently published to
// the data plane, BGP and status interfaces; it is bumped exactly once per
// successful switch.
type ReloadInfo struct {
	Version    uint64    `json:"version"`
	Reloads    uint64    `json:"reloads"`
	Failed     uint64    `json:"reloads_failed"`
	RolledBack uint64    `json:"reloads_rolled_back"`
	Coalesced  uint64    `json:"reloads_coalesced"`
	InFlight   bool      `json:"reload_in_flight"`
	LastError  string    `json:"last_error,omitempty"`
	LastChange time.Time `json:"last_change"`
}

// snapshot is a point-in-time copy of everything a switch may mutate, so
// that a failed apply can be restored byte-for-byte.
type snapshot struct {
	config   *Config
	version  uint64
	vip      map[netip.Addr]state
	rib      []netip.Addr
	services servicemap
	summary  Summary
	stats    map[Instance]Stats
	manifest []Manifest
}

// reloadCoordinator serialises configuration switches.
//
// A single worker goroutine performs switches: at most one switch is ever
// in flight. Reload signals arriving while a switch is running do not
// interrupt it; they are coalesced into exactly one follow-up switch once
// the current one finishes. A failed switch rolls back to the snapshot
// taken immediately before it.
type reloadCoordinator struct {
	m *Manager

	wake   chan struct{}
	stop   chan struct{}
	exited chan struct{}

	mu      sync.Mutex
	cond    *sync.Cond
	pending bool
	running bool
	closed  bool

	// finishedSeq is bumped every time a switch attempt completes
	// (success or failure); synchronous callers wait on it.
	finishedSeq uint64

	// results records the outcome of the most recent attempts, keyed by
	// the finishedSeq value assigned when the attempt completed.
	results []attemptResult

	info ReloadInfo
}

type attemptResult struct {
	seq uint64
	err error
}

func newReloadCoordinator(m *Manager) *reloadCoordinator {
	c := &reloadCoordinator{
		m:      m,
		wake:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		exited: make(chan struct{}),
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *reloadCoordinator) start() { go c.run() }

// TriggerReload requests a reload without waiting for it to complete. It is
// safe to call from a signal handler. Signals received while a switch is in
// flight are merged into a single follow-up switch.
func (c *reloadCoordinator) TriggerReload() bool {
	c.mu.Lock()

	if c.closed {
		c.mu.Unlock()
		return false
	}

	if c.pending || c.running {
		// A request is already queued or in flight; merge this signal.
		c.info.Coalesced++
		c.mu.Unlock()
		return true
	}

	c.pending = true
	c.mu.Unlock()

	select {
	case c.wake <- struct{}{}:
	default:
	}

	return true
}

// Reload requests a switch and blocks until an attempt completes after the
// call, the context is cancelled or the manager is shutting down.
func (c *reloadCoordinator) Reload(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrShuttingDown
	}
	seq := c.finishedSeq
	c.mu.Unlock()

	if !c.TriggerReload() {
		return ErrShuttingDown
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// A single watcher wakes the condition variable if the caller's
	// context ends while we are parked in cond.Wait.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			c.cond.Broadcast()
		case <-stop:
		}
	}()

	for c.finishedSeq == seq && !c.closed {
		c.cond.Wait()

		if ctx.Err() != nil {
			return ctx.Err()
		}
	}

	if c.closed {
		return ErrShuttingDown
	}

	// Report the outcome of the first attempt that completed after this
	// caller's request.
	for _, r := range c.results {
		if r.seq > seq {
			return r.err
		}
	}

	return nil
}

// beginShutdown stops the worker accepting further reloads. Pending,
// unstarted requests are discarded; a switch already in flight runs to
// completion (including rollback) before the worker exits.
func (c *reloadCoordinator) beginShutdown() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.pending = false
	c.mu.Unlock()

	close(c.stop)
	c.cond.Broadcast()
}

func (c *reloadCoordinator) waitExited(ctx context.Context) error {
	select {
	case <-c.exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *reloadCoordinator) run() {
	defer close(c.exited)

	for {
		select {
		case <-c.stop:
			return
		case <-c.wake:
		}

		for {
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return
			}
			c.pending = false
			c.running = true
			c.mu.Unlock()

			err := c.switchConfig()

			c.mu.Lock()
			c.finishedSeq++
			c.results = append(c.results, attemptResult{seq: c.finishedSeq, err: err})
			// Only retain the last few outcomes.
			if len(c.results) > 16 {
				c.results = c.results[len(c.results)-16:]
			}
			c.running = false
			c.cond.Broadcast()
			again := c.pending && !c.closed
			c.mu.Unlock()

			if !again {
				break
			}
		}
	}
}

// infoSnapshot returns a copy of the reload statistics.
func (c *reloadCoordinator) infoSnapshot() ReloadInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := c.info
	i.InFlight = c.running || c.pending
	return i
}

// validate performs parse-stage validation which does not require touching
// any live state. Mirrors the checks performed by cue.Director.Configure.
func validate(cfg *Config) error {
	for s := range cfg.Services {
		if s.Port == 0 {
			return fmt.Errorf("service %s: service port cannot be 0", s)
		}
		if s.Protocol != TCP && s.Protocol != UDP {
			return fmt.Errorf("service %s: only TCP and UDP protocols supported", s)
		}
		for d := range cfg.Services[s].Destinations {
			if d.Port == 0 {
				return fmt.Errorf("service %s: destination %s port cannot be 0", s, d)
			}
		}
	}
	return nil
}

// switchConfig performs one atomic configuration switch. It is only ever
// invoked by the coordinator's single worker goroutine, hence no two
// switches can interleave.
func (c *reloadCoordinator) switchConfig() (retErr error) {
	m := c.m
	F := "reload"

	// ---- Phase 1: read and parse the new configuration -----------------
	// Nothing in the running system is touched until this succeeds, so a
	// parse failure leaves the old configuration completely intact.
	path := m.ConfigPath
	if path == "" {
		return c.fail(ErrNoConfigPath, false)
	}

	newcfg, err := Load(path)
	if err != nil {
		text := "couldn't load configuration file " + path + ": " + err.Error()
		m.Logs.Alert(ALERT, F, "config", KV{"file.path": path, "error.message": err.Error()}, text)
		return c.fail(err, false)
	}

	if err := validate(newcfg); err != nil {
		m.Logs.Alert(ALERT, F, "config", KV{"file.path": path, "error.message": err.Error()}, err.Error())
		return c.fail(err, false)
	}

	// ---- Phase 2: apply the new configuration, rolling back within the
	// same critical section on failure so no observer can ever see a
	// half-switched generation -------------------------------------------
	newVersion, applyErr, rbErr := m.attemptConfig(newcfg)
	if applyErr != nil {
		text := "applying configuration failed: " + applyErr.Error()
		m.Logs.Alert(ERR, F, "apply", KV{"error.message": applyErr.Error()}, text)

		if rbErr != nil {
			m.Logs.Alert(CRIT, F, "rollback", KV{"error.message": rbErr.Error()},
				"ROLLBACK FAILED: "+rbErr.Error())
		}
		return c.fail(fmt.Errorf("%w (rolled back: %v)", applyErr, rbErr), rbErr == nil)
	}

	// ---- Success --------------------------------------------------------
	c.mu.Lock()
	c.info.Reloads++
	c.info.LastChange = time.Now()
	c.info.LastError = ""
	c.mu.Unlock()

	m.Logs.Alert(NOTICE, F, "applied", KV{"config.version": newVersion},
		fmt.Sprintf("Configuration version %d applied", newVersion))

	return nil
}

// fail records a failed attempt. rolledBack indicates a successful rollback
// following an apply-stage failure.
func (c *reloadCoordinator) fail(err error, rolledBack bool) error {
	c.mu.Lock()
	c.info.Failed++
	if rolledBack {
		c.info.RolledBack++
	}
	c.info.LastError = err.Error()
	c.info.LastChange = time.Now()
	c.mu.Unlock()
	return err
}

// snapshotLocked takes a deep copy of the restorable manager state. The
// caller must hold m.mutex.
func (m *Manager) snapshotLocked() snapshot {
	s := snapshot{
		config:   m.config,
		version:  m.configVersion,
		summary:  m.summary,
		services: m.services,
		vip:      map[netip.Addr]state{},
		rib:      append([]netip.Addr(nil), m.rib...),
		stats:    map[Instance]Stats{},
	}
	for k, v := range m.vip {
		s.vip[k] = v
	}
	// servicemap values are slices of serv structs; copy the slice so a
	// later recompute cannot mutate the snapshot.
	s.services = make(servicemap, len(m.services))
	for k, v := range m.services {
		s.services[k] = append([]serv(nil), v...)
	}
	if m.oldStats != nil {
		for k, v := range m.oldStats {
			s.stats[k] = v
		}
	}
	s.manifest = m.currentManifestsLocked()
	return s
}

// attemptConfig applies a new generation and, on failure, restores the
// previous one before returning. Apply and rollback run under a single
// manager mutex acquisition so /config.json, /status.json and /metrics can
// never observe a partially switched generation. On success the new
// generation number is returned (and already published under the lock).
// The first error is the apply failure (nil on success); the second is any
// rollback failure.
func (m *Manager) attemptConfig(cfg *Config) (uint64, error, error) {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	old := m.snapshotLocked()

	if err := m.applyConfigLocked(cfg); err != nil {
		rbErr := m.applySnapshotLocked(old.config, old)
		return old.version, err, rbErr
	}

	// Bump the generation as the final step of the critical section, so a
	// reader always sees a version consistent with the published state.
	m.configVersion++
	return m.configVersion, nil, nil
}

// applyConfigLocked drives a new configuration through every affected
// subsystem. The caller must hold m.mutex. It wires the health-check
// director, data-plane balancer, VLAN prefixes, BGP peer set, logging and
// the derived VIP/RIB/status state; on failure the caller restores the
// previous snapshot.
func (m *Manager) applyConfigLocked(cfg *Config) error {
	// 1. Health-check director. Configure only mutates state on success.
	if err := m.Director.Configure(cfg.Parse()); err != nil {
		return err
	}

	// 2. Data plane (services/VIPs).
	manifests := m.manifestsForConfigLocked(cfg)
	if err := m.Balancer.Configure(manifests); err != nil {
		return err
	}

	// 3. Data-plane VLAN prefixes (xvs client), if wired in.
	if m.ApplyPrefixes != nil {
		if err := m.ApplyPrefixes(cfg.Prefixes(), cfg.Prefixes6()); err != nil {
			return err
		}
	}

	// 4. BGP peer set and logging. These use serial channels, so ordering
	// relative to a later rollback is preserved.
	m.pool.Configure(cfg.Bgp(m.BGPLoopback, false))
	m.Logs.Configure(cfg.LoggingConfig())

	// 5. Publish the config generation and recompute derived state so that
	// /config.json, /status.json and /metrics all describe this version.
	m.config = cfg
	m.oldStats = map[Instance]Stats{}
	m.summary, m.services, m.oldStats = serviceStatus(cfg, m.Balancer, m.Director, nil)
	m.recalcStateLocked()

	m.publishRIB(m.rib)

	return nil
}

// applySnapshotLocked restores a full generation during rollback. The
// caller must hold m.mutex. When snap carries VIP state it is restored
// verbatim; otherwise the derived state is rebuilt from cfg.
func (m *Manager) applySnapshotLocked(cfg *Config, snap snapshot) error {
	if err := m.Director.Configure(cfg.Parse()); err != nil {
		return err
	}

	manifests := snap.manifest
	if manifests == nil {
		manifests = m.manifestsForConfigLocked(cfg)
	}
	if err := m.Balancer.Configure(manifests); err != nil {
		return err
	}

	if m.ApplyPrefixes != nil {
		if err := m.ApplyPrefixes(cfg.Prefixes(), cfg.Prefixes6()); err != nil {
			return err
		}
	}

	m.pool.Configure(cfg.Bgp(m.BGPLoopback, false))
	m.Logs.Configure(cfg.LoggingConfig())

	m.config = cfg

	if snap.vip != nil {
		m.configVersion = snap.version
		m.vip = map[netip.Addr]state{}
		for k, v := range snap.vip {
			m.vip[k] = v
		}
		m.rib = append([]netip.Addr(nil), snap.rib...)
		m.services = snap.services
		m.summary = snap.summary
		m.oldStats = snap.stats
	} else {
		m.oldStats = map[Instance]Stats{}
		m.summary, m.services, m.oldStats = serviceStatus(cfg, m.Balancer, m.Director, nil)
		m.recalcStateLocked()
	}

	m.publishRIB(m.rib)

	return nil
}

// recalcStateLocked rebuilds the VIP up/down map and advertised RIB from
// the current director status and the currently published configuration.
func (m *Manager) recalcStateLocked() {
	services := m.Director.Status()
	m.vip = vipState(services, m.vip, m.config.Priorities(), m.Logs, m.initialised.Load())
	m.rib = adjRIBOut(m.vip, m.initialised.Load(), m.ribMatureDelay())
}

// publishRIB hands a RIB update to the BGP pool and, when configured,
// mirrors it to the OnRIB observability hook. The slice handed to the pool
// is copied because the pool retains it asynchronously.
func (m *Manager) publishRIB(rib []netip.Addr) {
	out := append([]netip.Addr(nil), rib...)
	m.pool.RIB(out)
	if m.OnRIB != nil {
		m.OnRIB(append([]netip.Addr(nil), out...))
	}
}

// manifestsForConfigLocked builds the data-plane manifests for a
// configuration from the current director status (which carries the
// health state of backends).
func (m *Manager) manifestsForConfigLocked(cfg *Config) []Manifest {
	var manifests []Manifest
	for _, s := range m.Director.Status() {
		key := Service{Address: s.Address, Port: s.Port, Protocol: Protocol(s.Protocol)}
		service, ok := cfg.Services[key]
		if ok {
			manifests = append(manifests, toManifest(s, service))
		}
	}
	return manifests
}

// currentManifestsLocked returns the manifests describing the currently
// applied data-plane generation.
func (m *Manager) currentManifestsLocked() []Manifest {
	if m.config == nil {
		return nil
	}
	return m.manifestsForConfigLocked(m.config)
}

// manifestsForConfig returns the data-plane manifests implied by a
// configuration from the current director health state. Test helper.
func (m *Manager) manifestsForConfig(cfg *Config) []Manifest {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.manifestsForConfigLocked(cfg)
}

// TriggerReload requests an asynchronous configuration switch. Signals
// received while a switch is in flight are coalesced into one follow-up.
func (m *Manager) TriggerReload() bool {
	if m.reload == nil {
		return false
	}
	return m.reload.TriggerReload()
}

// Reload requests a switch and waits for the resulting attempt to finish.
func (m *Manager) Reload(ctx context.Context) error {
	if m.reload == nil {
		return errors.New("reload coordinator not initialised")
	}
	return m.reload.Reload(ctx)
}

// ReloadInfo returns a snapshot of reload counters and the current version.
func (m *Manager) ReloadInfo() ReloadInfo {
	var i ReloadInfo
	if m.reload != nil {
		i = m.reload.infoSnapshot()
	}
	m.mutex.Lock()
	i.Version = m.configVersion
	m.mutex.Unlock()
	return i
}

// Version returns the currently published configuration generation.
func (m *Manager) Version() uint64 {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.configVersion
}

// Shutdown performs an orderly stop: no further reloads are accepted, any
// switch in flight is allowed to complete (including rollback) and then the
// advertised RIB is withdrawn and BGP connections closed. Cleanup runs even
// if an in-flight switch failed.
func (m *Manager) Shutdown(ctx context.Context) error {
	if m.reload != nil {
		m.reload.beginShutdown()
		if err := m.reload.waitExited(ctx); err != nil {
			return err
		}
	}

	if m.cancel != nil {
		m.cancel()
	}

	if m.bgpDone != nil {
		select {
		case <-m.bgpDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if m.Director != nil && !m.directorStopped.Swap(true) {
		m.Director.Stop()
	}

	return nil
}
