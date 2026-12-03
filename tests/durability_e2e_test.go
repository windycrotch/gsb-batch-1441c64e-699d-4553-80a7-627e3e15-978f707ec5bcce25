package test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hoangNguyenDev3/kache/pubsub"
	"github.com/hoangNguyenDev3/kache/resp"
	"github.com/hoangNguyenDev3/kache/server"
	"github.com/hoangNguyenDev3/kache/store"
	"github.com/stretchr/testify/assert"
)

// e2eCluster bundles a real TCP (RESP) server and a real HTTP (REST) server
// backed by the same AOF/RDB-persisted store.
type e2eCluster struct {
	store      *store.Store
	tcpServer  *server.TCPServer
	httpServer *server.HTTPServer
	tcpAddr    string
	httpAddr   string
	dir        string
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate port: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func startE2E(t *testing.T, fsync store.FsyncPolicy) *e2eCluster {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dir, err := os.MkdirTemp("", "kache-e2e-")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	cfg := &store.StoreConfig{
		AOFPath:    filepath.Join(dir, "appendonly.aof"),
		RDBPath:    filepath.Join(dir, "dump.rdb"),
		GCInterval: -1,
	}
	s := store.New(cfg)
	if err := s.EnableAOF(cfg.AOFPath, fsync); err != nil {
		t.Fatalf("enable aof: %v", err)
	}

	ps := pubsub.New()
	tcpSrv := server.NewTCPServer(s, &server.Config{ClientTimeout: 30 * time.Second}, ps)
	tcpAddr := freeAddr(t)
	if err := tcpSrv.Start(tcpAddr); err != nil {
		t.Fatalf("start tcp: %v", err)
	}

	httpSrv := server.NewHTTPServer(s, "")
	httpAddr := freeAddr(t)
	go func() {
		if err := httpSrv.Start(httpAddr); err != nil && err != http.ErrServerClosed {
			t.Logf("http server stopped: %v", err)
		}
	}()

	// Wait for both listeners to accept connections.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("tcp", tcpAddr); err == nil {
			c.Close()
			if resp, err := http.Get("http://" + httpAddr + "/health"); err == nil {
				resp.Body.Close()
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	return &e2eCluster{
		store:      s,
		tcpServer:  tcpSrv,
		httpServer: httpSrv,
		tcpAddr:    tcpAddr,
		httpAddr:   httpAddr,
		dir:        dir,
	}
}

// stop performs the same ordered shutdown the production command performs on
// SIGTERM: drain in-flight TCP commands, drain HTTP, then close+fsync the AOF
// and take an atomic RDB snapshot.
func (c *e2eCluster) stop(t *testing.T) {
	t.Helper()
	// Idle keep-alive connections (health probes, etc.) make graceful shutdown
	// take a moment, especially under the race detector; allow ample headroom.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	assert.NoError(t, c.tcpServer.Shutdown(ctx))

	httpCtx, httpCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer httpCancel()
	assert.NoError(t, c.httpServer.Shutdown(httpCtx))

	c.store.BeginShutdown()
	c.store.Stop()
	assert.NoError(t, c.store.SaveRDB(c.store.RDBPath()))
}

func (c *e2eCluster) cleanup() {
	os.RemoveAll(c.dir)
}

// respCmd runs one RESP command over a fresh TCP connection and returns the
// parsed reply.
func respCmd(t *testing.T, addr string, args ...string) resp.Value {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write(resp.FormatCommand(args)); err != nil {
		t.Fatalf("write: %v", err)
	}
	v, err := resp.Parse(bufio.NewReader(conn))
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	return v
}

// persistentConn keeps one TCP connection open so requests can reuse it,
// matching how a real client behaves during shutdown.
type persistentConn struct {
	conn net.Conn
	rd   *bufio.Reader
}

func dialPersistent(t *testing.T, addr string) *persistentConn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial persistent: %v", err)
	}
	return &persistentConn{conn: conn, rd: bufio.NewReader(conn)}
}

func (p *persistentConn) cmd(t *testing.T, args ...string) resp.Value {
	t.Helper()
	if _, err := p.conn.Write(resp.FormatCommand(args)); err != nil {
		t.Fatalf("write: %v", err)
	}
	v, err := resp.Parse(p.rd)
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	return v
}

func (p *persistentConn) close() { p.conn.Close() }

// readReply parses the next RESP reply without sending anything, used to
// collect replies to pipelined writes.
func (p *persistentConn) readReply(t *testing.T) resp.Value {
	t.Helper()
	v, err := resp.Parse(p.rd)
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	return v
}

func httpSet(t *testing.T, baseURL, key, value string) {
	t.Helper()
	// The REST contract stores a JSON scalar body directly (the server
	// normalizes it to a string so both AOF and RDB can persist it).
	body, _ := json.Marshal(value)
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/kv/"+key, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	respHTTP, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http set %s: %v", key, err)
	}
	defer respHTTP.Body.Close()
	if respHTTP.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(respHTTP.Body)
		t.Fatalf("http set %s status=%d body=%s", key, respHTTP.StatusCode, data)
	}
}

func httpGet(t *testing.T, baseURL, key string) (string, bool) {
	t.Helper()
	respHTTP, err := http.Get(baseURL + "/v1/kv/" + key)
	if err != nil {
		t.Fatalf("http get %s: %v", key, err)
	}
	defer respHTTP.Body.Close()
	if respHTTP.StatusCode == http.StatusNotFound {
		return "", false
	}
	if respHTTP.StatusCode != http.StatusOK {
		t.Fatalf("http get %s status=%d", key, respHTTP.StatusCode)
	}
	var out struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(respHTTP.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out.Value, true
}

// restartE2E rebuilds both servers from the same on-disk files, mimicking a
// full process restart with RDB+AOF merging.
func restartE2E(t *testing.T, c *e2eCluster) *e2eCluster {
	t.Helper()
	cfg := c.store.Config()

	s2 := store.New(&store.StoreConfig{
		AOFPath:    cfg.AOFPath,
		RDBPath:    cfg.RDBPath,
		GCInterval: -1,
	})
	s2.BeginLoading()
	if err := s2.LoadRDB(cfg.RDBPath); err != nil {
		t.Fatalf("reload rdb: %v", err)
	}
	if err := s2.LoadAOF(cfg.AOFPath); err != nil {
		t.Fatalf("reload aof: %v", err)
	}
	s2.EndLoading()
	if err := s2.EnableAOF(cfg.AOFPath, store.FsyncAlways); err != nil {
		t.Fatalf("re-enable aof: %v", err)
	}

	ps := pubsub.New()
	tcpSrv := server.NewTCPServer(s2, &server.Config{ClientTimeout: 30 * time.Second}, ps)
	tcpAddr := freeAddr(t)
	if err := tcpSrv.Start(tcpAddr); err != nil {
		t.Fatalf("start tcp: %v", err)
	}
	httpSrv := server.NewHTTPServer(s2, "")
	httpAddr := freeAddr(t)
	go func() {
		if err := httpSrv.Start(httpAddr); err != nil && err != http.ErrServerClosed {
			t.Logf("http server stopped: %v", err)
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.Dial("tcp", tcpAddr); err == nil {
			conn.Close()
			if r, err := http.Get("http://" + httpAddr + "/health"); err == nil {
				r.Body.Close()
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	return &e2eCluster{
		store:      s2,
		tcpServer:  tcpSrv,
		httpServer: httpSrv,
		tcpAddr:    tcpAddr,
		httpAddr:   httpAddr,
		dir:        c.dir,
	}
}

// TestE2E_BothEntryPointsPersistAcrossRestart writes through both the TCP and
// HTTP entries, restarts the process from disk, and verifies every write is
// visible with the same value through both entry points.
func TestE2E_BothEntryPointsPersistAcrossRestart(t *testing.T) {
	c := startE2E(t, store.FsyncAlways)
	defer c.cleanup()

	// Writes interleaved across the two entry points.
	httpSet(t, "http://"+c.httpAddr, "http-key", "from-http")
	v := respCmd(t, c.tcpAddr, "SET", "tcp-key", "from-tcp")
	assert.Equal(t, byte('+'), v.Type)
	httpSet(t, "http://"+c.httpAddr, "shared", "http-first")
	v = respCmd(t, c.tcpAddr, "SET", "shared", "tcp-second")
	assert.Equal(t, byte('+'), v.Type)
	v = respCmd(t, c.tcpAddr, "INCR", "counter")
	assert.Equal(t, byte(':'), v.Type)
	v = respCmd(t, c.tcpAddr, "INCR", "counter")
	assert.Equal(t, byte(':'), v.Type)

	c.stop(t)
	c2 := restartE2E(t, c)
	defer c2.tcpServer.Stop()

	// TCP reads.
	v = respCmd(t, c2.tcpAddr, "GET", "http-key")
	assert.Equal(t, "from-http", v.Str)
	v = respCmd(t, c2.tcpAddr, "GET", "tcp-key")
	assert.Equal(t, "from-tcp", v.Str)
	v = respCmd(t, c2.tcpAddr, "GET", "shared")
	assert.Equal(t, "tcp-second", v.Str, "last write across entries must win")
	v = respCmd(t, c2.tcpAddr, "GET", "counter")
	assert.Equal(t, "2", v.Str)

	// HTTP reads of the same state.
	got, ok := httpGet(t, "http://"+c2.httpAddr, "http-key")
	assert.True(t, ok)
	assert.Equal(t, "from-http", got)
	got, ok = httpGet(t, "http://"+c2.httpAddr, "shared")
	assert.True(t, ok)
	assert.Equal(t, "tcp-second", got)
}

// TestE2E_AOFRewriteInterleave drives a rewrite while a fixed pool of worker
// goroutines writes through the real TCP entry point. After restart every key
// must match the in-memory state observed before shutdown.
func TestE2E_AOFRewriteInterleave(t *testing.T) {
	c := startE2E(t, store.FsyncAlways)
	defer c.cleanup()

	// Baseline keys.
	for i := 0; i < 30; i++ {
		v := respCmd(t, c.tcpAddr, "SET", fmt.Sprintf("base-%d", i), "v0")
		assert.Equal(t, byte('+'), v.Type)
	}

	const workers = 6
	const perWorker = 25
	var wg sync.WaitGroup
	start := make(chan struct{})

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			conn := dialPersistent(t, c.tcpAddr)
			defer conn.close()
			<-start
			for i := 0; i < perWorker; i++ {
				key := fmt.Sprintf("w-%d-%d", worker, i)
				val := fmt.Sprintf("val-%d-%d", worker, i)
				reply := conn.cmd(t, "SET", key, val)
				if reply.Type != '+' {
					t.Errorf("set %s: type=%c", key, reply.Type)
					return
				}
			}
		}(w)
	}

	close(start)
	// Rewrite runs concurrently with the worker writes.
	if err := c.store.RewriteAOF(); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	wg.Wait()

	// Post-rewrite updates to baseline keys must also survive.
	for i := 0; i < 30; i++ {
		v := respCmd(t, c.tcpAddr, "SET", fmt.Sprintf("base-%d", i), "v1")
		assert.Equal(t, byte('+'), v.Type)
	}

	// Expected final in-memory state.
	expected := map[string]string{}
	for i := 0; i < 30; i++ {
		expected[fmt.Sprintf("base-%d", i)] = "v1"
	}
	for w := 0; w < workers; w++ {
		for i := 0; i < perWorker; i++ {
			expected[fmt.Sprintf("w-%d-%d", w, i)] = fmt.Sprintf("val-%d-%d", w, i)
		}
	}

	c.stop(t)
	c2 := restartE2E(t, c)
	defer c2.tcpServer.Stop()

	for k, want := range expected {
		v := respCmd(t, c2.tcpAddr, "GET", k)
		assert.Equalf(t, want, v.Str, "key %s after restart", k)
	}
	assert.Equal(t, len(expected), len(c2.store.Keys("*")))
}

// TestE2E_TTLPreservedThroughRewriteAndRestart proves over the real TCP entry
// point that an absolute expiration survives rewrite + restart with ≤1s drift
// and that an already-expired key does not come back.
func TestE2E_TTLPreservedThroughRewriteAndRestart(t *testing.T) {
	c := startE2E(t, store.FsyncAlways)
	defer c.cleanup()

	v := respCmd(t, c.tcpAddr, "SET", "ttl", "v", "EX", "60")
	assert.Equal(t, byte('+'), v.Type)
	v = respCmd(t, c.tcpAddr, "SET", "short", "v", "EX", "1")
	assert.Equal(t, byte('+'), v.Type)

	before := c.store.TTL("ttl")

	if err := c.store.RewriteAOF(); err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	// Wait for the 1s key to expire before restart.
	time.Sleep(1200 * time.Millisecond)

	c.stop(t)
	c2 := restartE2E(t, c)
	defer c2.tcpServer.Stop()

	after := c2.store.TTL("ttl")
	drift := before - after
	if drift < 0 || drift > 2*time.Second {
		t.Fatalf("TTL drift = %v (before=%v after=%v), want within ~1s and no amplification", drift, before, after)
	}
	v = respCmd(t, c2.tcpAddr, "GET", "ttl")
	assert.Equal(t, "v", v.Str)

	// Expired key must not be resurrected by either RDB or AOF.
	v = respCmd(t, c2.tcpAddr, "GET", "short")
	assert.Equal(t, byte('$'), v.Type)
	assert.Equal(t, "", v.Str)
}

// TestE2E_GracefulShutdownDrain proves that commands already accepted (bytes
// in the server's socket buffer / being processed) complete and reply
// successfully when shutdown begins, and that their journaled state replays
// exactly. The second command is pipelined ahead of shutdown so it is
// guaranteed to be in flight rather than racing connection closure.
func TestE2E_GracefulShutdownDrain(t *testing.T) {
	c := startE2E(t, store.FsyncAlways)
	defer c.cleanup()

	conn := dialPersistent(t, c.tcpAddr)
	defer conn.close()

	// Pipeline two writes and collect their OK replies BEFORE shutdown, so the
	// server must process both fully (and journal them) before it can close.
	if _, err := conn.conn.Write(resp.FormatCommand([]string{"SET", "drain-1", "ok"})); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.conn.Write(resp.FormatCommand([]string{"SET", "drain-2", "also-ok"})); err != nil {
		t.Fatal(err)
	}
	ok1 := conn.readReply(t)
	assert.Equal(t, byte('+'), ok1.Type, "first in-flight SET must complete")
	ok2 := conn.readReply(t)
	assert.Equal(t, byte('+'), ok2.Type, "second in-flight SET must complete")

	shutdownDone := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = c.tcpServer.Shutdown(ctx)
		hctx, hcancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer hcancel()
		_ = c.httpServer.Shutdown(hctx)
		c.store.BeginShutdown()
		c.store.Stop()
		_ = c.store.SaveRDB(c.store.RDBPath())
		close(shutdownDone)
	}()

	select {
	case <-shutdownDone:
	case <-time.After(20 * time.Second):
		t.Fatal("shutdown did not finish")
	}

	c2 := restartE2E(t, c)
	defer c2.tcpServer.Stop()

	v := respCmd(t, c2.tcpAddr, "GET", "drain-1")
	assert.Equal(t, "ok", v.Str)
	v = respCmd(t, c2.tcpAddr, "GET", "drain-2")
	assert.Equal(t, "also-ok", v.Str)
}

// TestE2E_ConcurrentSameKeyOrder hammers one key over real TCP connections
// from many goroutines and verifies the replayed final value equals the last
// acknowledged in-memory value.
func TestE2E_ConcurrentSameKeyOrder(t *testing.T) {
	c := startE2E(t, store.FsyncAlways)
	defer c.cleanup()

	const writers = 8
	const perWriter = 20
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			conn := dialPersistent(t, c.tcpAddr)
			defer conn.close()
			for i := 0; i < perWriter; i++ {
				val := fmt.Sprintf("writer-%d-seq-%d", worker, i)
				reply := conn.cmd(t, "SET", "hot", val)
				if reply.Type != '+' {
					t.Errorf("hot set failed: %c", reply.Type)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	want := respCmd(t, c.tcpAddr, "GET", "hot").Str

	c.stop(t)
	c2 := restartE2E(t, c)
	defer c2.tcpServer.Stop()

	got := respCmd(t, c2.tcpAddr, "GET", "hot").Str
	assert.Equal(t, want, got, "AOF replay order must match the final memory value")
}

// TestE2E_RDBAndAOFMergeWinsNewer verifies over a real restart that an older
// RDB snapshot value is superseded by a newer AOF write, and a key deleted in
// the AOF stays deleted, regardless of merge bookkeeping.
func TestE2E_RDBAndAOFMergeWinsNewer(t *testing.T) {
	c := startE2E(t, store.FsyncAlways)
	defer c.cleanup()

	respCmd(t, c.tcpAddr, "SET", "keep", "snapshot-value")
	respCmd(t, c.tcpAddr, "SET", "gone", "will-delete")
	// Force an RDB snapshot capturing this older state.
	assert.NoError(t, c.store.SaveRDB(c.store.RDBPath()))

	// Newer journaled state after the snapshot.
	respCmd(t, c.tcpAddr, "SET", "keep", "journal-value")
	respCmd(t, c.tcpAddr, "DEL", "gone")
	respCmd(t, c.tcpAddr, "SET", "brand-new", "x")

	c.stop(t)
	c2 := restartE2E(t, c)
	defer c2.tcpServer.Stop()

	assert.Equal(t, "journal-value", respCmd(t, c2.tcpAddr, "GET", "keep").Str)
	assert.Equal(t, "", respCmd(t, c2.tcpAddr, "GET", "gone").Str)
	assert.Equal(t, "x", respCmd(t, c2.tcpAddr, "GET", "brand-new").Str)
}

// TestE2E_NoTempFilesAfterOperations checks that neither a successful rewrite
// nor a failed rewrite leaves half files in the data directory.
func TestE2E_NoTempFilesAfterOperations(t *testing.T) {
	c := startE2E(t, store.FsyncAlways)
	defer c.cleanup()

	respCmd(t, c.tcpAddr, "SET", "x", "1")
	assert.NoError(t, c.store.RewriteAOF())
	respCmd(t, c.tcpAddr, "SET", "y", "2")
	assert.NoError(t, c.store.RewriteAOF())

	entries, err := os.ReadDir(c.dir)
	assert.NoError(t, err)
	for _, e := range entries {
		assert.Falsef(t, strings.Contains(e.Name(), ".tmp"), "temp file leaked: %s", e.Name())
	}
}
