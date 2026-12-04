package proxy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go-reauth-proxy/pkg/config"
	"go-reauth-proxy/pkg/models"
)

// unwritableConfigManager returns a manager backed by a path whose parent
// component is a regular file, so every durable write fails deterministically
// on every supported platform.
func unwritableConfigManager(t *testing.T) *config.Manager {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("block"), 0600); err != nil {
		t.Fatal(err)
	}
	return config.NewManager(filepath.Join(blocker, "config.json"))
}

func otherListenerScope(scope string) string {
	if scope == models.GatewayListenerScopeLoopback {
		return models.GatewayListenerScopeAll
	}
	return models.GatewayListenerScopeLoopback
}

// TestSetGatewayListenerConfigSuccessConvergesRuntimeMemoryAndDisk proves the
// happy path leaves the runtime hook, the in-memory snapshot and the persisted
// configuration all describing the same scope.
func TestSetGatewayListenerConfigSuccessConvergesRuntimeMemoryAndDisk(t *testing.T) {
	handler, manager := newAdditionalProxyTestHandler(t)
	previous := handler.GetGatewayListenerConfig()
	nextScope := otherListenerScope(previous.Scope)

	var hookCandidates []string
	handler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
		hookCandidates = append(hookCandidates, candidate.Scope)
		// The in-memory snapshot must only move after the runtime bind succeeds.
		if got := handler.GetGatewayListenerConfig(); got != previous {
			t.Fatalf("runtime hook observed listener config %#v, want previous %#v", got, previous)
		}
		return nil
	})

	if err := handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: nextScope}); err != nil {
		t.Fatalf("SetGatewayListenerConfig() returned error: %v", err)
	}
	if len(hookCandidates) != 1 || hookCandidates[0] != nextScope {
		t.Fatalf("hook candidates = %v, want [%s]", hookCandidates, nextScope)
	}
	if got := handler.GetGatewayListenerConfig().Scope; got != nextScope {
		t.Fatalf("in-memory scope = %q, want %q", got, nextScope)
	}
	stored, err := manager.Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if got := stored.GatewayListener.Scope; got != nextScope {
		t.Fatalf("persisted scope = %q, want %q", got, nextScope)
	}
}

// TestSetGatewayListenerConfigBindFailureKeepsPreviousListener verifies that a
// failed target bind leaves the original listener serving: no persistence, no
// in-memory drift and no rollback hook invocation.
func TestSetGatewayListenerConfigBindFailureKeepsPreviousListener(t *testing.T) {
	handler, manager := newAdditionalProxyTestHandler(t)
	previous := handler.GetGatewayListenerConfig()
	nextScope := otherListenerScope(previous.Scope)

	bindErr := errors.New("listen tcp: address already in use")
	hookCalls := 0
	handler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
		hookCalls++
		if candidate.Scope != nextScope {
			t.Fatalf("hook candidate = %q, want %q", candidate.Scope, nextScope)
		}
		return bindErr
	})

	err := handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: nextScope})
	if !errors.Is(err, bindErr) {
		t.Fatalf("SetGatewayListenerConfig() error = %v, want wrapped %v", err, bindErr)
	}
	if hookCalls != 1 {
		t.Fatalf("hook calls = %d, want 1 (no rollback after a bind that never took effect)", hookCalls)
	}
	if got := handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("in-memory listener config = %#v, want previous %#v", got, previous)
	}
	stored, loadErr := manager.Load()
	if loadErr != nil {
		t.Fatalf("Load() returned error: %v", loadErr)
	}
	if got := stored.GatewayListener; got != previous {
		t.Fatalf("persisted listener config = %#v, want previous %#v", got, previous)
	}
}

// TestSetGatewayListenerConfigPersistFailureRollsBackRuntime ensures that an
// already-applied runtime bind is revoked when durability rejects the change,
// and that the in-memory snapshot never stays ahead of the on-disk config.
func TestSetGatewayListenerConfigPersistFailureRollsBackRuntime(t *testing.T) {
	// Seed a readable config in a healthy location, then move the handler onto
	// an unwritable path so only the save step fails after the bind succeeds.
	healthyPath := filepath.Join(t.TempDir(), "config.json")
	healthyManager := config.NewManager(healthyPath)
	initialCfg, err := healthyManager.Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	manager := unwritableConfigManager(t)
	handler := NewHandler(7996, 7999, manager, initialCfg, filepath.Join(t.TempDir(), "logs"), nil)
	t.Cleanup(handler.gatewayLogManager.Close)

	previous := handler.GetGatewayListenerConfig()
	nextScope := otherListenerScope(previous.Scope)

	var hookSequence []string
	handler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
		hookSequence = append(hookSequence, candidate.Scope)
		return nil
	})

	err = handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: nextScope})
	if err == nil {
		t.Fatal("SetGatewayListenerConfig() succeeded despite a persistence failure")
	}
	wantSequence := []string{nextScope, previous.Scope}
	if len(hookSequence) != 2 || hookSequence[0] != wantSequence[0] || hookSequence[1] != wantSequence[1] {
		t.Fatalf("hook sequence = %v, want %v (apply then rollback)", hookSequence, wantSequence)
	}
	if got := handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("in-memory listener config = %#v, want previous %#v", got, previous)
	}
	// The healthy on-disk configuration was never touched by the failed save.
	stored, loadErr := healthyManager.Load()
	if loadErr != nil {
		t.Fatalf("Load() returned error: %v", loadErr)
	}
	if got := stored.GatewayListener; got != previous {
		t.Fatalf("persisted listener config = %#v, want previous %#v", got, previous)
	}
}

// TestSetGatewayListenerConfigPersistFailureReportsBrokenRollback covers the
// double-failure case: persistence fails and the runtime rollback also fails.
// The returned error must mention both failures instead of pretending success,
// while the in-memory snapshot still reflects the last known durable scope.
func TestSetGatewayListenerConfigPersistFailureReportsBrokenRollback(t *testing.T) {
	healthyPath := filepath.Join(t.TempDir(), "config.json")
	healthyManager := config.NewManager(healthyPath)
	initialCfg, err := healthyManager.Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	manager := unwritableConfigManager(t)
	handler := NewHandler(7996, 7999, manager, initialCfg, filepath.Join(t.TempDir(), "logs"), nil)
	t.Cleanup(handler.gatewayLogManager.Close)

	previous := handler.GetGatewayListenerConfig()
	nextScope := otherListenerScope(previous.Scope)
	rollbackErr := errors.New("rollback listener vanished")

	var hookSequence []string
	handler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
		hookSequence = append(hookSequence, candidate.Scope)
		if candidate.Scope == previous.Scope {
			return rollbackErr
		}
		return nil
	})

	err = handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: nextScope})
	if err == nil {
		t.Fatal("SetGatewayListenerConfig() succeeded despite persistence and rollback failures")
	}
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("error = %v, want it to wrap rollback error %v", err, rollbackErr)
	}
	// Both root causes must remain visible instead of being masked by a
	// generic failure message.
	if got := err.Error(); !strings.Contains(got, "persist") || !strings.Contains(got, "restore") || !strings.Contains(got, rollbackErr.Error()) {
		t.Fatalf("error %q must describe persistence failure and rollback error %q", got, rollbackErr)
	}
	if got := handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("in-memory listener config = %#v, want durable previous %#v", got, previous)
	}
	if len(hookSequence) != 2 {
		t.Fatalf("hook sequence = %v, want apply plus rollback attempt", hookSequence)
	}
}

// TestSetGatewayListenerConfigConcurrentSubmissionsSerialize proves that only
// one scope transition is in flight at a time: concurrent submissions never
// overlap their bind/rollback hooks and every goroutine observes the final
// committed scope.
func TestSetGatewayListenerConfigConcurrentSubmissionsSerialize(t *testing.T) {
	handler, manager := newAdditionalProxyTestHandler(t)
	previous := handler.GetGatewayListenerConfig()
	nextScope := otherListenerScope(previous.Scope)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var hookTotal atomic.Int32
	handler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
		current := inFlight.Add(1)
		for {
			observed := maxInFlight.Load()
			if current <= observed || maxInFlight.CompareAndSwap(observed, current) {
				break
			}
		}
		hookTotal.Add(1)
		inFlight.Add(-1)
		return nil
	})

	const goroutines = 16
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	start := make(chan struct{})
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: nextScope})
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent SetGatewayListenerConfig() returned error: %v", err)
		}
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent runtime transitions = %d, want 1", got)
	}
	// Exactly one real transition: same-scope submissions short-circuit once
	// the winner commits, so the listener is bound once and never thrashed.
	if got := hookTotal.Load(); got != 1 {
		t.Fatalf("runtime transition count = %d, want 1", got)
	}
	if got := handler.GetGatewayListenerConfig().Scope; got != nextScope {
		t.Fatalf("in-memory scope = %q, want %q", got, nextScope)
	}
	stored, err := manager.Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if got := stored.GatewayListener.Scope; got != nextScope {
		t.Fatalf("persisted scope = %q, want %q", got, nextScope)
	}
}

// TestSetGatewayListenerConfigConcurrentOpposingScopesConverge fires both
// scope values concurrently. Serialization must produce one durable winner
// without ever overlapping two binds, and memory must match disk afterwards.
func TestSetGatewayListenerConfigConcurrentOpposingScopesConverge(t *testing.T) {
	handler, manager := newAdditionalProxyTestHandler(t)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	handler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
		current := inFlight.Add(1)
		for {
			observed := maxInFlight.Load()
			if current <= observed || maxInFlight.CompareAndSwap(observed, current) {
				break
			}
		}
		inFlight.Add(-1)
		return nil
	})

	const goroutines = 12
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range goroutines {
		wg.Add(1)
		scope := models.GatewayListenerScopeLoopback
		if i%2 == 0 {
			scope = models.GatewayListenerScopeAll
		}
		go func(scope string) {
			defer wg.Done()
			<-start
			if err := handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: scope}); err != nil {
				t.Errorf("SetGatewayListenerConfig(%q) returned error: %v", scope, err)
			}
		}(scope)
	}
	close(start)
	wg.Wait()

	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent runtime transitions = %d, want 1", got)
	}
	stored, err := manager.Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if got := handler.GetGatewayListenerConfig().Scope; got != stored.GatewayListener.Scope {
		t.Fatalf("in-memory scope %q diverges from persisted scope %q", got, stored.GatewayListener.Scope)
	}
}

// TestSetGatewayListenerConfigRollbackThenSwitchAgain verifies that a failed
// transition followed by a successful one converges: the rollback restores the
// old scope, and the subsequent attempt can still bind and persist normally.
func TestSetGatewayListenerConfigRollbackThenSwitchAgain(t *testing.T) {
	handler, manager := newAdditionalProxyTestHandler(t)
	previous := handler.GetGatewayListenerConfig()
	targetScope := otherListenerScope(previous.Scope)

	var failNextTarget atomic.Bool
	failNextTarget.Store(true)
	var hookSequence []string
	handler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
		hookSequence = append(hookSequence, candidate.Scope)
		if candidate.Scope == targetScope && failNextTarget.Load() {
			return errors.New("target address temporarily unavailable")
		}
		return nil
	})

	// First attempt fails at the bind stage and must leave everything in place.
	if err := handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: targetScope}); err == nil {
		t.Fatal("first SetGatewayListenerConfig() unexpectedly succeeded")
	}
	if got := handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("scope after failed attempt = %#v, want previous %#v", got, previous)
	}

	// Clear the fault; the same scope change must now be fully committable.
	failNextTarget.Store(false)
	if err := handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: targetScope}); err != nil {
		t.Fatalf("retry SetGatewayListenerConfig() returned error: %v", err)
	}
	if got := handler.GetGatewayListenerConfig().Scope; got != targetScope {
		t.Fatalf("in-memory scope after retry = %q, want %q", got, targetScope)
	}
	stored, err := manager.Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if got := stored.GatewayListener.Scope; got != targetScope {
		t.Fatalf("persisted scope after retry = %q, want %q", got, targetScope)
	}
}

// TestSetGatewayListenerConfigPersistFailureThenSwitchAgain covers the
// persistence-failure variant of rollback-then-retry: after the runtime is
// restored, a later attempt against a healthy volume must succeed and converge.
func TestSetGatewayListenerConfigPersistFailureThenSwitchAgain(t *testing.T) {
	healthyPath := filepath.Join(t.TempDir(), "config.json")
	healthyManager := config.NewManager(healthyPath)
	initialCfg, err := healthyManager.Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}

	handler := NewHandler(7996, 7999, unwritableConfigManager(t), initialCfg, filepath.Join(t.TempDir(), "logs"), nil)
	t.Cleanup(handler.gatewayLogManager.Close)
	previous := handler.GetGatewayListenerConfig()
	targetScope := otherListenerScope(previous.Scope)

	var hookSequence []string
	handler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
		hookSequence = append(hookSequence, candidate.Scope)
		return nil
	})

	if err := handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: targetScope}); err == nil {
		t.Fatal("SetGatewayListenerConfig() succeeded against an unwritable config path")
	}
	if got := handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("scope after failed persistence = %#v, want previous %#v", got, previous)
	}
	wantSequence := []string{targetScope, previous.Scope}
	if len(hookSequence) != 2 || hookSequence[0] != wantSequence[0] || hookSequence[1] != wantSequence[1] {
		t.Fatalf("hook sequence = %v, want %v", hookSequence, wantSequence)
	}

	// Repair the durability path and retry: the transaction must now commit and
	// leave memory and disk describing the same serving scope.
	handler.configManager = healthyManager
	if err := handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: targetScope}); err != nil {
		t.Fatalf("retry SetGatewayListenerConfig() returned error: %v", err)
	}
	if got := handler.GetGatewayListenerConfig().Scope; got != targetScope {
		t.Fatalf("in-memory scope after retry = %q, want %q", got, targetScope)
	}
	stored, loadErr := healthyManager.Load()
	if loadErr != nil {
		t.Fatalf("Load() returned error: %v", loadErr)
	}
	if got := stored.GatewayListener.Scope; got != targetScope {
		t.Fatalf("persisted scope after retry = %q, want %q", got, targetScope)
	}
}

// TestSetGatewayListenerConfigRejectsInvalidScopeWithoutHook ensures validation
// happens before any runtime work so a malformed request never touches a socket.
func TestSetGatewayListenerConfigRejectsInvalidScopeWithoutHook(t *testing.T) {
	handler, _ := newAdditionalProxyTestHandler(t)
	previous := handler.GetGatewayListenerConfig()
	hookCalls := 0
	handler.SetGatewayListenerConfigChangeHook(func(models.GatewayListenerConfig) error {
		hookCalls++
		return nil
	})

	err := handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: "public"})
	if err == nil {
		t.Fatal("SetGatewayListenerConfig() accepted an unsupported scope")
	}
	if hookCalls != 0 {
		t.Fatalf("hook calls = %d, want 0 for an invalid scope", hookCalls)
	}
	if got := handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("listener config changed after invalid scope: %#v", got)
	}
}
