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
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
)

// fakeBalancer is an in-memory Balancer used by the reload tests. It
// records the manifest generations applied to the data plane and can be
// told to fail or block applies based on predicates, which is the
// failure-injection point used to exercise rollback and in-flight waits.
type fakeBalancer struct {
	mu sync.Mutex

	applied  [][]Manifest // every successful Configure call, in order
	allCalls [][]string   // service keys handed to every Configure call (including failed)
	failNext int          // number of upcoming Configure calls which must fail
	failIf   func([]Manifest) bool

	// blockIf decides whether a Configure call (identified by its call
	// index) parks until unblock() is invoked. A selective predicate lets
	// tests park only the reload worker's call and never the independent
	// health/BGP goroutine, which holds the manager mutex while applying.
	blockIf     func(manifests []Manifest, callIndex int) bool
	release     chan struct{}
	releaseOnce sync.Once

	enterApply chan struct{} // signalled each time Configure is entered
	metrics    []string
}

func (f *fakeBalancer) Stats() (Summary, map[Instance]Stats) {
	return Summary{}, map[Instance]Stats{}
}

func (f *fakeBalancer) Configure(manifests []Manifest) error {
	f.mu.Lock()
	if f.enterApply != nil {
		select {
		case f.enterApply <- struct{}{}:
		default:
		}
	}
	keys := manifestKeys(manifests)
	f.allCalls = append(f.allCalls, keys)
	callIndex := len(f.allCalls) - 1

	shouldFail := f.failNext > 0
	if shouldFail {
		f.failNext--
	}
	if !shouldFail && f.failIf != nil {
		shouldFail = f.failIf(manifests)
	}

	var release chan struct{}
	if f.blockIf != nil && f.blockIf(manifests, callIndex) {
		release = f.release
	}
	f.mu.Unlock()

	if release != nil {
		<-release
	}

	if shouldFail {
		return errors.New("injected data-plane failure")
	}

	f.mu.Lock()
	cp := append([]Manifest(nil), manifests...)
	f.applied = append(f.applied, cp)
	f.mu.Unlock()

	return nil
}

func (f *fakeBalancer) Metrics() ([]string, []string) {
	return nil, f.metrics
}

// unblock releases any parked Configure calls and disables further
// blocking. Safe to call multiple times.
func (f *fakeBalancer) unblock() {
	f.mu.Lock()
	f.blockIf = nil
	ch := f.release
	f.mu.Unlock()
	if ch != nil {
		f.releaseOnce.Do(func() { close(ch) })
	}
}

// armBlock makes the balancer park any Configure call whose manifests
// satisfy pred (or, when pred is nil, the next call) until unblock. It
// must be set up before the reload that should be parked.
func (f *fakeBalancer) armBlock(pred func([]Manifest) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.release = make(chan struct{})
	f.releaseOnce = sync.Once{}
	f.blockIf = func(manifests []Manifest, callIndex int) bool {
		if pred != nil {
			return pred(manifests)
		}
		return callIndex == 0
	}
}

// appliedKeys returns the service keys of the latest successful generation.
func (f *fakeBalancer) appliedKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.applied) == 0 {
		return []string{}
	}
	return manifestKeys(f.applied[len(f.applied)-1])
}

func (f *fakeBalancer) generations() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.applied)
}

// callCount returns the total number of Configure invocations.
func (f *fakeBalancer) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.allCalls)
}

// baseline records the manifests of the initial generation so later
// comparisons have a reference even before the first Configure call.
func (f *fakeBalancer) baseline(manifests []Manifest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, append([]Manifest(nil), manifests...))
}

func manifestKeys(manifests []Manifest) []string {
	var keys []string
	for _, m := range manifests {
		keys = append(keys, m.Service().String())
	}
	sort.Strings(keys)
	return keys
}

// mustParseAddr is a test helper which fails the test on a bad address.
func mustParseAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("bad address %q: %v", s, err)
	}
	return a
}

// testConfig builds a Config with the given service keys, each having a
// single destination and no health checks (so no network probes run).
//
// Each key is "vip:port:protocol" (eg. "192.0.2.10:80:tcp"); destinations
// are derived deterministically from the service port as 10.0.0.x:port.
func testConfig(keys ...string) *Config {
	cfg := &Config{Services: services{}}

	for i, key := range keys {
		var svc Service
		if err := svc.UnmarshalText([]byte(key)); err != nil {
			panic(fmt.Sprintf("bad service key %q: %v", key, err))
		}

		dst := Destination{Address: netip.MustParseAddr(fmt.Sprintf("10.0.0.%d", i+1)), Port: svc.Port}

		cfg.Services[svc] = ServiceDefinition{
			Name:        "svc-" + key,
			Description: "test service " + key,
			Priority:    LOW,
			Need:        1,
			Scheduler:   "rr",
			Destinations: map[Destination]Real{
				dst: {Weight: 1},
			},
		}
	}

	return cfg
}

// writeConfig writes a config as JSON into a fresh temporary file and
// returns its path. The directory is removed automatically at test end.
func writeConfig(t *testing.T, cfg *Config) string {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	writeConfigTo(t, path, cfg)
	return path
}

func writeConfigTo(t *testing.T, path string, cfg *Config) {
	t.Helper()

	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

// writeRaw writes arbitrary bytes to a temporary config file, for testing
// malformed input.
func writeRaw(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write raw config: %v", err)
	}
	return path
}
