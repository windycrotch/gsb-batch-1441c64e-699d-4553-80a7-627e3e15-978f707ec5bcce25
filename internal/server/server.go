package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kernelshard/expose/internal/pool"
	"github.com/kernelshard/expose/internal/server/protocol"
)

// Server manages the self-hosted tunnel server.
// holds the state of the server and handles incoming connections.
type Server struct {
	domain            string
	controlPort       int           // port for client connections
	publicPort        int           // port for public http connections
	token             string        // auth token required for tunnel registry(optional)
	controlTimeout    time.Duration // after this duration of no client activity, connection is closed
	handshakeTimeout  time.Duration
	maxHandshakeBytes int
	retentionPeriod   time.Duration // grace window a subdomain is retained after its control connection drops
	sessions          *sessionRegistry
	reapers           sync.WaitGroup // tracks background retention/reaper goroutines
	stopOnce          sync.Once
	stopCh            chan struct{} // closed by Stop so reapers exit immediately on shutdown
	controlListener   net.Listener
	publicListener    net.Listener
	ready             chan struct{}
}

const (
	defaultDataConnBuffer   = 10
	defaultControlTimeout   = 60 * time.Second // after this duration of no client activity, connection is closed
	defaultHandshakeTimeout = 5 * time.Second
	maxHandshakeBytes       = 4 * 1024 // 4kb max handshake
)

// NewServer creates a new server.
func NewServer(domain string, controlPort, publicPort int) *Server {
	return &Server{
		domain:            domain, // e.g. localtunnel.me
		controlPort:       controlPort,
		publicPort:        publicPort,
		controlTimeout:    defaultControlTimeout,
		handshakeTimeout:  defaultHandshakeTimeout,
		maxHandshakeBytes: maxHandshakeBytes,
		retentionPeriod:   defaultSessionRetention,
		sessions:          newSessionRegistry(),
		stopCh:            make(chan struct{}),
		ready:             make(chan struct{}), // Used by Listeners to signal readiness.
	}
}

func (s *Server) WithToken(token string) *Server {
	s.token = strings.TrimSpace(token)
	return s
}

// WithRetentionPeriod configures how long a subdomain stays in the retained
// state after its control connection disconnects, before being fully released.
// Non-positive values are ignored so the default retention window is kept.
func (s *Server) WithRetentionPeriod(d time.Duration) *Server {
	if d > 0 {
		s.retentionPeriod = d
	}
	return s
}

// startControlPlane accepts incoming client connections (registrations and data sockets)
// and dispatches each to handleControlConnection in a separate goroutine.
func (s *Server) startControlPlane() error {
	fmt.Printf("Control plane listening on %s\n", s.controlListener.Addr().String())

	for {
		conn, err := s.controlListener.Accept()
		if err != nil {
			if s.isClosed(err) {
				return nil // Graceful shutdown
			}
			return err
		}
		go s.handleControlConnection(conn)
	}
}

// startPublicServer listens for incoming public http connections from clients.
func (s *Server) startPublicServer() error {
	fmt.Printf("Public server listening on %s\n", s.publicListener.Addr().String())

	// Use Go HTTP server
	return http.Serve(s.publicListener, s)
}

// isClosed checks if the error is due to listener being closed.
func (s *Server) isClosed(err error) bool {
	return errors.Is(err, net.ErrClosed)
}

func generateSessionSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func errSubdomainInUse(subdomain string) error {
	return fmt.Errorf("subdomain '%s' is already in use", subdomain)
}

// registerSubdomain reserves a custom or random subdomain for a new client.
//
// If the subdomain is currently inside its retention window, the request is
// treated as a lease takeover: the previous session is terminated (all of its
// queued data connections are closed) and the new client starts with an empty
// buffer. An active subdomain, or a retained one that cannot be replaced, still
// produces an "already in use" error.
func (s *Server) registerSubdomain(conn net.Conn, requested string) (string, string, error) {
	secret, err := generateSessionSecret()
	if err != nil {
		return "", "", err
	}

	subdomain := strings.ToLower(strings.TrimSpace(requested))
	if subdomain != "" {
		if err := ValidateSubdomain(subdomain); err != nil {
			return "", "", err
		}

		session := newSession(conn, subdomain, secret, defaultDataConnBuffer)
		if err := s.storeSession(subdomain, session); err != nil {
			return "", "", err
		}
		return subdomain, secret, nil
	}

	// generate random subdomain, retry 5 times in case of collision

	for range 5 {
		sub, err := GenerateReadableSubdomain()
		if err != nil {
			return "", "", err
		}
		session := newSession(conn, sub, secret, defaultDataConnBuffer)
		if err := s.storeSession(sub, session); err != nil {
			if strings.Contains(err.Error(), "already in use") {
				continue // collision with an active or retained lease, retry
			}
			return "", "", err
		}
		return sub, secret, nil
	}

	return "", "", fmt.Errorf("failed to generate unique subdomain")
}

// storeSession inserts a new active session into the registry. When the
// subdomain lease is held by a retained session, the lease is taken over: the
// old session is terminated immediately and its reaper is cancelled. An active
// lease holder rejects the registration.
func (s *Server) storeSession(subdomain string, session *ClientConnection) error {
	previous, err := s.sessions.takeoverRetained(subdomain, session)
	if err != nil {
		return err
	}
	if previous != nil {
		previous.terminate()
	}
	return nil
}

// retainSession moves a disconnected control connection's session into the
// retention window and starts a background reaper that fully releases it once
// the window elapses. A takeover or server shutdown cancels the wait early.
func (s *Server) retainSession(subdomain string, session *ClientConnection) {
	// Register the reaper before flipping the state so Stop can never observe
	// a retained session whose goroutine is not tracked yet.
	s.reapers.Add(1)
	if !session.markRetained() {
		s.reapers.Done()
		return
	}

	go func() {
		defer s.reapers.Done()

		timer := time.NewTimer(s.retentionPeriod)
		defer timer.Stop()

		select {
		case <-timer.C:
			// Retention elapsed with no takeover: release the lease and close
			// every queued data connection left behind by the dead client.
			s.sessions.delete(subdomain, session)
			session.terminate()
		case <-session.Done():
			// A takeover (or shutdown) already terminated this session.
		case <-s.stopCh:
			// Shutdown: stopCh is closed and terminateAll handles cleanup.
		}
	}()
}

// handleControlConnection processes an incoming client socket.
// It handles two distinct connection types:
//  1. Data connection (TypeData): stores the socket in the tenant's dataConns buffer
//     for proxying incoming public HTTP visitors.
//  2. Control connection (default): registers the subdomain, replies with the public URL,
//     and stays open to monitor client lifecycle and detect disconnects.
func (s *Server) handleControlConnection(conn net.Conn) {
	// 1. Read the handshake request
	_ = conn.SetReadDeadline(time.Now().Add(s.handshakeTimeout))
	limitedReader := io.LimitReader(conn, int64(s.maxHandshakeBytes))
	var req protocol.TunnelRequest
	if err := json.NewDecoder(limitedReader).Decode(&req); err != nil {
		conn.Close()
		return
	}

	// reset the read deadline
	_ = conn.SetReadDeadline(time.Time{})

	// Phase 1: Data socket - park in tenant's buffer and exit
	if req.Type == protocol.TypeData {
		session, ok := s.sessions.Load(req.Subdomain)
		if !ok {
			conn.Close() // Subdomain not registered, reject
			return
		}

		// Verify that this data socket holds the secret for his tunnel
		if subtle.ConstantTimeCompare([]byte(req.SessionSecret), []byte(session.sessionSecret)) != 1 {
			conn.Close() // Invalid session secret
			return
		}

		// Retained/released sessions must never accept new data sockets: stale
		// clients reconnecting with an old secret get their sockets dropped.
		if !session.parkDataConnection(conn) {
			conn.Close()
			return
		}
		return
	}

	if s.token != "" {
		matchedVal := subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.token))
		if matchedVal != 1 {
			errUnauthorizedResp := protocol.TunnelResponse{Error: protocol.ErrUnauthorized}
			_ = json.NewEncoder(conn).Encode(&errUnauthorizedResp)
			conn.Close()
			return
		}
	}

	// Phase 2: Control socket - register new tunnel
	subdomain, sessionSecret, err := s.registerSubdomain(conn, req.Subdomain)
	if err != nil {
		_ = json.NewEncoder(conn).Encode(protocol.TunnelResponse{Error: err.Error()})
		conn.Close()
		return
	}

	session, ok := s.sessions.Load(subdomain)
	if !ok {
		// Should never happen: registerSubdomain just stored it. Fail closed.
		conn.Close()
		return
	}

	// 4. Send Response
	publicURL := fmt.Sprintf("http://%s.%s:%d", subdomain, s.domain, s.publicPort)
	resp := protocol.TunnelResponse{
		Subdomain:      subdomain,
		PublicURL:      publicURL,
		SessionSecret:  sessionSecret,
		MaxConnections: defaultDataConnBuffer,
	}
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		// The client never received its lease: roll the registration back so
		// the subdomain does not get stuck (and never enters retention).
		s.sessions.delete(subdomain, session)
		session.terminate()
		conn.Close()
		return
	}

	buf := make([]byte, 1024)

	// keeping connection alive to detect disconnects
	// for other cases like ping we try to read again to check
	// that the connection is still alive
	for {
		_ = conn.SetReadDeadline(time.Now().Add(s.controlTimeout))
		_, err = conn.Read(buf)
		if err != nil {
			break
		}
	}

	conn.Close()

	// Control connection is gone: enter the retention window instead of
	// deleting the lease immediately, so queued data connections stay isolated
	// from any re-registration until a takeover or the lease expires.
	s.retainSession(subdomain, session)
}

// Start runs the server. It blocks until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {

	// 1. Bind the control listener
	ctrlAddr := fmt.Sprintf(":%d", s.controlPort)
	ctrlLn, err := net.Listen("tcp", ctrlAddr)
	if err != nil {
		return fmt.Errorf("failed to bind control server to port %d: %w", s.controlPort, err)
	}
	s.controlListener = ctrlLn

	// 2. Bind public listener
	pubAddr := fmt.Sprintf(":%d", s.publicPort)
	pubLn, err := net.Listen("tcp", pubAddr)

	if err != nil {
		s.controlListener.Close()
		return fmt.Errorf("failed to bind public server to port %d: %w", s.publicPort, err)
	}
	s.publicListener = pubLn

	// 3. Signal ready
	close(s.ready)

	// 4. Setup error channel to catch startup/runtime errors
	errChan := make(chan error, 2)

	// start control plane
	go func() {

		if err := s.startControlPlane(); err != nil {
			errChan <- err
		}
	}()

	// start public server
	go func() {
		if err := s.startPublicServer(); err != nil {
			errChan <- err
		}
	}()

	// Wait for either error or ctx to be done
	select {
	case err := <-errChan:
		_ = s.Stop()
		return err
	case <-ctx.Done():
		return s.Stop()
	}
}

// ServeHTTP enables the http package to serve the tunnels. It is called by the http.Serve
// and is responsible for forwarding the request to the client connection.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Grab the first available data connection
	subdomain := extractSubdomain(r.Host, s.domain)
	if err := ValidateSubdomain(subdomain); err != nil {
		http.Error(w, "Invalid subdomain", http.StatusBadRequest)
		return
	}

	session, ok := s.sessions.Load(subdomain)
	if !ok {
		http.Error(w, "502 Bad Gateway", http.StatusBadGateway)
		return
	}

	// A retained session no longer serves public traffic. Fail immediately with
	// an explicit gateway error instead of waiting on sockets owned by a dead
	// control connection.
	if !session.isActive() {
		http.Error(w, "502 Bad Gateway", http.StatusBadGateway)
		return
	}

	var dataConn net.Conn

	select {
	case dataConn = <-session.dataConns:
		// got one
	case <-session.Retained():
		// The control connection dropped while we waited: do not touch the
		// stale session's sockets.
		http.Error(w, "502 Bad Gateway", http.StatusBadGateway)
		return
	case <-time.After(5 * time.Second):
		http.Error(w, "504 Gateway Timeout", http.StatusGatewayTimeout)
		return
	case <-r.Context().Done():
		return
	}

	// Re-check under the race window: a dequeued socket must never be used if
	// the session transitioned to retention while the select was resolving.
	if !session.isActive() {
		_ = dataConn.Close()
		http.Error(w, "502 Bad Gateway", http.StatusBadGateway)
		return
	}

	defer dataConn.Close()

	// Hijack the underlying TCP connection from net/http.
	//
	// Normally, net/http owns the connection lifecycle and expects us
	// to write an HTTP response using ResponseWriter.
	//
	// By calling Hijack(), we are telling net/http:
	// "Stop managing the connection. Give me the raw TCP socket.
	//  I will handle all reads/writes manually from now on."
	//
	// After this call:
	// - We are no longer in HTTP abstraction land.
	// - We must handle the raw TCP stream ourselves.
	// - net/http will NOT send headers or manage keep-alive.
	//
	// Hijack only works for HTTP/1.x.
	// It does NOT work for HTTP/2.
	hj, ok := w.(http.Hijacker)
	if !ok {
		// we will send internal error to client with code and hide the details
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Hijack returns:
	// 1) The raw TCP connection
	// 2) The buffered reader/writer (we don't use it)
	// 3) The error
	//
	// We immediately forward the request to the client connection
	visitorConn, _, err := hj.Hijack()
	if err != nil {
		return
	}

	defer visitorConn.Close()

	// Write the incoming HTTP request to the tunnel client
	//
	// r.Write() serializes the request back in to HTTP format:
	// METHOD /path HTTP/1.1
	// Headers: ...
	// Body: ...
	//
	// r.Write(dataConn) sends the request to the tunnel client
	// - This re-encodes the parsed request into bytes.
	// - If this fails, the tunnel client will not receive anything.
	// - At this point we are manually forwarding HTTP as raw bytes.
	if err := r.Write(dataConn); err != nil {
		return
	}

	// Stream bidirectionally between the visitor and the laptop tunnel.
	// When either side disconnects, closing the socket immediately unblocks
	// the other routine so neither goroutine or socket hangs open.
	var wg sync.WaitGroup

	wg.Go(func() {
		// Response: Laptop (tunnel) -> Public Visitor
		_, _ = pool.Copy(visitorConn, dataConn)
		_ = visitorConn.Close() // when laptop response finishes, close visitor socket to signal EOF
	})

	wg.Go(func() {
		// Request: Public Visitor -> Laptop (tunnel)
		_, _ = pool.Copy(dataConn, visitorConn)
		_ = dataConn.Close() // when visitor request finishes (or disconnects), close laptop socket to unblock
	})

	wg.Wait()
}

// extractSubdomain parses the tenant subdomain from the incoming HTTP Host header.
// It returns an empty string if the host is invalid, an IP, or not a subdomain of baseDomain.
func extractSubdomain(host, baseDomain string) string {
	host = strings.ToLower(host)
	baseDomain = strings.ToLower(baseDomain)
	if baseDomain == "" {
		return ""
	}

	// when a request doesn't have a port, we strip it if present.
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	// A raw IP is not a domain name and cannot have subdomains
	if net.ParseIP(host) != nil {
		return ""
	}

	suffix := "." + baseDomain // e.g. ".example.com"
	if strings.HasSuffix(host, suffix) {
		return strings.TrimSuffix(host, suffix)
	}

	return ""
}

// Ready returns a channel that is closed when the server is ready.
func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

// Stop gracefully shuts down the server. It closes the listeners, terminates
// every active and retained session (including all queued data connections and
// control sockets) and waits for background retention reapers to exit, so no
// goroutine or socket outlives the server.
func (s *Server) Stop() error {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		if s.controlListener != nil {
			s.controlListener.Close()
		}
		if s.publicListener != nil {
			s.publicListener.Close()
		}
		// Release all sessions and close their sockets. Reapers blocked on the
		// retention timer observe stopCh (or session.Done) and return.
		s.sessions.terminateAll()
	})

	s.reapers.Wait()
	return nil
}

// ControlAddr returns the address of the control plane.
func (s *Server) ControlAddr() string {
	if s.controlListener == nil {
		return ""
	}
	return s.controlListener.Addr().String()
}

// SetControlTimeout sets the read deadline for the control connection.
func (s *Server) SetControlTimeout(d time.Duration) {
	s.controlTimeout = d
}

// SetHandshakeTimeout sets the handshake timeout.
func (s *Server) SetHandshakeTimeout(d time.Duration) {
	s.handshakeTimeout = d
}

// SetRetentionPeriod configures the retention window applied after a control
// connection disconnects. Non-positive values keep the current setting.
func (s *Server) SetRetentionPeriod(d time.Duration) {
	if d > 0 {
		s.retentionPeriod = d
	}
}
