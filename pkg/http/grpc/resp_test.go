package grpc

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRedis is a minimal in-memory RESP server speaking just enough of
// the Redis protocol for the health-coordination tests: HELLO, CLIENT
// SETINFO, PING, SET (NX/PX/EX), GET, DEL, PEXPIRE, HLEN and EVAL/
// EVALSHA for the lease renew/release Lua scripts. Keys expire lazily.
type fakeRedis struct {
	t  testing.TB
	ln net.Listener

	mu   sync.Mutex
	data map[string]fakeRedisEntry

	// hlen is the value returned for every HLEN (BMP activity) call.
	hlen int

	// failReads/failWrites make GET (reads) resp. SET/EVAL/DEL/PEXPIRE
	// (writes) return an error, simulating a Redis outage.
	failReads  bool
	failWrites bool

	cmds [][]string
}

type fakeRedisEntry struct {
	val       string
	expiresAt time.Time // zero means no expiry
}

func newFakeRedis(t testing.TB) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fakeRedis listen: %v", err)
	}
	f := &fakeRedis{t: t, ln: ln, data: map[string]fakeRedisEntry{}}
	go f.serve()
	t.Cleanup(func() { f.ln.Close() })
	return f
}

func (f *fakeRedis) addr() string { return f.ln.Addr().String() }

func (f *fakeRedis) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeRedis) handle(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		conn.Write(f.dispatch(args))
	}
}

// readRESPCommand parses one command sent as an array of bulk strings.
func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("expected array header, got %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("expected bulk header, got %q", hdr)
		}
		blen, err := strconv.Atoi(hdr[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, blen+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:blen]))
	}
	return args, nil
}

func (f *fakeRedis) dispatch(args []string) []byte {
	cmd := strings.ToUpper(args[0])

	f.mu.Lock()
	f.cmds = append(f.cmds, append([]string{cmd}, args[1:]...))
	f.mu.Unlock()

	switch cmd {
	case "HELLO":
		return []byte("%7\r\n$6\r\nserver\r\n$5\r\nredis\r\n$7\r\nversion\r\n$5\r\n7.0.0\r\n$5\r\nproto\r\n:2\r\n$2\r\nid\r\n:1\r\n$4\r\nmode\r\n$10\r\nstandalone\r\n$4\r\nrole\r\n$6\r\nmaster\r\n$7\r\nmodules\r\n*0\r\n")
	case "CLIENT", "CONFIG":
		return []byte("+OK\r\n")
	case "PING":
		return []byte("+PONG\r\n")
	case "SET":
		return f.cmdSet(args[1:])
	case "GET":
		if f.shouldFail(true) {
			return []byte("-ERR mock redis read failure\r\n")
		}
		v, ok := f.get(args[1])
		if !ok {
			return []byte("$-1\r\n")
		}
		return []byte("$" + strconv.Itoa(len(v)) + "\r\n" + v + "\r\n")
	case "DEL":
		if f.shouldFail(false) {
			return []byte("-ERR mock redis write failure\r\n")
		}
		n := 0
		f.mu.Lock()
		for _, k := range args[1:] {
			if _, ok := f.getLocked(k); ok {
				delete(f.data, k)
				n++
			}
		}
		f.mu.Unlock()
		return []byte(":" + strconv.Itoa(n) + "\r\n")
	case "PEXPIRE":
		if f.shouldFail(false) {
			return []byte("-ERR mock redis write failure\r\n")
		}
		ms, _ := strconv.Atoi(args[2])
		f.mu.Lock()
		e, ok := f.getLocked(args[1])
		if ok {
			e.expiresAt = time.Now().Add(time.Duration(ms) * time.Millisecond)
			f.data[args[1]] = e
		}
		f.mu.Unlock()
		if ok {
			return []byte(":1\r\n")
		}
		return []byte(":0\r\n")
	case "HLEN":
		return []byte(":" + strconv.Itoa(f.hlen) + "\r\n")
	case "EVALSHA":
		return []byte("-NOSCRIPT No matching script. Please use EVAL.\r\n")
	case "EVAL":
		return f.cmdEval(args[1:])
	default:
		return []byte("+OK\r\n")
	}
}

// shouldFail reports whether the command must fail. isRead selects the
// read resp. write failure switch.
func (f *fakeRedis) shouldFail(isRead bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if isRead {
		return f.failReads
	}
	return f.failWrites
}

func (f *fakeRedis) cmdSet(args []string) []byte {
	if f.shouldFail(false) {
		return []byte("-ERR mock redis write failure\r\n")
	}
	key, val := args[0], args[1]
	var nx bool
	var ttl time.Duration
	for i := 2; i < len(args); i++ {
		switch strings.ToUpper(args[i]) {
		case "NX":
			nx = true
		case "PX":
			ms, _ := strconv.Atoi(args[i+1])
			ttl = time.Duration(ms) * time.Millisecond
			i++
		case "EX":
			s, _ := strconv.Atoi(args[i+1])
			ttl = time.Duration(s) * time.Second
			i++
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if nx {
		if _, ok := f.getLocked(key); ok {
			return []byte("$-1\r\n")
		}
	}
	e := fakeRedisEntry{val: val}
	if ttl > 0 {
		e.expiresAt = time.Now().Add(ttl)
	}
	f.data[key] = e
	return []byte("+OK\r\n")
}

// cmdEval emulates the lease Lua scripts: anything containing "pexpire"
// is the renew script, anything containing "del" the release script.
func (f *fakeRedis) cmdEval(args []string) []byte {
	if f.shouldFail(false) {
		return []byte("-ERR mock redis write failure\r\n")
	}
	script := args[0]
	numKeys, _ := strconv.Atoi(args[1])
	key := args[2]
	token := args[2+numKeys]

	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.getLocked(key)
	if !ok || e.val != token {
		return []byte(":0\r\n")
	}
	switch {
	case strings.Contains(script, "pexpire"):
		ms, _ := strconv.Atoi(args[2+numKeys+1])
		e.expiresAt = time.Now().Add(time.Duration(ms) * time.Millisecond)
		f.data[key] = e
		return []byte(":1\r\n")
	case strings.Contains(script, "del"):
		delete(f.data, key)
		return []byte(":1\r\n")
	}
	return []byte(":0\r\n")
}

// getLocked returns the unexpired value for key.
func (f *fakeRedis) getLocked(key string) (fakeRedisEntry, bool) {
	e, ok := f.data[key]
	if !ok {
		return fakeRedisEntry{}, false
	}
	if !e.expiresAt.IsZero() && time.Now().After(e.expiresAt) {
		delete(f.data, key)
		return fakeRedisEntry{}, false
	}
	return e, true
}

// --- test helpers ---

func (f *fakeRedis) get(key string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.getLocked(key)
	return e.val, ok
}

// set plants a key directly, bypassing the failure switches.
func (f *fakeRedis) set(key, val string, ttl time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := fakeRedisEntry{val: val}
	if ttl > 0 {
		e.expiresAt = time.Now().Add(ttl)
	}
	f.data[key] = e
}

// expireIn returns the remaining TTL of key, or -1 if absent.
func (f *fakeRedis) expireIn(key string) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.getLocked(key)
	if !ok || e.expiresAt.IsZero() {
		return -1
	}
	return time.Until(e.expiresAt)
}

func (f *fakeRedis) setFailReads(v bool) {
	f.mu.Lock()
	f.failReads = v
	f.mu.Unlock()
}

func (f *fakeRedis) setFailWrites(v bool) {
	f.mu.Lock()
	f.failWrites = v
	f.mu.Unlock()
}

// countCmd returns how many logged commands match cmd (case-insensitive
// on the verb) and, when keySub is non-empty, contain keySub in some arg.
func (f *fakeRedis) countCmd(verb, keySub string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.cmds {
		if !strings.EqualFold(c[0], verb) {
			continue
		}
		if keySub == "" {
			n++
			continue
		}
		for _, a := range c[1:] {
			if strings.Contains(a, keySub) {
				n++
				break
			}
		}
	}
	return n
}

// waitFor polls cond until it holds or the timeout elapses.
func waitFor(t testing.TB, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
