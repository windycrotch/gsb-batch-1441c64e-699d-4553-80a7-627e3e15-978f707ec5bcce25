package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"go-reauth-proxy/pkg/models"
	"go-reauth-proxy/pkg/proxy"
	"go-reauth-proxy/pkg/rpcbridge"
)

// stubHTTP3Applier records requested hosts and fails on demand.
type stubHTTP3Applier struct {
	hosts     []string
	failHosts map[string]error
}

func (s *stubHTTP3Applier) ApplyHost(_ models.GatewayHttp3Config, host string, _ bool) error {
	s.hosts = append(s.hosts, host)
	if err, ok := s.failHosts[host]; ok {
		return err
	}
	return nil
}

func newHookTestStack(t *testing.T) (*proxyStack, *proxy.Handler, *internalGRPCServer) {
	t.Helper()
	handler := newServerTestProxyHandler(t)
	t.Cleanup(handler.Close)
	stack := newProxyStack(0, handler, &http.Server{}, &http.Server{})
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
	return stack, handler, healthServer
}

func hookHealth(t *testing.T, health *internalGRPCServer) healthpb.HealthCheckResponse_ServingStatus {
	t.Helper()
	resp, err := health.health.Check(t.Context(), &healthpb.HealthCheckRequest{Service: healthGatewayDataplane})
	if err != nil {
		t.Fatalf("health Check() returned error: %v", err)
	}
	return resp.GetStatus()
}

// TestGatewayListenerScopeHookHTTP3FailureRollsBackTCPAndHealth drives the
// branch where the TCP rebind succeeds but the HTTP/3 apply fails. The TCP
// listener must return to the previous scope and health must stay SERVING
// because the rollback restored a live data plane.
func TestGatewayListenerScopeHookHTTP3FailureRollsBackTCPAndHealth(t *testing.T) {
	stack, handler, healthServer := newHookTestStack(t)
	previous := handler.GetGatewayListenerConfig()
	target := otherScope(previous.Scope)
	previousHost := stack.host

	applier := &stubHTTP3Applier{failHosts: map[string]error{
		hostForScope(target): errors.New("udp socket unavailable"),
	}}
	hook := buildGatewayListenerScopeHook(handler, stack, applier, healthServer)

	err := hook(models.GatewayListenerConfig{Scope: target})
	if err == nil || !strings.Contains(err.Error(), "apply HTTP/3") {
		t.Fatalf("hook error = %v, want an HTTP/3 apply failure", err)
	}
	// HTTP/3 was attempted exactly once for the candidate host.
	if len(applier.hosts) != 1 || applier.hosts[0] != hostForScope(target) {
		t.Fatalf("HTTP/3 apply hosts = %v, want [%s]", applier.hosts, hostForScope(target))
	}
	// TCP listener was restored to the previous scope.
	if got := stack.host; got != previousHost {
		t.Fatalf("stack host after rollback = %q, want previous %q", got, previousHost)
	}
	if !stack.IsServing() {
		t.Fatal("stack is not serving after the TCP rollback")
	}
	if got := hookHealth(t, healthServer); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("dataplane health = %v, want SERVING after restored rollback", got)
	}
}

// newManualHookStack builds a proxyStack whose rebind loop is driven by an
// injectable starter, so individual bind/rollback failures can be scripted
// deterministically without fighting real socket ownership. The stack starts
// already serving on the handler's current scope, giving failed transitions a
// previous listener to restore. The seed bind always succeeds; only rebinds
// requested through the stack invoke starter.
func newManualHookStack(t *testing.T, handler *proxy.Handler, starter proxyServerStarter) *proxyStack {
	t.Helper()
	stack := &proxyStack{
		proxyPort:   0,
		handler:     handler,
		httpServer:  &http.Server{},
		httpsServer: &http.Server{},
		rebindCh:    make(chan proxyRebindRequest),
		done:        make(chan struct{}),
	}
	initialHost := stack.desiredHost()
	stack.host = initialHost
	stack.listenAddr = initialHost + ":7999"
	stack.stop = func() {}
	go func() {
		for {
			select {
			case request := <-stack.rebindCh:
				request.result <- stack.rebindWithStarter(request.host, starter)
			case <-stack.done:
				return
			}
		}
	}()
	t.Cleanup(stack.Stop)
	return stack
}

// TestGatewayListenerScopeHookHTTP3FailureAndBrokenRollbackReportsDown covers
// the double failure: HTTP/3 cannot start and the TCP rollback also fails.
// Health must report NOT_SERVING and both causes must surface in the error.
func TestGatewayListenerScopeHookHTTP3FailureAndBrokenRollbackReportsDown(t *testing.T) {
	handler := newServerTestProxyHandler(t)
	t.Cleanup(handler.Close)
	previous := handler.GetGatewayListenerConfig()
	target := otherScope(previous.Scope)

	rollbackErr := errors.New("rollback socket unavailable")
	// Script the starter by transition phase rather than host name: the first
	// invocation is the forward bind (must succeed so the hook reaches HTTP/3),
	// the second is the explicit post-HTTP/3 rollback (must fail). Any internal
	// rollback inside rebindWithStarter would instead be paired with a failed
	// forward bind and never occurs in this scenario.
	var bindPhase int
	starter := func(host string) (func(), string, error) {
		bindPhase++
		if bindPhase == 1 {
			return func() {}, host + ":7999", nil
		}
		return nil, "", rollbackErr
	}
	stack := newManualHookStack(t, handler, starter)

	healthServer, err := startInternalGRPCServer(0, "secret", &internalGRPCTestControl{}, rpcbridge.NewAuthBridgeManager("secret"))
	if err != nil {
		t.Fatalf("startInternalGRPCServer() returned error: %v", err)
	}
	t.Cleanup(func() { healthServer.Stop(t.Context()) })
	healthServer.SetServingStatus(healthGatewayDataplane, true)

	applier := &stubHTTP3Applier{failHosts: map[string]error{
		stack.desiredHostForScope(target): errors.New("udp socket unavailable"),
	}}
	hook := buildGatewayListenerScopeHook(handler, stack, applier, healthServer)

	err = hook(models.GatewayListenerConfig{Scope: target})
	if err == nil {
		t.Fatal("hook succeeded despite HTTP/3 and TCP rollback failures")
	}
	if !strings.Contains(err.Error(), "apply HTTP/3") || !strings.Contains(err.Error(), "restore previous listener") {
		t.Fatalf("hook error %q must mention both HTTP/3 and rollback failure", err.Error())
	}
	if stack.IsServing() {
		t.Fatal("stack reports serving although both binds failed")
	}
	if got := hookHealth(t, healthServer); got != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("dataplane health = %v, want NOT_SERVING after broken rollback", got)
	}
}

// TestGatewayListenerScopeHookSuccessMarksHealthy verifies the all-green path
// through the extracted hook: TCP rebind, HTTP/3 apply and health all converge
// on the candidate scope.
func TestGatewayListenerScopeHookSuccessMarksHealthy(t *testing.T) {
	stack, handler, healthServer := newHookTestStack(t)
	previous := handler.GetGatewayListenerConfig()
	target := otherScope(previous.Scope)

	applier := &stubHTTP3Applier{}
	hook := buildGatewayListenerScopeHook(handler, stack, applier, healthServer)

	if err := hook(models.GatewayListenerConfig{Scope: target}); err != nil {
		t.Fatalf("hook returned error: %v", err)
	}
	if len(applier.hosts) != 1 || applier.hosts[0] != hostForScope(target) {
		t.Fatalf("HTTP/3 apply hosts = %v, want [%s]", applier.hosts, hostForScope(target))
	}
	if got := stack.host; got != hostForScope(target) {
		t.Fatalf("stack host = %q, want %q", got, hostForScope(target))
	}
	if got := hookHealth(t, healthServer); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("dataplane health = %v, want SERVING", got)
	}
}

// TestGatewayListenerScopeHookTCPBindFailureKeepsHealthAlignedWithStack verifies
// that a failed TCP bind (with internal stack rollback) publishes whatever the
// stack is actually serving rather than a blanket unhealthy flag.
func TestGatewayListenerScopeHookTCPBindFailureKeepsHealthAlignedWithStack(t *testing.T) {
	handler := newServerTestProxyHandler(t)
	t.Cleanup(handler.Close)
	previous := handler.GetGatewayListenerConfig()
	target := otherScope(previous.Scope)

	forwardErr := errors.New("target address in use")
	previousHost := ""
	starter := func(host string) (func(), string, error) {
		if previousHost == "" {
			// First rebind call is the forward bind for the candidate scope.
			previousHost = host
			return nil, "", forwardErr
		}
		// Every subsequent call is the internal rollback onto the prior host.
		return func() {}, host + ":7999", nil
	}
	stack := newManualHookStack(t, handler, starter)

	healthServer, err := startInternalGRPCServer(0, "secret", &internalGRPCTestControl{}, rpcbridge.NewAuthBridgeManager("secret"))
	if err != nil {
		t.Fatalf("startInternalGRPCServer() returned error: %v", err)
	}
	t.Cleanup(func() { healthServer.Stop(t.Context()) })
	healthServer.SetServingStatus(healthGatewayDataplane, true)

	applier := &stubHTTP3Applier{}
	hook := buildGatewayListenerScopeHook(handler, stack, applier, healthServer)

	if err := hook(models.GatewayListenerConfig{Scope: target}); !errors.Is(err, forwardErr) {
		t.Fatalf("hook error = %v, want wrapped %v", err, forwardErr)
	}
	// HTTP/3 must never be reached when the TCP bind fails.
	if len(applier.hosts) != 0 {
		t.Fatalf("HTTP/3 apply hosts = %v, want none after TCP bind failure", applier.hosts)
	}
	// The stack internally restored the previous listener, so it still serves.
	if !stack.IsServing() {
		t.Fatal("stack stopped serving although the previous listener was restored")
	}
	if got, want := stack.host, stack.desiredHostForScope(previous.Scope); got != want {
		t.Fatalf("restored host = %q, want %q", got, want)
	}
	if got := hookHealth(t, healthServer); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("dataplane health = %v, want SERVING matching the restored stack", got)
	}
}
