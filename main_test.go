package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/gohome/network"
)

// logBuf collects log output so tests can assert on shutdown wording without
// writing log files to the working directory.
type logBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

var testLogs = &logBuf{}

func TestMain(m *testing.M) {
	loggo.Ini(loggo.Config{
		Level:     loggo.LEVEL_INFO,
		Prefix:    "socksservertest",
		MaxDay:    1,
		NoLogFile: true,
		NoPrint:   false,
	})
	loggo.SetPrinter(testLogs)
	m.Run()
}

// startEchoServer starts a simple TCP echo server for testing targets.
func startEchoServer(t *testing.T) (net.Listener, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start echo server: %v", err)
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	return ln, ln.Addr().String()
}

// startTestSocksServer starts socksserver on a random port with the legacy
// per-connection entry point (no shutdown coordination).
func startTestSocksServer(t *testing.T, user, password string) (*net.TCPListener, string) {
	t.Helper()
	addr, err := net.ResolveTCPAddr("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve error: %v", err)
	}
	ln, err := net.ListenTCP("tcp", addr)
	if err != nil {
		t.Fatalf("listen error: %v", err)
	}

	go func() {
		for {
			conn, err := ln.AcceptTCP()
			if err != nil {
				return
			}
			go process(conn, user, password)
		}
	}()

	return ln, ln.Addr().String()
}

// startManagedServer starts a *server-backed listener and returns a stop
// function that closes the listener and runs the graceful shutdown.
func startManagedServer(t *testing.T, user, password string) (*server, *net.TCPListener, string, func()) {
	t.Helper()
	addr, err := net.ResolveTCPAddr("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve error: %v", err)
	}
	ln, err := net.ListenTCP("tcp", addr)
	if err != nil {
		t.Fatalf("listen error: %v", err)
	}

	srv := newServer(user, password)
	done := make(chan struct{})
	go func() {
		srv.Serve(ln)
		close(done)
	}()

	stop := func() {
		_ = ln.Close()
		srv.Shutdown()
		<-done
	}
	return srv, ln, ln.Addr().String(), stop
}

// closedPortAddr returns an address on an already-closed local port.
func closedPortAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen error: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// socksHandshake performs client-side greeting/auth only, leaving the CONNECT
// request for the caller.
func socksHandshake(conn net.Conn, user, password string) error {
	if user != "" || password != "" {
		if _, err := conn.Write([]byte{0x05, 0x01, 0x02}); err != nil {
			return err
		}
		resp := make([]byte, 2)
		if _, err := io.ReadFull(conn, resp); err != nil {
			return err
		}
		if resp[0] != 0x05 || resp[1] != 0x02 {
			return fmt.Errorf("unexpected auth method response: %v", resp)
		}
		buf := []byte{0x01, byte(len(user))}
		buf = append(buf, []byte(user)...)
		buf = append(buf, byte(len(password)))
		buf = append(buf, []byte(password)...)
		if _, err := conn.Write(buf); err != nil {
			return err
		}
		authResp := make([]byte, 2)
		if _, err := io.ReadFull(conn, authResp); err != nil {
			return err
		}
		if authResp[1] != 0x00 {
			return fmt.Errorf("authentication failed: status %d", authResp[1])
		}
		return nil
	}
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return err
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		return fmt.Errorf("unexpected method response: %v", resp)
	}
	return nil
}

// socksConnectRequest writes a SOCKS5 CONNECT request for targetAddr.
func socksConnectRequest(conn net.Conn, targetAddr string) error {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return err
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		return err
	}

	ip := net.ParseIP(host)
	var req []byte
	if ip4 := ip.To4(); ip4 != nil {
		req = []byte{0x05, 0x01, 0x00, network.Socks5AtypIP4}
		req = append(req, ip4...)
	} else {
		req = []byte{0x05, 0x01, 0x00, network.Socks5AtypDomain, byte(len(host))}
		req = append(req, []byte(host)...)
	}
	req = append(req, byte(port>>8), byte(port&0xFF))
	_, err = conn.Write(req)
	return err
}

// readConnectReply reads a SOCKS5 CONNECT reply and returns the REP code.
func readConnectReply(conn net.Conn) (byte, error) {
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return 0, err
	}
	if hdr[0] != 0x05 {
		return 0, fmt.Errorf("unexpected reply version: %d", hdr[0])
	}
	var addrLen int
	switch hdr[3] {
	case network.Socks5AtypIP4:
		addrLen = net.IPv4len
	case network.Socks5AtypIP6:
		addrLen = net.IPv6len
	case network.Socks5AtypDomain:
		var alen [1]byte
		if _, err := io.ReadFull(conn, alen[:]); err != nil {
			return 0, err
		}
		addrLen = int(alen[0])
	default:
		return 0, fmt.Errorf("unexpected reply atyp: %d", hdr[3])
	}
	rest := make([]byte, addrLen+2)
	if _, err := io.ReadFull(conn, rest); err != nil {
		return 0, err
	}
	return hdr[1], nil
}

// socks5ConnectEx is the full client-side flow that returns the REP code and
// the (possibly closed) connection instead of failing on a non-zero REP.
func socks5ConnectEx(proxyAddr, targetAddr, user, password string) (net.Conn, byte, error) {
	conn, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
	if err != nil {
		return nil, 0, err
	}
	if err := socksHandshake(conn, user, password); err != nil {
		conn.Close()
		return nil, 0, err
	}
	if err := socksConnectRequest(conn, targetAddr); err != nil {
		conn.Close()
		return nil, 0, err
	}
	rep, err := readConnectReply(conn)
	if err != nil {
		conn.Close()
		return nil, 0, err
	}
	return conn, rep, nil
}

func socks5Connect(proxyAddr, targetAddr, user, password string) (net.Conn, error) {
	conn, rep, err := socks5ConnectEx(proxyAddr, targetAddr, user, password)
	if err != nil {
		return nil, err
	}
	if rep != socksRepSucceeded {
		conn.Close()
		return nil, fmt.Errorf("connect failed with code %d", rep)
	}
	return conn, nil
}

func TestSocksServerNoAuth(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	proxyLn, proxyAddr := startTestSocksServer(t, "", "")
	defer proxyLn.Close()

	client, err := socks5Connect(proxyAddr, echoAddr, "", "")
	if err != nil {
		t.Fatalf("socks5Connect failed: %v", err)
	}
	defer client.Close()

	msg := []byte("hello modern socksserver")
	if _, err := client.Write(msg); err != nil {
		t.Fatalf("failed to write message: %v", err)
	}

	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("failed to read echoed message: %v", err)
	}

	if !bytes.Equal(buf, msg) {
		t.Fatalf("expected %q, got %q", string(msg), string(buf))
	}
}

func TestSocksServerWithAuthSuccess(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	proxyLn, proxyAddr := startTestSocksServer(t, "alice", "secret123")
	defer proxyLn.Close()

	client, err := socks5Connect(proxyAddr, echoAddr, "alice", "secret123")
	if err != nil {
		t.Fatalf("socks5Connect with auth failed: %v", err)
	}
	defer client.Close()

	msg := []byte("authenticated traffic check")
	if _, err := client.Write(msg); err != nil {
		t.Fatalf("failed to write message: %v", err)
	}

	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("failed to read echoed message: %v", err)
	}

	if !bytes.Equal(buf, msg) {
		t.Fatalf("expected %q, got %q", string(msg), string(buf))
	}
}

func TestSocksServerWithAuthFailure(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	proxyLn, proxyAddr := startTestSocksServer(t, "alice", "secret123")
	defer proxyLn.Close()

	_, err := socks5Connect(proxyAddr, echoAddr, "alice", "wrongpass")
	if err == nil {
		t.Fatal("expected error with wrong password, but succeeded")
	}
}

func TestSocksServerConcurrent(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	proxyLn, proxyAddr := startTestSocksServer(t, "", "")
	defer proxyLn.Close()

	var wg sync.WaitGroup
	concurrentClients := 10

	for i := 0; i < concurrentClients; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			client, err := socks5Connect(proxyAddr, echoAddr, "", "")
			if err != nil {
				t.Errorf("client %d connect failed: %v", id, err)
				return
			}
			defer client.Close()

			msg := []byte(fmt.Sprintf("concurrent message from %d", id))
			if _, err := client.Write(msg); err != nil {
				t.Errorf("client %d write failed: %v", id, err)
				return
			}

			buf := make([]byte, len(msg))
			if _, err := io.ReadFull(client, buf); err != nil {
				t.Errorf("client %d read failed: %v", id, err)
				return
			}

			if !bytes.Equal(buf, msg) {
				t.Errorf("client %d expected %q, got %q", id, string(msg), string(buf))
			}
		}(i)
	}

	wg.Wait()
}

// A2: a refused target must produce a non-zero REP before the close, never a
// success reply followed by a reset.
func TestConnectRefusedGetsFailureReply(t *testing.T) {
	proxyLn, proxyAddr := startTestSocksServer(t, "", "")
	defer proxyLn.Close()

	refused := closedPortAddr(t)

	client, rep, err := socks5ConnectEx(proxyAddr, refused, "", "")
	if err != nil {
		t.Fatalf("connect flow failed: %v", err)
	}
	defer client.Close()

	if rep == socksRepSucceeded {
		t.Fatalf("expected failure REP for refused target, got success")
	}
	if rep != socksRepConnectionRefused {
		t.Logf("refused target mapped to REP=0x%02x (non-zero)", rep)
	}
}

// A1: a reachable target gets REP=0 only after the dial, and data round-trips.
func TestConnectSuccessAfterDial(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	proxyLn, proxyAddr := startTestSocksServer(t, "", "")
	defer proxyLn.Close()

	client, rep, err := socks5ConnectEx(proxyAddr, echoAddr, "", "")
	if err != nil {
		t.Fatalf("connect flow failed: %v", err)
	}
	defer client.Close()
	if rep != socksRepSucceeded {
		t.Fatalf("expected success REP for reachable target, got 0x%02x", rep)
	}

	msg := []byte("reply timing check")
	if _, err := client.Write(msg); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("read echo failed: %v", err)
	}
	if !bytes.Equal(buf, msg) {
		t.Fatalf("echo mismatch: %q", buf)
	}
}

// A3: a dial that cannot connect within the timeout yields a failure REP near
// the timeout, not an indefinite wait.
func TestConnectDialTimeoutGetsFailureReply(t *testing.T) {
	oldTimeout := dialTimeout
	dialTimeout = 700 * time.Millisecond
	defer func() { dialTimeout = oldTimeout }()

	proxyLn, proxyAddr := startTestSocksServer(t, "", "")
	defer proxyLn.Close()

	start := time.Now()
	client, rep, err := socks5ConnectEx(proxyAddr, "10.255.255.1:9999", "", "")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("connect flow failed: %v", err)
	}
	defer client.Close()

	if rep == socksRepSucceeded {
		t.Fatalf("expected failure REP for timed-out dial, got success")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("dial timeout not bounded: waited %v", elapsed)
	}
	t.Logf("timed-out dial produced REP=0x%02x after %v", rep, elapsed)
}

// Handshake failures still close without any success reply.
func TestHandshakeFailureNoSuccessReply(t *testing.T) {
	proxyLn, proxyAddr := startTestSocksServer(t, "", "")
	defer proxyLn.Close()

	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close()

	// Bad SOCKS version in the greeting.
	if _, err := conn.Write([]byte{0x04, 0x01, 0x00}); err != nil {
		t.Fatalf("write greeting failed: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err != nil {
		return // closed without reply is the expected outcome
	}
	t.Fatalf("expected connection close without reply, got byte 0x%02x", buf[0])
}

// A4/A7: shutdown interrupts a connection stuck in handshake within a bounded
// time, sends no success reply, and refuses new connections.
func TestShutdownInterruptsHandshake(t *testing.T) {
	srv, ln, proxyAddr, stop := startManagedServer(t, "", "")
	_ = srv
	defer ln.Close()
	defer stop()

	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close()
	// Send only a partial greeting, then stall.
	if _, err := conn.Write([]byte{0x05}); err != nil {
		t.Fatalf("write partial greeting failed: %v", err)
	}

	time.Sleep(50 * time.Millisecond)

	stopped := make(chan struct{})
	start := time.Now()
	go func() {
		stop()
		close(stopped)
	}()

	select {
	case <-stopped:
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("shutdown took too long: %v", elapsed)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("shutdown did not complete within bound")
	}

	// After shutdown the listener must be gone.
	if _, err := net.DialTimeout("tcp", proxyAddr, time.Second); err == nil {
		t.Fatalf("expected new connection to be refused after shutdown")
	}
}

// A7: a client that is still handshaking at shutdown must not see a success
// reply; it should see an EOF/reset.
func TestShutdownDuringHandshakeNoSuccessReply(t *testing.T) {
	_, ln, proxyAddr, stop := startManagedServer(t, "", "")
	defer ln.Close()

	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close()
	if err := socksHandshake(conn, "", ""); err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	// No CONNECT request yet: connection is parked between handshake and request.

	stopDone := make(chan struct{})
	go func() {
		stop()
		close(stopDone)
	}()

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 1)
	n, readErr := conn.Read(buf)
	if n > 0 {
		t.Fatalf("unexpected reply byte after shutdown: 0x%02x", buf[0])
	}
	if readErr == nil {
		t.Fatal("expected EOF or reset, got nil error")
	}
	if !errors.Is(readErr, io.EOF) {
		var ne net.Error
		if errors.As(readErr, &ne) && ne.Timeout() {
			t.Fatalf("connection was not closed on shutdown: %v", readErr)
		}
	}

	select {
	case <-stopDone:
	case <-time.After(15 * time.Second):
		t.Fatal("shutdown did not complete")
	}
}

// A5: an established relay finishes its current stream when shutdown arrives,
// then the connection closes and both endpoints are released.
func TestShutdownLetsTransferFinish(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	_, ln, proxyAddr, stop := startManagedServer(t, "", "")
	defer ln.Close()

	client, rep, err := socks5ConnectEx(proxyAddr, echoAddr, "", "")
	if err != nil {
		t.Fatalf("connect flow failed: %v", err)
	}
	defer client.Close()
	if rep != socksRepSucceeded {
		t.Fatalf("expected success REP, got 0x%02x", rep)
	}

	msg1 := []byte("before shutdown")
	if _, err := client.Write(msg1); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	buf := make([]byte, len(msg1))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("read failed: %v", err)
	}

	stopDone := make(chan struct{})
	go func() {
		stop()
		close(stopDone)
	}()

	// The current data stream must still be delivered after the signal.
	msg2 := []byte("during graceful drain")
	if _, err := client.Write(msg2); err != nil {
		t.Fatalf("write during shutdown failed: %v", err)
	}
	buf2 := make([]byte, len(msg2))
	if _, err := io.ReadFull(client, buf2); err != nil {
		t.Fatalf("read during shutdown failed: %v", err)
	}
	if !bytes.Equal(buf2, msg2) {
		t.Fatalf("echo mismatch during shutdown: %q", buf2)
	}

	// Closing the client lets the relay end; shutdown then completes promptly.
	_ = client.Close()
	select {
	case <-stopDone:
	case <-time.After(15 * time.Second):
		t.Fatal("shutdown did not complete after drain")
	}
}

// A6: concurrent clients against reachable and refused targets each get the
// reply that matches their own target.
func TestConcurrentMixedTargets(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	proxyLn, proxyAddr := startTestSocksServer(t, "", "")
	defer proxyLn.Close()

	refused := closedPortAddr(t)
	const pairs = 12

	var wg sync.WaitGroup
	for i := 0; i < pairs; i++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			client, rep, err := socks5ConnectEx(proxyAddr, echoAddr, "", "")
			if err != nil {
				t.Errorf("reachable client %d connect failed: %v", id, err)
				return
			}
			defer client.Close()
			if rep != socksRepSucceeded {
				t.Errorf("reachable client %d got REP=0x%02x", id, rep)
				return
			}
			msg := []byte(fmt.Sprintf("ok-%d", id))
			if _, err := client.Write(msg); err != nil {
				t.Errorf("reachable client %d write failed: %v", id, err)
				return
			}
			buf := make([]byte, len(msg))
			if _, err := io.ReadFull(client, buf); err != nil {
				t.Errorf("reachable client %d read failed: %v", id, err)
				return
			}
			if !bytes.Equal(buf, msg) {
				t.Errorf("reachable client %d echo mismatch: %q", id, buf)
			}
		}(i)

		go func(id int) {
			defer wg.Done()
			client, rep, err := socks5ConnectEx(proxyAddr, refused, "", "")
			if err != nil {
				t.Errorf("unreachable client %d connect flow failed: %v", id, err)
				return
			}
			defer client.Close()
			if rep == socksRepSucceeded {
				t.Errorf("unreachable client %d wrongly got success reply", id)
			}
		}(i)
	}
	wg.Wait()
}

// A9: log output distinguishes shutdown-interrupted connections from normal
// ones.
func TestShutdownLogDistinguishesOutcome(t *testing.T) {
	testLogs.mu.Lock()
	testLogs.buf.Reset()
	testLogs.mu.Unlock()

	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	_, ln, proxyAddr, stop := startManagedServer(t, "", "")
	defer ln.Close()

	// One established transfer that closes normally before shutdown.
	client, rep, err := socks5ConnectEx(proxyAddr, echoAddr, "", "")
	if err != nil {
		t.Fatalf("connect flow failed: %v", err)
	}
	if rep != socksRepSucceeded {
		t.Fatalf("expected success REP, got 0x%02x", rep)
	}
	msg := []byte("normal close")
	if _, err := client.Write(msg); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("read failed: %v", err)
	}
	_ = client.Close()

	// A parked handshake connection that shutdown must interrupt.
	stalled, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer stalled.Close()
	if err := socksHandshake(stalled, "", ""); err != nil {
		t.Fatalf("handshake failed: %v", err)
	}

	// Give the normal close time to be logged before shutdown.
	time.Sleep(100 * time.Millisecond)
	stop()

	logs := testLogs.String()
	if !strings.Contains(logs, "closed: normal") {
		t.Fatalf("logs do not record a normal close:\n%s", logs)
	}
	if !strings.Contains(logs, "shutdown interrupted") && !strings.Contains(logs, "interrupting handshake") {
		t.Fatalf("logs do not record a shutdown-interrupted connection:\n%s", logs)
	}
}

// A7: a connection still dialing when shutdown arrives must be cancelled
// promptly, get no success reply, and be logged as shutdown-interrupted.
func TestShutdownInterruptsDial(t *testing.T) {
	// Redirect dials to something that blocks until its context is cancelled.
	oldDial := dialTarget
	dialEntered := make(chan struct{}, 1)
	dialTarget = func(ctx context.Context, addr string) (net.Conn, error) {
		select {
		case dialEntered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer func() { dialTarget = oldDial }()

	oldGrace := shutdownGrace
	shutdownGrace = 500 * time.Millisecond
	defer func() { shutdownGrace = oldGrace }()

	_, ln, proxyAddr, stop := startManagedServer(t, "", "")
	defer ln.Close()

	client, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer client.Close()
	if err := socksHandshake(client, "", ""); err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	if err := socksConnectRequest(client, "203.0.113.9:9"); err != nil {
		t.Fatalf("write connect request failed: %v", err)
	}

	select {
	case <-dialEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("dial was not entered")
	}

	start := time.Now()
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()

	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	hdr := make([]byte, 4)
	n, readErr := io.ReadFull(client, hdr)
	if n > 0 && readErr == nil && hdr[1] == socksRepSucceeded {
		t.Fatalf("dial interrupted by shutdown wrongly got a success reply")
	}
	if readErr != nil {
		var ne net.Error
		if errors.As(readErr, &ne) && ne.Timeout() {
			t.Fatalf("dial connection was not closed by shutdown within bound: %v", readErr)
		}
	}

	select {
	case <-stopped:
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("shutdown after dial cancellation took too long: %v", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not complete")
	}
}
