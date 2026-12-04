package admin

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"go-reauth-proxy/pkg/grpc/pb"
	"go-reauth-proxy/pkg/models"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

var errSimulatedListenerBind = errors.New("simulated listener bind failure")

// TestGatewayControlListenerConfigConcurrentSetsSerialize exercises the RPC
// boundary under a burst of concurrent scope changes. The underlying handler
// serializes the transitions, so every request must succeed and the final
// served scope must equal the requested value without any lost updates.
func TestGatewayControlListenerConfigConcurrentSetsSerialize(t *testing.T) {
	server := newGatewayControlTestServer(t, "secret")
	ctx := authTestContext()

	previous, err := server.GetGatewayListenerConfig(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetGatewayListenerConfig() returned error: %v", err)
	}
	target := models.GatewayListenerScopeLoopback
	if previous.GetScope() == target {
		target = models.GatewayListenerScopeAll
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	server.admin.ProxyHandler.SetGatewayListenerConfigChangeHook(func(candidate models.GatewayListenerConfig) error {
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

	const goroutines = 20
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	start := make(chan struct{})
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := server.SetGatewayListenerConfig(ctx, &pb.GatewayListenerConfig{Scope: target})
			errs <- err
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
	got, err := server.GetGatewayListenerConfig(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetGatewayListenerConfig() returned error: %v", err)
	}
	if got.GetScope() != target {
		t.Fatalf("final RPC scope = %q, want %q", got.GetScope(), target)
	}
}

// TestGatewayControlListenerConfigConcurrentOpposingScopesConverge fires both
// valid scopes concurrently. Serialization must make every call succeed while
// the final served scope is always one of the two supported values.
func TestGatewayControlListenerConfigConcurrentOpposingScopesConverge(t *testing.T) {
	server := newGatewayControlTestServer(t, "secret")
	ctx := authTestContext()

	const goroutines = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	statuses := make(chan codes.Code, goroutines)
	for i := range goroutines {
		wg.Add(1)
		scope := models.GatewayListenerScopeLoopback
		if i%2 == 0 {
			scope = models.GatewayListenerScopeAll
		}
		go func(scope string) {
			defer wg.Done()
			<-start
			_, err := server.SetGatewayListenerConfig(ctx, &pb.GatewayListenerConfig{Scope: scope})
			statuses <- status.Code(err)
		}(scope)
	}
	close(start)
	wg.Wait()
	close(statuses)
	for code := range statuses {
		if code != codes.OK {
			t.Fatalf("opposing scope change status = %v, want OK", code)
		}
	}

	got, err := server.GetGatewayListenerConfig(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetGatewayListenerConfig() returned error: %v", err)
	}
	if got.GetScope() != models.GatewayListenerScopeLoopback && got.GetScope() != models.GatewayListenerScopeAll {
		t.Fatalf("final scope = %q is not a supported listener scope", got.GetScope())
	}
}

// TestGatewayControlListenerConfigRollbackThenRetry verifies end-to-end via the
// gRPC surface that a runtime rejection does not poison later attempts: the
// failed call returns Internal, the old scope survives, and a later healthy
// attempt commits.
func TestGatewayControlListenerConfigRollbackThenRetry(t *testing.T) {
	server := newGatewayControlTestServer(t, "secret")
	ctx := authTestContext()
	previous, err := server.GetGatewayListenerConfig(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetGatewayListenerConfig() returned error: %v", err)
	}
	target := models.GatewayListenerScopeLoopback
	if previous.GetScope() == target {
		target = models.GatewayListenerScopeAll
	}

	var reject atomic.Bool
	reject.Store(true)
	server.admin.ProxyHandler.SetGatewayListenerConfigChangeHook(func(models.GatewayListenerConfig) error {
		if reject.Load() {
			return errSimulatedListenerBind
		}
		return nil
	})

	if _, err := server.SetGatewayListenerConfig(ctx, &pb.GatewayListenerConfig{Scope: target}); status.Code(err) != codes.Internal {
		t.Fatalf("rejected change status = %v, want Internal", status.Code(err))
	}
	got, err := server.GetGatewayListenerConfig(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetGatewayListenerConfig() returned error: %v", err)
	}
	if got.GetScope() != previous.GetScope() {
		t.Fatalf("scope after rejection = %q, want previous %q", got.GetScope(), previous.GetScope())
	}

	reject.Store(false)
	set, err := server.SetGatewayListenerConfig(ctx, &pb.GatewayListenerConfig{Scope: target})
	if err != nil || set.GetScope() != target {
		t.Fatalf("retry SetGatewayListenerConfig() = %#v, %v", set, err)
	}
	got, err = server.GetGatewayListenerConfig(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetGatewayListenerConfig() returned error: %v", err)
	}
	if got.GetScope() != target {
		t.Fatalf("scope after retry = %q, want %q", got.GetScope(), target)
	}
}
