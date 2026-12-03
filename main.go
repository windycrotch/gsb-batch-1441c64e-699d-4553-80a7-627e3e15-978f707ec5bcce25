package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/esrrhs/gohome/common"
	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/gohome/network"
)

var (
	version   = "0.3"
	buildDate = "unknown"
)

// dialTimeout is the upper bound for connecting to the requested target.
var dialTimeout = 10 * time.Second

// shutdownGrace is how long already-established transfers may keep running
// after a shutdown request, so their in-flight data stream can finish. It is
// kept below Windows' console-close grace period so the process can still exit
// on its own after a CTRL_CLOSE/SIGTERM.
var shutdownGrace = 3 * time.Second

// shutdownForceTimeout bounds how long we wait for connections to unwind after
// their sockets have been forcibly closed.
var shutdownForceTimeout = time.Second

// replyWriteTimeout bounds a SOCKS5 reply write so a client that stopped
// reading cannot stall shutdown or connection cleanup.
const replyWriteTimeout = time.Second

// SOCKS5 REP codes (RFC 1928 §6).
const (
	socksRepSucceeded          = 0x00
	socksRepGeneralFailure     = 0x01
	socksRepNetworkUnreachable = 0x03
	socksRepHostUnreachable    = 0x04
	socksRepConnectionRefused  = 0x05
	socksRepTTLExpired         = 0x06
)

// dialTarget opens the TCP connection to the requested target. It is a
// variable so tests can substitute a dial that blocks until it is cancelled.
var dialTarget = func(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

// connPhase tracks where a client connection is in its lifecycle. The phase
// determines how shutdown interrupts it.
type connPhase int

const (
	phaseHandshake connPhase = iota // greet / authenticate / parse request
	phaseDial                       // dialing the target
	phaseTransfer                   // relaying data in both directions
)

func (p connPhase) String() string {
	switch p {
	case phaseHandshake:
		return "handshake"
	case phaseDial:
		return "dial"
	case phaseTransfer:
		return "transfer"
	default:
		return "unknown"
	}
}

// connEntry is the server's handle on one live client connection.
type connEntry struct {
	id          uint64
	client      *net.TCPConn
	mu          sync.Mutex
	phase       connPhase
	target      *net.TCPConn
	cancel      context.CancelFunc
	interrupted string // non-empty once shutdown has interrupted this connection
}

// markInterrupted records why the connection is being torn down by shutdown.
// It reports whether this call was the first to set the reason.
func (e *connEntry) markInterrupted(reason string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.markInterruptedLocked(reason)
}

// markInterruptedLocked is markInterrupted for callers already holding e.mu.
func (e *connEntry) markInterruptedLocked(reason string) bool {
	if e.interrupted != "" {
		return false
	}
	e.interrupted = reason
	return true
}

func (e *connEntry) interruptedReason() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.interrupted
}

// server owns all client connections and their lifecycle.
type server struct {
	user     string
	password string

	mu      sync.Mutex
	conns   map[*connEntry]struct{}
	closing bool
	seq     uint64
	wg      sync.WaitGroup
}

func newServer(user, password string) *server {
	return &server{
		user:     user,
		password: password,
		conns:    make(map[*connEntry]struct{}),
	}
}

// Serve accepts connections until the listener is closed.
func (s *server) Serve(ln *net.TCPListener) {
	for {
		conn, err := ln.AcceptTCP()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				loggo.Info("listener closed, exiting accept loop")
				return
			}
			loggo.Info("Error accept tcp %s", err)
			continue
		}

		e, ok := s.track(conn)
		if !ok {
			loggo.Info("shutdown in progress, rejecting new connection from %s", conn.RemoteAddr())
			_ = conn.Close()
			continue
		}
		go func() {
			defer s.wg.Done()
			s.handle(e)
		}()
	}
}

// track registers a freshly accepted connection, unless shutdown has begun.
func (s *server) track(conn *net.TCPConn) (*connEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, false
	}
	s.seq++
	e := &connEntry{id: s.seq, client: conn, phase: phaseHandshake}
	s.conns[e] = struct{}{}
	s.wg.Add(1)
	return e, true
}

func (s *server) untrack(e *connEntry) {
	s.mu.Lock()
	delete(s.conns, e)
	s.mu.Unlock()
}

func (s *server) handle(e *connEntry) {
	defer s.untrack(e)
	defer common.CrashLog()

	conn := e.client
	clientAddr := conn.RemoteAddr().String()

	// Phase 1: greet/authenticate the client and parse its CONNECT request.
	// Failures here still close the connection directly, without any reply.
	if err := network.Sock5HandshakeBy(conn, s.user, s.password); err != nil {
		loggo.Info("conn#%d socks handshake failed from %s: %s", e.id, clientAddr, err)
		_ = conn.Close()
		s.logClose(e, clientAddr, "", "handshake failed")
		return
	}
	_, targetAddr, err := network.Sock5GetRequest(conn)
	if err != nil {
		loggo.Info("conn#%d socks request failed from %s: %s", e.id, clientAddr, err)
		_ = conn.Close()
		s.logClose(e, clientAddr, "", "request parse failed")
		return
	}

	// Phase 2: dial the target. The client must not hear "succeeded" until
	// this dial has actually connected.
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	if e.interrupted != "" {
		reason := e.interrupted
		e.mu.Unlock()
		cancel()
		_ = conn.Close()
		s.logClose(e, clientAddr, targetAddr, reason)
		return
	}
	e.phase = phaseDial
	e.cancel = cancel
	e.mu.Unlock()

	loggo.Info("conn#%d accept new sock5 conn: %s from %s", e.id, targetAddr, clientAddr)

	rawTarget, dialErr := dialTarget(ctx, targetAddr)
	cancel()
	e.mu.Lock()
	e.cancel = nil
	e.mu.Unlock()

	if dialErr != nil {
		rep := dialFailureReply(dialErr)
		_ = conn.SetWriteDeadline(time.Now().Add(replyWriteTimeout))
		if werr := network.Sock5SendConnectReply(conn, rep, ""); werr != nil {
			loggo.Info("conn#%d send failure reply to %s failed: %s", e.id, clientAddr, werr)
		}
		_ = conn.Close()

		reason := "dial failed"
		if r := e.interruptedReason(); r != "" {
			reason = r
		}
		loggo.Info("conn#%d dial target %s failed: %s, replied REP=0x%02x", e.id, targetAddr, dialErr, rep)
		s.logClose(e, clientAddr, targetAddr, reason)
		return
	}

	targetconn, ok := rawTarget.(*net.TCPConn)
	if !ok {
		_ = rawTarget.Close()
		_ = conn.SetWriteDeadline(time.Now().Add(replyWriteTimeout))
		_ = network.Sock5SendConnectReply(conn, socksRepGeneralFailure, "")
		_ = conn.Close()
		loggo.Error("conn#%d dial target %s returned non-TCP connection %T", e.id, targetAddr, rawTarget)
		s.logClose(e, clientAddr, targetAddr, "dial failed")
		return
	}

	e.mu.Lock()
	if e.interrupted != "" {
		reason := e.interrupted
		e.mu.Unlock()
		_ = targetconn.Close()
		_ = conn.SetWriteDeadline(time.Now().Add(replyWriteTimeout))
		_ = network.Sock5SendConnectReply(conn, socksRepGeneralFailure, "")
		_ = conn.Close()
		loggo.Info("conn#%d target %s reached but connection cancelled: %s", e.id, targetAddr, reason)
		s.logClose(e, clientAddr, targetAddr, reason)
		return
	}
	e.phase = phaseTransfer
	e.target = targetconn
	e.mu.Unlock()

	// Advertise success only now that the target TCP connection exists.
	// Include the target-side local address as the BND.ADDR/BND.PORT.
	_ = conn.SetWriteDeadline(time.Now().Add(replyWriteTimeout))
	if err := network.Sock5SendConnectReply(conn, socksRepSucceeded, targetconn.LocalAddr().String()); err != nil {
		loggo.Info("conn#%d send connection confirmation to %s failed: %s", e.id, clientAddr, err)
		_ = conn.SetWriteDeadline(time.Time{})
		_ = targetconn.Close()
		_ = conn.Close()
		s.logClose(e, clientAddr, targetAddr, "reply failed")
		return
	}
	_ = conn.SetWriteDeadline(time.Time{})

	loggo.Info("conn#%d client accept new direct local tcp ok %s -> %s", e.id, clientAddr, targetAddr)

	// Phase 3: relay both directions, then release both sockets.
	reason := s.relay(e, conn, targetconn, clientAddr, targetAddr)
	e.mu.Lock()
	e.target = nil
	e.mu.Unlock()
	_ = targetconn.Close()
	_ = conn.Close()
	s.logClose(e, clientAddr, targetAddr, reason)
}

func (s *server) logClose(e *connEntry, clientAddr, targetAddr, reason string) {
	// A shutdown interruption always wins: the close log must make it
	// unmistakable which connections were cut short by shutdown and which
	// ended on their own.
	if r := e.interruptedReason(); r != "" {
		reason = r
	}
	dst := targetAddr
	if dst == "" {
		dst = "-"
	}
	if strings.HasPrefix(reason, "interrupted by shutdown") {
		loggo.Info("conn#%d client %s -> %s closed: shutdown interrupted (%s)", e.id, clientAddr, dst, reason)
		return
	}
	loggo.Info("conn#%d client %s -> %s closed: normal (%s)", e.id, clientAddr, dst, reason)
}

// relay copies data in both directions and waits for both copy goroutines to
// exit before closing the connections, so no goroutine or socket is left
// behind. It returns a human-readable reason for the close.
func (s *server) relay(e *connEntry, client, target *net.TCPConn, clientAddr, targetAddr string) string {
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	record := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		record(copyDirection(target, client, clientAddr, targetAddr))
	}()
	go func() {
		defer wg.Done()
		record(copyDirection(client, target, targetAddr, clientAddr))
	}()

	// Both copy loops must be gone before we release the sockets.
	wg.Wait()
	_ = target.Close()
	_ = client.Close()

	if reason := e.interruptedReason(); reason != "" {
		return reason
	}
	if firstErr != nil {
		return "transfer error: " + firstErr.Error()
	}
	return "normal"
}

// copyDirection copies one direction of a relay. On clean EOF it shuts down the
// write half of the destination so the peer sees EOF and can finish its own
// direction. On error it closes both sockets to unblock the opposite copy.
func copyDirection(dst, src *net.TCPConn, srcAddr, dstAddr string) error {
	defer common.CrashLog()

	loggo.Info("client begin transfer from %s -> %s", srcAddr, dstAddr)
	n, err := io.Copy(dst, src)
	if err == nil {
		_ = dst.CloseWrite()
	} else {
		_ = dst.Close()
		_ = src.Close()
	}
	loggo.Info("client end transfer from %s -> %s bytes=%d err=%v", srcAddr, dstAddr, n, err)
	return err
}

// Shutdown stops accepting (the listener is closed by the caller), interrupts
// handshakes and in-flight dials immediately, lets established transfers finish
// within shutdownGrace, and force-closes whatever remains.
func (s *server) Shutdown() {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.closing = true
	entries := make([]*connEntry, 0, len(s.conns))
	for e := range s.conns {
		entries = append(entries, e)
	}
	s.mu.Unlock()

	loggo.Info("shutdown: stopping with %d active connection(s)", len(entries))

	// Interrupt handshakes and dials right away; they have no useful work left.
	// The phase read and the interruption mark happen under the same per-conn
	// lock the handler takes when it advances phases, so a connection is
	// interrupted exactly when shutdown saw it in handshake/dial, never after
	// it legitimately entered transfer.
	for _, e := range entries {
		var (
			client *net.TCPConn
			cancel context.CancelFunc
		)
		e.mu.Lock()
		switch e.phase {
		case phaseHandshake:
			if e.markInterruptedLocked("interrupted by shutdown during handshake") {
				loggo.Info("conn#%d shutdown: interrupting handshake for %s", e.id, e.client.RemoteAddr())
			}
			client = e.client
		case phaseDial:
			if e.markInterruptedLocked("interrupted by shutdown during dial") {
				loggo.Info("conn#%d shutdown: cancelling dial for %s", e.id, e.client.RemoteAddr())
			}
			cancel = e.cancel
		}
		e.mu.Unlock()

		if client != nil {
			// Unblock a read stuck in greeting / auth / request parsing, and
			// fail any reply write still pending so teardown stays bounded.
			now := time.Now()
			_ = client.SetReadDeadline(now)
			_ = client.SetWriteDeadline(now)
		}
		if cancel != nil {
			cancel()
		}
	}

	// Give transfers a bounded window to finish their current stream.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		loggo.Info("shutdown: all connections finished")
		return
	case <-time.After(shutdownGrace):
	}

	// Force-close whatever is left, then give the goroutines a moment to unwind.
	s.mu.Lock()
	left := make([]*connEntry, 0, len(s.conns))
	for e := range s.conns {
		left = append(left, e)
	}
	s.mu.Unlock()

	for _, e := range left {
		e.mu.Lock()
		phase := e.phase
		client := e.client
		target := e.target
		e.mu.Unlock()

		reason := fmt.Sprintf("interrupted by shutdown during %s", phase)
		e.markInterrupted(reason)
		loggo.Info("conn#%d shutdown: force-closing connection (%s)", e.id, reason)
		_ = client.Close()
		if target != nil {
			_ = target.Close()
		}
	}
	if len(left) > 0 {
		loggo.Info("shutdown: force-closed %d connection(s)", len(left))
	}

	select {
	case <-done:
	case <-time.After(shutdownForceTimeout):
		loggo.Warn("shutdown: connections still winding down after force timeout")
	}
}

// dialFailureReply maps a dial error to the most specific SOCKS5 REP code.
func dialFailureReply(err error) byte {
	if err == nil {
		return socksRepGeneralFailure
	}
	msg := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, syscall.ECONNREFUSED), strings.Contains(msg, "refused"):
		return socksRepConnectionRefused
	case errors.Is(err, syscall.EHOSTUNREACH),
		strings.Contains(msg, "host unreachable"),
		strings.Contains(msg, "no route to host"):
		return socksRepHostUnreachable
	case errors.Is(err, syscall.ENETUNREACH),
		strings.Contains(msg, "network unreachable"),
		strings.Contains(msg, "network is unreachable"):
		return socksRepNetworkUnreachable
	case errors.Is(err, context.DeadlineExceeded),
		strings.Contains(msg, "i/o timeout"),
		strings.Contains(msg, "timed out"):
		return socksRepHostUnreachable
	}
	return socksRepGeneralFailure
}

// process handles a single client connection through the same lifecycle as the
// managed server, but without shutdown coordination. It is kept as a standalone
// entry point for direct use/tests.
func process(conn *net.TCPConn, user string, password string) {
	s := newServer(user, password)
	e := &connEntry{id: 1, client: conn, phase: phaseHandshake}
	s.handle(e)
}

func main() {
	defer common.CrashLog()

	listen := flag.String("l", "", "listen addr")
	nolog := flag.Int("nolog", 0, "write log file")
	noprint := flag.Int("noprint", 0, "print stdout")
	loglevel := flag.String("loglevel", "info", "log level")
	user := flag.String("u", "", "username")
	password := flag.String("p", "", "password")
	showVersion := flag.Bool("v", false, "show version")

	flag.Parse()

	if *showVersion {
		fmt.Printf("socksserver %s (built %s)\n", version, buildDate)
		return
	}

	if *listen == "" {
		flag.Usage()
		return
	}

	level := loggo.LEVEL_INFO
	if loggo.NameToLevel(*loglevel) >= 0 {
		level = loggo.NameToLevel(*loglevel)
	}
	loggo.Ini(loggo.Config{
		Level:     level,
		Prefix:    "socksserver",
		MaxDay:    3,
		NoLogFile: *nolog > 0,
		NoPrint:   *noprint > 0,
	})
	loggo.Info("socksserver %s starting...", version)

	tcpaddr, err := net.ResolveTCPAddr("tcp", *listen)
	if err != nil {
		loggo.Error("listen fail %s", err)
		return
	}

	tcplistenConn, err := net.ListenTCP("tcp", tcpaddr)
	if err != nil {
		loggo.Error("Error listening for tcp packets: %s", err)
		return
	}
	loggo.Info("listen ok %s", tcpaddr.String())

	srv := newServer(*user, *password)

	var stopOnce sync.Once
	stopped := make(chan struct{})
	stop := func(reason string) {
		stopOnce.Do(func() {
			loggo.Info("%s, shutting down...", reason)
			_ = tcplistenConn.Close() // stop accepting new connections
			srv.Shutdown()
			close(stopped)
		})
	}

	// Graceful shutdown on SIGINT / SIGTERM.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	serveDone := make(chan struct{})
	go func() {
		srv.Serve(tcplistenConn)
		close(serveDone)
	}()

	select {
	case sig := <-sigChan:
		stop(fmt.Sprintf("received signal %s", sig))
	case <-serveDone:
		stop("accept loop stopped")
	}

	<-serveDone
	<-stopped
	loggo.Info("socksserver stopped")
}
