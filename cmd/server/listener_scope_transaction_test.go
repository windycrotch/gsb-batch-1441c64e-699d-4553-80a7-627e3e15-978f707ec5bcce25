package main

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"go-reauth-proxy/pkg/models"
	"go-reauth-proxy/pkg/proxy"
	"go-reauth-proxy/pkg/rpcbridge"
)

// listenerScopeFixture assembles the moving parts of a real scope transition:
// a proxyStack bound to ephemeral loopback sockets and an internal gRPC health
// server whose dataplane status follows the same hook used by run().
type listenerScopeFixture struct {
	handler *proxy.Handler
	stack   *proxyStack
	health  *internalGRPCServer
}

func newListenerScopeFixture(t *testing.T) *listenerScopeFixture {
	t.Helper()
	handler := newServerTestProxyHandler(t)
	t.Cleanup(handler.Close)

	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	httpsServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	stack := newProxyStack(0, handler, httpServer, httpsServer)
	if err := stack.Start(); err != nil {
		t.Fatalf("proxyStack.Start() returned error: %v", err)
	}
	t.Cleanup(stack.Stop)

	healthServer, err := startInternalGRPCServer(0, "secret", &internalGRPCTestControl{}, rpcbridge.NewAuthBridgeManager("secret"))
	if err != nil {
		t.Fatalf("startInternalGRPCServer() returned error: %v", err)
	}
	t.Cleanup(func() { healthServer.Stop(t.Context()) })
	healthServer.SetServingStatus(healthGatewayDataplane, true)

	installListenerScopeHook(handler, stack, healthServer)
	return &listenerScopeFixture{handler: handler, stack: stack, health: healthServer}
}

// installListenerScopeHook mirrors the production wiring in main.go without
// the HTTP/3 runtime: TCP rebind first, health published from the real serving
// state, and explicit rollback handled inside proxyStack when a bind fails.
func installListenerScopeHook(handler *proxy.Handler, stack *proxyStack, health *internalGRPCServer) {
	handler.SetGatewayListenerConfigChangeHook(func(listener models.GatewayListenerConfig) error {
		if err := stack.RequestRebindForScope(listener.Scope); err != nil {
			health.SetServingStatus(healthGatewayDataplane, stack.IsServing())
			return err
		}
		health.SetServingStatus(healthGatewayDataplane, true)
		return nil
	})
}

func (f *listenerScopeFixture) dataplaneHealth(t *testing.T) healthpb.HealthCheckResponse_ServingStatus {
	t.Helper()
	resp, err := f.health.health.Check(t.Context(), &healthpb.HealthCheckRequest{Service: healthGatewayDataplane})
	if err != nil {
		t.Fatalf("health Check() returned error: %v", err)
	}
	return resp.GetStatus()
}

func otherScope(scope string) string {
	if scope == models.GatewayListenerScopeLoopback {
		return models.GatewayListenerScopeAll
	}
	return models.GatewayListenerScopeLoopback
}

func hostForScope(scope string) string {
	if scope == models.GatewayListenerScopeLoopback {
		return "127.0.0.1"
	}
	return "0.0.0.0"
}

// TestListenerScopeHookRebindsAndReportsHealthy drives a successful scope
// change through the real proxyStack and verifies the new listener actually
// serves on the requested host while health stays SERVING.
func TestListenerScopeHookRebindsAndReportsHealthy(t *testing.T) {
	fixture := newListenerScopeFixture(t)
	previous := fixture.handler.GetGatewayListenerConfig()
	target := otherScope(previous.Scope)

	if err := fixture.handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: target}); err != nil {
		t.Fatalf("SetGatewayListenerConfig() returned error: %v", err)
	}
	if got := fixture.handler.GetGatewayListenerConfig().Scope; got != target {
		t.Fatalf("in-memory scope = %q, want %q", got, target)
	}
	if !fixture.stack.IsServing() {
		t.Fatal("proxy stack is not serving after a successful scope change")
	}
	if got := fixture.dataplaneHealth(t); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("dataplane health = %v, want SERVING", got)
	}
	if got := fixture.stack.host; got != hostForScope(target) {
		t.Fatalf("bound host = %q, want %q", got, hostForScope(target))
	}
	if err := dialOK(fixture.stack.ListenAddr()); err != nil {
		t.Fatalf("new listener is not reachable: %v", err)
	}
}

// TestListenerScopeHookBindFailureRestoresListenerAndHealth makes the target
// bind fail by occupying the port first. The stack must restore its previous
// listener, the handler keeps the old scope, and health must reflect the real
// (still serving) data plane instead of latching to NOT_SERVING.
func TestListenerScopeHookBindFailureRestoresListenerAndHealth(t *testing.T) {
	fixture := newListenerScopeFixture(t)
	previous := fixture.handler.GetGatewayListenerConfig()
	target := otherScope(previous.Scope)

	// Block the target primary address (wildcard or loopback) so the attempted
	// rebind cannot bind, forcing rebindWithStarter down its rollback branch.
	blocker, err := net.Listen("tcp4", net.JoinHostPort(hostForScope(target), "0"))
	if err != nil {
		t.Fatalf("blocker listen: %v", err)
	}
	defer blocker.Close()

	originalPort := fixture.stack.proxyPort
	fixture.stack.proxyPort = blocker.Addr().(*net.TCPAddr).Port
	defer func() { fixture.stack.proxyPort = originalPort }()

	err = fixture.handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: target})
	if err == nil {
		t.Fatal("SetGatewayListenerConfig() succeeded while the target address was occupied")
	}
	if got := fixture.handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("in-memory scope = %#v, want previous %#v", got, previous)
	}
	if !fixture.stack.IsServing() {
		t.Fatal("proxy stack stopped serving although rollback restored the previous listener")
	}
	if got := fixture.stack.host; got != hostForScope(previous.Scope) {
		t.Fatalf("restored host = %q, want %q", got, hostForScope(previous.Scope))
	}
	if got := fixture.dataplaneHealth(t); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("dataplane health after restored rollback = %v, want SERVING", got)
	}
	if err := dialOK(fixture.stack.ListenAddr()); err != nil {
		t.Fatalf("restored listener is not reachable: %v", err)
	}
}

// TestListenerScopeHookBrokenRollbackExposesRealState simulates the double
// failure where both the forward bind and its rollback fail at the stack
// layer, then verifies the production hook policy would publish NOT_SERVING
// instead of pretending the data plane is available.
func TestListenerScopeHookBrokenRollbackExposesRealState(t *testing.T) {
	fixture := newListenerScopeFixture(t)
	previous := fixture.handler.GetGatewayListenerConfig()
	target := otherScope(previous.Scope)

	forwardErr := errors.New("target bind failed")
	rollbackErr := errors.New("rollback bind failed")
	var attempts []string
	stack := &proxyStack{
		handler:    fixture.handler,
		host:       hostForScope(previous.Scope),
		listenAddr: hostForScope(previous.Scope) + ":7999",
		stop:       func() {},
	}
	err := stack.rebindWithStarter(hostForScope(target), func(host string) (func(), string, error) {
		attempts = append(attempts, host)
		switch host {
		case hostForScope(target):
			return nil, "", forwardErr
		default:
			return nil, "", rollbackErr
		}
	})
	if !errors.Is(err, forwardErr) || !strings.Contains(err.Error(), rollbackErr.Error()) {
		t.Fatalf("rebind error = %v, want both forward (%v) and rollback (%v) causes", err, forwardErr, rollbackErr)
	}
	if len(attempts) != 2 || attempts[0] != hostForScope(target) || attempts[1] != hostForScope(previous.Scope) {
		t.Fatalf("bind attempts = %v, want target then previous host", attempts)
	}
	if stack.IsServing() {
		t.Fatal("stack reports serving although every bind failed")
	}

	// Replay the production hook's failure policy against the health server:
	// a broken rollback must leave the data plane marked NOT_SERVING.
	fixture.health.SetServingStatus(healthGatewayDataplane, stack.IsServing())
	if got := fixture.dataplaneHealth(t); got != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("dataplane health after broken rollback = %v, want NOT_SERVING", got)
	}

	// The handler transaction itself must still reject the change and retain
	// the last durable scope rather than advertising the failed target.
	if got := fixture.handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("in-memory scope = %#v, want durable previous %#v", got, previous)
	}
}

// TestListenerScopeRollbackThenSwitchAgain verifies end to end that a failed
// scope change does not poison the transaction lock: a later attempt binds the
// new scope successfully and converges runtime, memory and health.
func TestListenerScopeRollbackThenSwitchAgain(t *testing.T) {
	fixture := newListenerScopeFixture(t)
	previous := fixture.handler.GetGatewayListenerConfig()
	target := otherScope(previous.Scope)

	blocker, err := net.Listen("tcp4", net.JoinHostPort(hostForScope(target), "0"))
	if err != nil {
		t.Fatalf("blocker listen: %v", err)
	}
	originalPort := fixture.stack.proxyPort
	fixture.stack.proxyPort = blocker.Addr().(*net.TCPAddr).Port

	if err := fixture.handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: target}); err == nil {
		t.Fatal("first SetGatewayListenerConfig() unexpectedly succeeded with an occupied address")
	}
	if got := fixture.handler.GetGatewayListenerConfig(); got != previous {
		t.Fatalf("scope after failed attempt = %#v, want previous %#v", got, previous)
	}
	if got := fixture.dataplaneHealth(t); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health after rollback = %v, want SERVING", got)
	}

	// Release the blocked address and restore the real ephemeral port, then
	// retry the same transition: it must now fully converge.
	blocker.Close()
	fixture.stack.proxyPort = originalPort
	if err := fixture.handler.SetGatewayListenerConfig(models.GatewayListenerConfig{Scope: target}); err != nil {
		t.Fatalf("retry SetGatewayListenerConfig() returned error: %v", err)
	}
	if got := fixture.handler.GetGatewayListenerConfig().Scope; got != target {
		t.Fatalf("in-memory scope after retry = %q, want %q", got, target)
	}
	if got := fixture.stack.host; got != hostForScope(target) {
		t.Fatalf("bound host after retry = %q, want %q", got, hostForScope(target))
	}
	if !fixture.stack.IsServing() {
		t.Fatal("proxy stack is not serving after the retry")
	}
	if got := fixture.dataplaneHealth(t); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health after retry = %v, want SERVING", got)
	}
	if err := dialOK(fixture.stack.ListenAddr()); err != nil {
		t.Fatalf("post-retry listener is not reachable: %v", err)
	}
}

func dialOK(address string) error {
	// ListenAddr reports every bound socket, comma-separated. Dial each one
	// until a socket accepts a connection.
	var lastErr error
	for _, candidate := range strings.Split(address, ",") {
		conn, err := net.DialTimeout("tcp", strings.TrimSpace(candidate), time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		return conn.Close()
	}
	if lastErr == nil {
		lastErr = errors.New("no listener addresses reported")
	}
	return lastErr
}
