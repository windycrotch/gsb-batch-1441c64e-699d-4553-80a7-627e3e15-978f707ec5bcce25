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
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DunkelCloud/ToolMesh/internal/backend"
	"github.com/DunkelCloud/ToolMesh/internal/config"
	"github.com/DunkelCloud/ToolMesh/internal/credentials"
	"github.com/DunkelCloud/ToolMesh/internal/dadl"
)

// mapCredStore is an in-memory CredentialStore for the atomic-switch tests:
// each REST backend's bearer credential is read through it at call time.
type mapCredStore struct {
	mu    sync.Mutex
	creds map[string]string
}

func newMapCredStore(creds map[string]string) *mapCredStore {
	return &mapCredStore{creds: creds}
}

func (s *mapCredStore) Get(_ context.Context, logicalName string, _ credentials.TenantInfo) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.creds[logicalName]
	if !ok {
		return "", fmt.Errorf("credential %q not found", logicalName)
	}
	return v, nil
}

func (s *mapCredStore) Healthy(context.Context) error { return nil }

// authDADL is a bearer-auth DADL whose one tool records the Authorization
// header the server receives, so a test can tell which credential a backend
// actually sent.
const authDADL = `spec: "https://dadl.ai/spec/dadl-spec-v0.2.md"
backend:
  name: %s
  type: rest
  base_url: "%s"
  description: "Auth test"
  auth:
    type: bearer
    credential: %s
  tools:
    get_ping:
      method: GET
      path: /ping
      description: "Ping"
`

// authServer answers /ping and keeps the Authorization header of every
// request it receives.
type authServer struct {
	srv      *httptest.Server
	headers  []string
	mu       sync.Mutex
	entered  chan struct{}
	release  chan struct{}
	releaseO sync.Once
}

func newAuthServer(t *testing.T, blockCalls bool) *authServer {
	t.Helper()
	a := &authServer{
		entered: make(chan struct{}, 64),
		release: make(chan struct{}),
	}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		a.mu.Lock()
		a.headers = append(a.headers, h)
		a.mu.Unlock()
		select {
		case a.entered <- struct{}{}:
		default:
		}
		if blockCalls {
			<-a.release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(a.srv.Close)
	t.Cleanup(a.unblock)
	return a
}

func (a *authServer) unblock()    { a.releaseO.Do(func() { close(a.release) }) }
func (a *authServer) url() string { return a.srv.URL }

func (a *authServer) lastHeaders() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.headers...)
}

// startAtomicReloadServer builds the backends in dir the way
// startReloadServer does, but over the given credential store and with a
// log buffer the tests inspect for the reload diagnostics.
func startAtomicReloadServer(t *testing.T, dir string, creds credentials.CredentialStore, logs *bytes.Buffer) *reloadServer {
	t.Helper()
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(logs, nil))
	cfg := &config.Config{
		BackendsConfigPath: filepath.Join(dir, reloadConfig),
		DADLDir:            dir,
		UnitsDir:           filepath.Join(dir, "units"),
	}
	bc := &buildBackendsConfig{cfg: cfg, credStore: creds, logger: logger, owners: dadl.NewCredentialOwners()}
	build := func(ctx context.Context) (*backendsResult, error) {
		res, err := buildBackends(ctx, bc)
		if res != nil {
			t.Cleanup(res.mcpAdapter.Close)
		}
		return res, err
	}

	res, err := build(ctx)
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	bc.owners.Replace(res.owners)
	s := &reloadServer{userBackends: &userBackendRegistry{}, health: &recordedHealthTargets{}}
	s.health.Replace(ctx, res.healthTargets)
	s.composite = backend.NewCompositeBackend(res.named)
	echo := backend.NewEchoBackend()
	s.composite.AddNamed(reloadEcho, echo)
	for _, p := range res.passthroughs {
		s.composite.AddPassthrough(p)
	}
	s.userBackends.set(res.named)
	units, adapters := loadUnits(ctx, cfg.UnitsDir, cfg.DADLDir, creds, bc.owners, nil, s.composite, logger)
	t.Cleanup(func() {
		for _, a := range adapters {
			a.Close()
		}
	})
	bc.units = units
	s.reloader = &backendsReloader{
		build:        build,
		composite:    s.composite,
		echo:         echo,
		units:        units,
		userBackends: s.userBackends,
		health:       s.health,
		owners:       bc.owners,
		logger:       logger,
		adapter:      res.mcpAdapter,
	}
	t.Cleanup(s.reloader.close)
	return s
}

func writeDADL(t *testing.T, dir, name, entry, baseURL, credential string) {
	t.Helper()
	content := fmt.Sprintf(authDADL, entry, baseURL, credential)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeBackends(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, reloadConfig), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ownersAllow builds a CredentialScope on the owner table the reloader has
// in force and asks whether entry may read credential, the exact decision a
// REST adapter makes when it injects a bearer token.
func ownersAllow(t *testing.T, r *backendsReloader, entry, credential string) bool {
	t.Helper()
	r.mu.Lock()
	owners := r.owners
	r.mu.Unlock()
	scope, err := dadl.NewCredentialScope(entry, nil, nil, owners)
	if err != nil {
		t.Fatal(err)
	}
	return scope.Allows(credential)
}

// After a successful rebuild the backends the client sees and the
// credential-name division are those of the new configuration together:
// the new entry is in the tool list and owns its namespace, and the entry
// that used to own the name loses it at the same moment. A second successful
// rebuild moves the division again, and the health targets follow each time.
func TestAtomicReload_CredentialOwnershipMovesWithBackends(t *testing.T) {
	srv := newAuthServer(t, false)
	dir := t.TempDir()
	creds := newMapCredStore(map[string]string{
		"alpha_token":             "ALPHA-SECRET",
		"alpha_extra_token":       "EXTRA-SECRET",
		"alpha_extra_admin_token": "ADMIN-SECRET",
	})
	// Both DADLs stay inside their own entry's namespace, so each build
	// loads: the point of the test is the owner-table move, which is also
	// what a fail-closed binding refusal is decided from.
	writeDADL(t, dir, "alpha.dadl", "alpha", srv.url(), "alpha_token")
	writeDADL(t, dir, "alpha-extra.dadl", "alpha-extra", srv.url(), "alpha_extra_admin_token")
	writeBackends(t, dir, `
backends:
  - name: alpha
    transport: rest
    dadl: alpha.dadl
`)
	var logs bytes.Buffer
	s := startAtomicReloadServer(t, dir, creds, &logs)

	// Before the switch alpha alone owns the whole alpha_* namespace.
	if !ownersAllow(t, s.reloader, "alpha", "alpha_extra_token") {
		t.Fatal("at startup alpha does not own its own namespace")
	}

	// Rebuild 1: add alpha-extra, which takes the longer namespace over.
	writeDADL(t, dir, "alpha-extra.dadl", "alpha-extra", srv.url(), "alpha_extra_admin_token")
	writeBackends(t, dir, `
backends:
  - name: alpha
    transport: rest
    dadl: alpha.dadl
  - name: alpha-extra
    transport: rest
    dadl: alpha-extra.dadl
`)
	if err := s.reloader.reload(context.Background()); err != nil {
		t.Fatalf("first reload: %v", err)
	}
	names := s.composite.BackendNames()
	if !slices.Contains(names, "alpha-extra") {
		t.Errorf("alpha-extra missing after the reload: %v", names)
	}
	if ownersAllow(t, s.reloader, "alpha", "alpha_extra_token") {
		t.Error("alpha still reads alpha_extra_token after alpha-extra took the namespace")
	}
	if !ownersAllow(t, s.reloader, "alpha-extra", "alpha_extra_admin_token") {
		t.Error("alpha-extra does not own alpha_extra_admin_token after the reload")
	}
	if got := s.health.names; len(got) != 0 {
		t.Errorf("health targets = %v, want none (the DADL declares no check)", got)
	}

	// Rebuild 2: remove alpha-extra again; ownership must move back with
	// the backend set, in the same switch.
	writeBackends(t, dir, `
backends:
  - name: alpha
    transport: rest
    dadl: alpha.dadl
`)
	if err := s.reloader.reload(context.Background()); err != nil {
		t.Fatalf("second reload: %v", err)
	}
	if names := s.composite.BackendNames(); slices.Contains(names, "alpha-extra") {
		t.Errorf("alpha-extra still served after being removed: %v", names)
	}
	if !ownersAllow(t, s.reloader, "alpha", "alpha_extra_token") {
		t.Error("alpha did not get its namespace back when alpha-extra was removed")
	}
}

// A rebuild that fails — the file does not parse, a backend is refused, or
// an MCP backend does not connect — changes nothing. The composite, the
// credential division, the health targets and the user backend registry
// keep the previous configuration, and the failure leaves a diagnostic log.
func TestAtomicReload_FailureKeepsOldConfiguration(t *testing.T) {
	relay := newRelayServer(t)
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeReloadFiles(t, dir, map[string]string{reloadDADL: testDADLContent})
	writeBackends(t, dir, strings.ReplaceAll(reloadWithMCP, reloadURL, relay.url))
	// The unit "lone" is loaded at startup so the reloader's build can
	// refuse an entry under its name before the entry's MCP server connects.
	writeReloadUnit(t, dir)
	s := startAtomicReloadServer(t, dir, credentials.NewEmbeddedStore(), &bytes.Buffer{})
	before := s.state(t)
	version := s.composite.ToolSetVersion()
	oldAdapter := s.reloader.currentAdapter()

	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name:    "file does not parse",
			config:  reloadStartup + "unknown_key: true\n",
			wantErr: "parse backends config",
		},
		{
			name: "MCP backend does not connect",
			config: `
backends:
  - name: ghost
    transport: stdio
    command: toolmesh-atomic-test-no-such-command
`,
			wantErr: "MCP backends did not connect: ghost",
		},
		{
			name: "REST backend refused by the credential binding",
			config: `
backends:
  - name: mine
    transport: rest
    dadl: scope.dadl
`,
			wantErr: "backends refused to load: mine",
		},
		{
			name: "REST entry with a DADL that does not parse",
			config: `
backends:
  - name: broken
    transport: rest
    dadl: broken.dadl
`,
			wantErr: "backends refused to load: broken",
		},
		{
			name: "MCP entry takes the name of a unit",
			config: strings.ReplaceAll(`
backends:
  - name: lone
    transport: stdio
    command: 'EXE'
    args: ['-test.run=^TestHelperReloadMCPServer$']
`, "EXE", exe),
			wantErr: "running unit (lone)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			s.reloader.logger = slog.New(slog.NewTextHandler(&logs, nil))
			writeReloadUnit(t, dir)
			writeReloadFiles(t, dir, map[string]string{
				"scope.dadl":  scopeDADL,
				"broken.dadl": "this is not a DADL: [\n",
			})
			writeBackends(t, dir, tt.config)

			err := s.reloader.reload(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("reload error = %v, want one containing %q", err, tt.wantErr)
			}
			if got := s.state(t); !stateEqual(got, before) {
				t.Errorf("a failed reload changed the backends:\nbefore %+v\nafter  %+v", before, got)
			}
			if s.composite.ToolSetVersion() != version {
				t.Error("a failed reload published a new tool set")
			}
			if s.reloader.currentAdapter() != oldAdapter {
				t.Error("a failed reload replaced the MCP adapter in force")
			}
			if log := logs.String(); !strings.Contains(log, "previous configuration stays in force") ||
				!strings.Contains(log, tt.wantErr) {
				t.Errorf("the diagnostic log is missing or does not name the reason:\n%s", log)
			}
		})
	}

	// The old adapter is still connected and the old tool set is served
	// after every refused rebuild.
	if err := oldAdapter.Healthy(context.Background()); err != nil {
		t.Errorf("the old MCP adapter was lost after the failed rebuilds: %v", err)
	}
	if !slices.Contains(s.composite.BackendNames(), "relay") {
		t.Error("the old MCP backend disappeared after the failed rebuilds")
	}
	if got := s.state(t); !stateEqual(got, before) {
		t.Errorf("the failed rebuilds left the state changed:\nbefore %+v\nafter  %+v", before, got)
	}
}

// A switch never exposes a half-new state. Many calls run while the
// configuration flips back and forth; every call either runs entirely
// against the old configuration or entirely against the new one. Every
// Authorization header a server receives is one of the two configured
// tokens, and the token each backend may send always matches the credential
// division in force: an old adapter can never decide with the new division
// (which would refuse its call) nor a new adapter with the old one.
func TestAtomicReload_ConcurrentCallsSeeNoMixedState(t *testing.T) {
	srv := newAuthServer(t, false)
	dir := t.TempDir()
	creds := newMapCredStore(map[string]string{
		"alpha_token":       "ALPHA-SECRET",
		"alpha_admin_token": "ADMIN-SECRET",
	})
	writeDADL(t, dir, "alpha.dadl", "alpha", srv.url(), "alpha_token")
	writeDADL(t, dir, "alpha-admin.dadl", "alpha-admin", srv.url(), "alpha_admin_token")
	writeBackends(t, dir, `
backends:
  - name: alpha
    transport: rest
    dadl: alpha.dadl
`)
	var logs bytes.Buffer
	s := startAtomicReloadServer(t, dir, creds, &logs)

	// Old configuration: only alpha exists and owns alpha_admin_token by
	// its namespace until alpha-admin is configured.
	if !ownersAllow(t, s.reloader, "alpha", "alpha_admin_token") {
		t.Fatal("at startup alpha owns the alpha_admin_* namespace")
	}

	const callers = 40
	var wg sync.WaitGroup
	var callErrs atomic.Int32
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// Every call goes through the composite, as the executor does.
			// The credential lookup happens inside the adapter the call was
			// routed to: a half-switched state would make an old adapter
			// decide with the new division and fail, since alpha-admin then
			// owns alpha_admin_token, or make a call reach a missing backend.
			res, err := s.composite.Execute(context.Background(), "alpha_get_ping", map[string]any{})
			if err != nil {
				callErrs.Add(1)
				t.Errorf("alpha_get_ping: %v", err)
				return
			}
			if res.IsError {
				callErrs.Add(1)
				t.Error("alpha_get_ping returned an error result")
			}
		}()
	}

	alphaOnly := `
backends:
  - name: alpha
    transport: rest
    dadl: alpha.dadl
`
	alphaAndAdmin := alphaOnly + `  - name: alpha-admin
    transport: rest
    dadl: alpha-admin.dadl
`
	close(start)
	// Flip the configuration while the calls run, repeatedly and in order:
	// the reloader serializes the rebuilds, and each switch is whole, so
	// every call lands on one consistent configuration.
	for i := 0; i < 6; i++ {
		if i%2 == 0 {
			writeBackends(t, dir, alphaAndAdmin)
		} else {
			writeBackends(t, dir, alphaOnly)
		}
		if err := s.reloader.reload(context.Background()); err != nil {
			t.Fatalf("reload %d: %v", i, err)
		}
	}
	// End on the two-backend configuration for the final assertions.
	writeBackends(t, dir, alphaAndAdmin)
	if err := s.reloader.reload(context.Background()); err != nil {
		t.Fatalf("final reload: %v", err)
	}
	wg.Wait()
	if callErrs.Load() != 0 {
		t.Errorf("%d of %d concurrent calls failed against a switching configuration", callErrs.Load(), callers)
	}

	// Final state: alpha-admin exists, and the namespace moved with it.
	if !slices.Contains(s.composite.BackendNames(), "alpha-admin") {
		t.Error("alpha-admin missing after the flurry of switches")
	}
	if ownersAllow(t, s.reloader, "alpha", "alpha_admin_token") {
		t.Error("alpha still owns the alpha-admin namespace after the final switch")
	}
	if !ownersAllow(t, s.reloader, "alpha-admin", "alpha_admin_token") {
		t.Error("alpha-admin does not own its namespace after the final switch")
	}
	// Every call that reached the server carried a well-formed bearer token
	// of exactly one of the two configured credentials — never an empty or
	// mixed Authorization header, and one header per call.
	want := map[string]bool{"Bearer ALPHA-SECRET": true, "Bearer ADMIN-SECRET": true}
	headers := srv.lastHeaders()
	if len(headers) != callers {
		t.Errorf("the server received %d calls, want %d", len(headers), callers)
	}
	for _, h := range headers {
		if !want[h] {
			t.Errorf("a call sent Authorization %q, want one of the two configured bearer tokens", h)
		}
	}
}

// A switch must not close the adapters it replaces while a call that
// started on them is still running. The replaced adapter stays open until
// the in-flight call returns, and only then is closed; the call itself
// completes on the adapter it started with, never retried against the new
// one.
func TestAtomicReload_ReplacedAdapterClosesAfterInFlightCalls(t *testing.T) {
	relay := newRelayServer(t)
	s, writeConfig, reports := startMCPReloadServer(t, relay, reloadWithMCP)
	ctx := context.Background()
	old := s.reloader.currentAdapter()
	if err := old.Healthy(ctx); err != nil {
		t.Fatalf("MCP backends not connected at startup: %v", err)
	}

	// Start a call on the relay and wait until it is inside the server.
	answer := make(chan struct {
		text string
		err  error
	}, 1)
	go func() {
		text, err := callTool(s, reloadRelayWait)
		answer <- struct {
			text string
			err  error
		}{text, err}
	}()
	<-relay.entered

	writeConfig(reloadWithMCP + reloadBeta)
	if err := s.reloader.reload(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}

	// The switch is done, but the old adapter must stay open while its call
	// runs: check for a quiet window rather than an instant, so a premature
	// close cannot hide behind scheduling.
	for deadline := time.Now().Add(reloadQuiet); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if err := old.Healthy(ctx); err != nil {
			t.Fatalf("the replaced adapter was closed while its call was running: %v", err)
		}
	}

	relay.release()
	got := <-answer
	if got.err != nil || got.text != reloadReleased {
		t.Fatalf("the in-flight call answered %q, %v; want %q", got.text, got.err, reloadReleased)
	}
	if n := relay.calls.Load(); n != 1 {
		t.Errorf("the relay received the call %d times, want exactly once", n)
	}

	// Once the call has returned, the replaced adapter is closed and its
	// stdio child ends; the new adapter keeps serving.
	s.reloader.closing.Wait()
	if err := old.Healthy(ctx); err == nil {
		t.Error("the replaced adapter stayed open after its in-flight call returned")
	}
	waitUntil(t, "the replaced stdio child has ended", func() bool { return runningChildren(t, reports) == 1 })
	if text, err := callTool(s, reloadRelayWait); err != nil || text != reloadReleased {
		t.Errorf("the new adapter does not serve after the switch: %q, %v", text, err)
	}
}

// Several rapid edits leave the last successful rebuild in force. A failed
// rebuild in the middle neither publishes anything nor blocks the rebuilds
// around it, and the final switch is the one the last good file describes.
func TestAtomicReload_RapidEditsKeepLastSuccessfulBuild(t *testing.T) {
	srv := newAuthServer(t, false)
	dir := t.TempDir()
	creds := newMapCredStore(map[string]string{
		"alpha_token": "ALPHA-SECRET",
		"beta_token":  "BETA-SECRET",
		"gamma_token": "GAMMA-SECRET",
	})
	writeDADL(t, dir, "alpha.dadl", "alpha", srv.url(), "alpha_token")
	writeDADL(t, dir, "beta.dadl", "beta", srv.url(), "beta_token")
	writeDADL(t, dir, "gamma.dadl", "gamma", srv.url(), "gamma_token")
	writeBackends(t, dir, `
backends:
  - name: alpha
    transport: rest
    dadl: alpha.dadl
`)
	var logs bytes.Buffer
	s := startAtomicReloadServer(t, dir, creds, &logs)
	ctx := context.Background()

	alphaOnly := `
backends:
  - name: alpha
    transport: rest
    dadl: alpha.dadl
`
	alphaBeta := alphaOnly + `  - name: beta
    transport: rest
    dadl: beta.dadl
`
	alphaBetaGamma := alphaBeta + `  - name: gamma
    transport: rest
    dadl: gamma.dadl
`
	broken := alphaBeta + "unknown_key: true\n"

	// Drive the reloads one after another, as a watcher polling every few
	// seconds would on a file being edited quickly. Each failure must be
	// swallowed by the next success and never overwrite what is in force.
	edits := []struct {
		config  string
		wantErr bool
	}{
		{alphaBeta, false},
		{broken, true},
		{alphaBetaGamma, false},
		{broken, true},
		{alphaBeta, false}, // last successful build: alpha + beta, no gamma
	}
	for _, e := range edits {
		writeBackends(t, dir, e.config)
		err := s.reloader.reload(ctx)
		if e.wantErr && err == nil {
			t.Error("a broken configuration reloaded without an error")
		}
		if !e.wantErr && err != nil {
			t.Errorf("a good configuration failed to reload: %v", err)
		}
	}

	// The file on disk is the broken last write; a watcher tick on it must
	// fail and leave the last successful rebuild (alpha + beta) in force.
	writeBackends(t, dir, broken)
	if err := s.reloader.reload(ctx); err == nil {
		t.Error("the broken file on disk reloaded without an error")
	}
	got := s.state(t)
	wantBackends := []string{reloadAlpha, "beta", reloadEcho}
	if !slices.Equal(got.backends, wantBackends) {
		t.Errorf("backends in force = %v, want the last successful build %v", got.backends, wantBackends)
	}
	for _, tool := range []string{"alpha_get_ping", "beta_get_ping"} {
		if !slices.Contains(got.tools, tool) {
			t.Errorf("tool %s missing after the rapid edits: %v", tool, got.tools)
		}
	}
	if slices.Contains(got.tools, "gamma_get_ping") {
		t.Error("a removed backend's tool is still served")
	}
	if !ownersAllow(t, s.reloader, "beta", "beta_token") {
		t.Error("the credential division does not match the last successful build")
	}
	if ownersAllow(t, s.reloader, "gamma", "gamma_token") {
		t.Error("the failed gamma build left its credential division in force")
	}
}

// The health targets change in the same switch as the backends: after a
// successful reload the old targets are no longer the monitored set and the
// new ones are; a failed reload leaves the old targets monitored.
func TestAtomicReload_HealthTargetsSwapWithBackends(t *testing.T) {
	dir := t.TempDir()
	writeReloadFiles(t, dir, map[string]string{
		reloadConfig: reloadStartup,
		reloadDADL:   testDADLContent,
	})
	s := startAtomicReloadServer(t, dir, credentials.NewEmbeddedStore(), &bytes.Buffer{})
	if got := s.health.names; len(got) != 0 {
		t.Fatalf("startup health targets = %v, want none", got)
	}

	// New DADL declaring a health check; the recorded monitor stands in for
	// the real one but keeps exactly the set it was last given.
	writeReloadFiles(t, dir, map[string]string{reloadDADL: reloadChangedDADL})
	if err := s.reloader.reload(context.Background()); err != nil {
		t.Fatalf("reload with a health target: %v", err)
	}
	if got := s.health.names; !slices.Equal(got, []string{reloadAlpha}) {
		t.Errorf("health targets after the switch = %v, want [alpha]", got)
	}

	before := s.state(t)
	writeBackends(t, dir, reloadStartup+"unknown_key: true\n")
	if err := s.reloader.reload(context.Background()); err == nil {
		t.Error("a broken configuration reloaded without an error")
	}
	if got := s.state(t); !stateEqual(got, before) {
		t.Errorf("a failed reload changed the health targets:\nbefore %+v\nafter  %+v", before, got)
	}

	// Removing the check again must retire the target in the same switch.
	writeReloadFiles(t, dir, map[string]string{reloadDADL: testDADLContent})
	writeBackends(t, dir, reloadStartup)
	if err := s.reloader.reload(context.Background()); err != nil {
		t.Fatalf("reload without a health target: %v", err)
	}
	if got := s.health.names; len(got) != 0 {
		t.Errorf("health targets after removing the check = %v, want none", got)
	}
}
