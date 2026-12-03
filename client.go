// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package stun

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/dtls/v4"
	"github.com/pion/logging"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
)

// ErrUnsupportedURI is an error thrown if the user passes an unsupported STUN or TURN URI.
var ErrUnsupportedURI = fmt.Errorf("invalid schema or transport")

// Dial connects to the address on the named network and then
// initializes Client on that connection, returning error if any.
func Dial(network, address string) (*Client, error) {
	conn, err := net.Dial(network, address) //nolint: noctx
	if err != nil {
		return nil, err
	}

	return NewClient(conn)
}

type dialConfig struct {
	dtlsOptions []dtls.ClientOption
	tlsConfig   *tls.Config
	net         transport.Net
}

// DialOption configures a connection opened by DialURI.
type DialOption func(*dialConfig)

// WithTLSConfig sets the TLS configuration. A nil configuration uses TLS defaults.
// DialURI clones the configuration before setting ServerName to the URI host.
func WithTLSConfig(config *tls.Config) DialOption {
	return func(cfg *dialConfig) {
		cfg.tlsConfig = config
	}
}

// WithDTLSOptions appends DTLS client options.
// DialURI sets the server name to the URI host after applying these options.
func WithDTLSOptions(options ...dtls.ClientOption) DialOption {
	return func(cfg *dialConfig) {
		cfg.dtlsOptions = append(cfg.dtlsOptions, options...)
	}
}

// WithNet sets the network used by DialURI. A nil network uses the standard network.
func WithNet(network transport.Net) DialOption {
	return func(cfg *dialConfig) {
		cfg.net = network
	}
}

// DialURI connect to the STUN/TURN URI and then
// initializes Client on that connection, returning error if any.
func DialURI(uri *URI, options ...DialOption) (*Client, error) { //nolint:cyclop
	cfg := &dialConfig{}
	for _, option := range options {
		if option == nil {
			continue
		}

		option(cfg)
	}

	var conn Connection
	var err error

	nw := cfg.net
	if nw == nil {
		nw, err = stdnet.NewNet()
		if err != nil {
			return nil, fmt.Errorf("failed to create net: %w", err)
		}
	}

	addr := net.JoinHostPort(uri.Host, strconv.Itoa(uri.Port))

	switch {
	case uri.Scheme == SchemeTypeSTUN:
		if conn, err = nw.Dial("udp", addr); err != nil {
			return nil, fmt.Errorf("failed to listen: %w", err)
		}

	case uri.Scheme == SchemeTypeTURN:
		network := "udp" //nolint:goconst
		if uri.Proto == ProtoTypeTCP {
			network = "tcp" //nolint:goconst
		}

		if conn, err = nw.Dial(network, addr); err != nil {
			return nil, fmt.Errorf("failed to dial: %w", err)
		}

	case uri.Scheme == SchemeTypeTURNS && uri.Proto == ProtoTypeUDP:
		udpAddr, err := net.ResolveUDPAddr("udp", addr)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve UDPAddr: %w", err)
		}

		udpConn, err := nw.DialUDP("udp", nil, udpAddr)
		if err != nil {
			return nil, fmt.Errorf("failed to dial: %w", err)
		}

		dtlsOptions := append([]dtls.ClientOption{}, cfg.dtlsOptions...)
		dtlsOptions = append(dtlsOptions, dtls.WithServerName(uri.Host))
		dtlsConn, err := dtls.Client(udpConn, udpConn.RemoteAddr(), dtlsOptions...)
		if err != nil {
			_ = udpConn.Close()

			return nil, fmt.Errorf("failed to connect to '%s': %w", addr, err)
		}
		conn = dtlsConn

	case (uri.Scheme == SchemeTypeTURNS || uri.Scheme == SchemeTypeSTUNS) && uri.Proto == ProtoTypeTCP:
		tlsCfg := &tls.Config{} //nolint:gosec
		if cfg.tlsConfig != nil {
			tlsCfg = cfg.tlsConfig.Clone()
		}
		tlsCfg.ServerName = uri.Host

		tcpConn, err := nw.Dial("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("failed to dial: %w", err)
		}

		conn = tls.Client(tcpConn, tlsCfg)

	default:
		return nil, ErrUnsupportedURI
	}

	return NewClient(conn)
}

// ErrNoConnection means that ClientOptions.Connection is nil.
var ErrNoConnection = errors.New("no connection provided")

// ClientOption sets some client option.
type ClientOption func(c *Client)

// WithHandler sets client handler which is called if Agent emits the Event
// with TransactionID that is not currently registered by Client.
// Useful for handling Data indications from TURN server.
func WithHandler(h Handler) ClientOption {
	return func(c *Client) {
		c.handler = h
	}
}

// WithRTO sets client RTO as defined in STUN RFC.
func WithRTO(rto time.Duration) ClientOption {
	return func(c *Client) {
		c.rto = int64(rto)
	}
}

// WithClock sets Clock of client, the source of current time.
// Also clock is passed to default collector if set.
func WithClock(clock Clock) ClientOption {
	return func(c *Client) {
		c.clock = clock
	}
}

// WithTimeoutRate sets RTO timer minimum resolution.
func WithTimeoutRate(d time.Duration) ClientOption {
	return func(c *Client) {
		c.rtoRate = d
	}
}

// WithAgent sets client STUN agent.
//
// Defaults to agent implementation in current package,
// see agent.go.
func WithAgent(a ClientAgent) ClientOption {
	return func(c *Client) {
		c.a = a
	}
}

// WithCollector rests client timeout collector, the implementation
// of ticker which calls function on each tick.
func WithCollector(coll Collector) ClientOption {
	return func(c *Client) {
		c.collector = coll
	}
}

// WithNoConnClose prevents client from closing underlying connection when
// the Close() method is called.
func WithNoConnClose() ClientOption {
	return func(c *Client) {
		c.closeConn = false
	}
}

// WithStrictMode sets strict decode behavior for messages decoded by the client.
func WithStrictMode(strict bool) ClientOption {
	return func(c *Client) {
		c.strict = strict
	}
}

// WithLoggerFactory sets logger used by the client and decoded messages.
func WithLoggerFactory(loggerFactory logging.LoggerFactory) ClientOption {
	return func(c *Client) {
		if loggerFactory == nil {
			c.logger = nil

			return
		}
		c.logger = loggerFactory.NewLogger("stun")
	}
}

// WithNoRetransmit disables retransmissions and sets RTO to
// defaultMaxAttempts * defaultRTO which will be effectively time out
// if not set.
//
// Useful for TCP connections where transport handles RTO.
func WithNoRetransmit(c *Client) {
	c.maxAttempts = 0
	if c.rto == 0 {
		c.rto = defaultMaxAttempts * int64(defaultRTO)
	}
}

const (
	defaultTimeoutRate = time.Millisecond * 5
	defaultRTO         = time.Millisecond * 300
	defaultMaxAttempts = 7
)

// NewClient initializes new Client from provided options,
// starting internal goroutines and using default options fields
// if necessary. Call Close method after using Client to close conn and
// release resources.
//
// The conn will be closed on Close call. Use WithNoConnClose option to
// prevent that.
//
// Note that user should handle the protocol multiplexing, client does not
// provide any API for it, so if you need to read application data, wrap the
// connection with your (de-)multiplexer and pass the wrapper as conn.
func NewClient(conn Connection, options ...ClientOption) (*Client, error) {
	client := &Client{
		close:       make(chan struct{}),
		c:           conn,
		clock:       systemClock(),
		rto:         int64(defaultRTO),
		rtoRate:     defaultTimeoutRate,
		t:           make(map[transactionID]*clientTransaction, 100),
		maxAttempts: defaultMaxAttempts,
		closeConn:   true,
	}
	for _, o := range options {
		o(client)
	}
	if client.c == nil {
		return nil, ErrNoConnection
	}
	if client.a == nil {
		client.a = NewAgent(nil)
	}
	if err := client.a.SetHandler(client.handleAgentCallback); err != nil {
		return nil, err
	}
	if client.collector == nil {
		client.collector = &tickerCollector{
			close: make(chan struct{}),
			clock: client.clock,
		}
	}
	if err := client.collector.Start(client.rtoRate, func(t time.Time) {
		closedOrPanic(client.a.Collect(t))
	}); err != nil {
		return nil, err
	}
	client.wg.Add(1)
	go client.readUntilClosed()
	runtime.SetFinalizer(client, clientFinalizer)

	return client, nil
}

func clientFinalizer(c *Client) {
	if c == nil {
		return
	}
	err := c.Close()
	if errors.Is(err, ErrClientClosed) {
		return
	}
	if err == nil {
		log.Println("client: called finalizer on non-closed client") // nolint

		return
	}
	log.Println("client: called finalizer on non-closed client:", err) // nolint
}

// Connection wraps Reader, Writer and Closer interfaces.
type Connection interface {
	io.Reader
	io.Writer
	io.Closer
}

// ClientAgent is Agent implementation that is used by Client to
// process transactions.
type ClientAgent interface {
	Process(*Message) error
	Close() error
	Start(id [TransactionIDSize]byte, deadline time.Time) error
	Stop(id [TransactionIDSize]byte) error
	Collect(time.Time) error
	SetHandler(h Handler) error
}

// Client simulates "connection" to STUN server.
type Client struct {
	rto         int64 // time.Duration
	a           ClientAgent
	c           Connection
	close       chan struct{}
	rtoRate     time.Duration
	maxAttempts int32
	closed      bool
	closeConn   bool // should call c.Close() while closing
	wg          sync.WaitGroup
	clock       Clock
	handler     Handler
	collector   Collector
	t           map[transactionID]*clientTransaction
	logger      logging.LeveledLogger
	strict      bool

	// closing is set (without holding mux) once Close has begun, so the write
	// path can reject new writes without taking the registry lock.
	closing int32

	// mux guards closed and t. It is held while a transaction state
	// transition is decided, so that exactly one path may terminate a
	// transaction and detach it from the registry.
	mux sync.Mutex

	// writeMux serializes writes to the underlying connection and the
	// connection close. It guarantees that a write either completes before
	// Close returns or observes the closed client and is refused.
	writeMux sync.Mutex
}

// clientTransaction states. A transaction is active from registration until
// a single terminating event wins the CAS in claimEnd. Any further event for
// the same transaction is ignored.
const (
	// txActive means the transaction is registered and may still retransmit
	// or complete.
	txActive int32 = iota
	// txEnded means a terminal event has been dispatched (or is about to be),
	// and the transaction must not retransmit any more.
	txEnded
)

// clientTransaction represents transaction in progress.
// If transaction is succeed or failed, f will be called
// provided by event.
// Concurrent access to the mutable state is guarded by Client.mux, except
// state and refs which are atomic.
type clientTransaction struct {
	id      transactionID
	attempt int32
	state   int32 // txActive or txEnded
	refs    int32 // number of outstanding owners
	h       Handler
	start   time.Time
	rto     time.Duration
	raw     []byte
}

var clientTransactionPool = &sync.Pool{ //nolint:gochecknoglobals
	New: func() any {
		return &clientTransaction{
			raw: make([]byte, 1500),
		}
	},
}

func acquireClientTransaction() *clientTransaction {
	return clientTransactionPool.Get().(*clientTransaction) //nolint:forcetypeassert
}

func putClientTransaction(t *clientTransaction) {
	t.raw = t.raw[:0]
	t.start = time.Time{}
	t.attempt = 0
	t.id = transactionID{}
	t.h = nil
	t.state = txActive
	t.refs = 0
	clientTransactionPool.Put(t)
}

// pin takes an additional reference so the transaction can not be returned to
// the pool while a retransmission is in flight.
func (t *clientTransaction) pin() {
	atomic.AddInt32(&t.refs, 1)
}

// release drops a reference and recycles the transaction when the last owner
// is gone.
func (t *clientTransaction) release() {
	if atomic.AddInt32(&t.refs, -1) == 0 {
		putClientTransaction(t)
	}
}

// claimEnd atomically marks the transaction as ended. It must be called with
// Client.mux held. Only the caller that observes true may dispatch the
// terminal event and release the registry reference.
func (c *Client) claimEnd(t *clientTransaction) bool {
	if !atomic.CompareAndSwapInt32(&t.state, txActive, txEnded) {
		return false
	}
	if current, ok := c.t[t.id]; ok && current == t {
		delete(c.t, t.id)
	}

	return true
}

func (t *clientTransaction) nextTimeout(now time.Time) time.Time {
	return now.Add(time.Duration(t.attempt+1) * t.rto)
}

// start registers transaction.
//
// Could return ErrClientClosed, ErrTransactionExists.
func (c *Client) start(t *clientTransaction) error {
	c.mux.Lock()
	defer c.mux.Unlock()
	if c.closed {
		return ErrClientClosed
	}
	_, exists := c.t[t.id]
	if exists {
		return ErrTransactionExists
	}
	c.t[t.id] = t

	return nil
}

// Clock abstracts the source of current time.
type Clock interface {
	Now() time.Time
}

type systemClockService struct{}

func (systemClockService) Now() time.Time { return time.Now() }

func systemClock() systemClockService {
	return systemClockService{}
}

// SetRTO sets current RTO value.
func (c *Client) SetRTO(rto time.Duration) {
	atomic.StoreInt64(&c.rto, int64(rto))
}

// StopErr occurs when Client fails to stop transaction while
// processing error.
//
//nolint:errname
type StopErr struct {
	Err   error // value returned by Stop()
	Cause error // error that caused Stop() call
}

func (e StopErr) Error() string {
	return fmt.Sprintf("error while stopping due to %s: %s", sprintErr(e.Cause), sprintErr(e.Err))
}

// CloseErr indicates client close failure.
//
//nolint:errname
type CloseErr struct {
	AgentErr      error
	ConnectionErr error
}

func sprintErr(err error) string {
	if err == nil {
		return "<nil>" //nolint:goconst
	}

	return err.Error()
}

func (c CloseErr) Error() string {
	return fmt.Sprintf("failed to close: %s (connection), %s (agent)", sprintErr(c.ConnectionErr), sprintErr(c.AgentErr))
}

func (c *Client) readUntilClosed() {
	defer c.wg.Done()
	options := []MessageOption{
		WithStrict(c.strict),
	}
	if c.logger != nil {
		options = append(options, withMessageLogger(c.logger))
	}
	m := NewWithOptions(options...)
	m.Raw = make([]byte, 1024)
	for {
		select {
		case <-c.close:
			return
		default:
		}
		_, err := m.ReadFrom(c.c)
		if err == nil {
			if pErr := c.a.Process(m); errors.Is(pErr, ErrAgentClosed) {
				return
			}
		}
	}
}

func closedOrPanic(err error) {
	if err == nil || errors.Is(err, ErrAgentClosed) {
		return
	}
	panic(err) //nolint
}

type tickerCollector struct {
	close chan struct{}
	wg    sync.WaitGroup
	clock Clock
}

// Collector calls function f with constant rate.
//
// The simple Collector is ticker which calls function on each tick.
type Collector interface {
	Start(rate time.Duration, f func(now time.Time)) error
	Close() error
}

func (a *tickerCollector) Start(rate time.Duration, f func(now time.Time)) error {
	t := time.NewTicker(rate)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		for {
			select {
			case <-a.close:
				t.Stop()

				return
			case <-t.C:
				f(a.clock.Now())
			}
		}
	}()

	return nil
}

func (a *tickerCollector) Close() error {
	close(a.close)
	a.wg.Wait()

	return nil
}

// ErrClientClosed indicates that client is closed.
var ErrClientClosed = errors.New("client is closed")

// Close stops internal connection and agent, returning CloseErr on error.
//
// All transactions that are still in progress are terminated with
// ErrClientClosed, each receiving exactly one callback. Once Close has been
// called no further bytes are written to the underlying connection.
func (c *Client) Close() error {
	if err := c.checkInit(); err != nil {
		return err
	}
	// Exclude new writes immediately. A retransmission that already holds
	// writeMux completes its write before these resources are torn down; every
	// later one observes closing and is dropped.
	atomic.StoreInt32(&c.closing, 1)
	c.mux.Lock()
	if c.closed {
		c.mux.Unlock()

		return ErrClientClosed
	}
	c.closed = true
	// Claim every in-progress transaction while holding the lock. Only claimed
	// transactions produce a terminal event, and each is claimed exactly once.
	ended := make([]*clientTransaction, 0, len(c.t))
	for _, tx := range c.t {
		if c.claimEnd(tx) {
			ended = append(ended, tx)
		}
	}
	c.mux.Unlock()

	// Stop the collector before touching the connection. While it shuts down any
	// callback in flight already observes closed and returns without writing.
	closeErr := c.collector.Close()

	var (
		connErr  error
		agentErr error
	)
	if closeErr == nil {
		// Stop the agent first (its Close handler observes closed and returns),
		// then wait for any in-flight write before closing the connection so
		// that no byte can be written after the connection is closed.
		agentErr = c.a.Close()
		c.writeMux.Lock()
		if c.closeConn {
			connErr = c.c.Close()
		}
		c.writeMux.Unlock()
		// Signal the read loop and stop it before running arbitrary handlers,
		// otherwise a handler that blocks would leave the read loop spinning on
		// an already-closed connection.
		close(c.close)
		c.wg.Wait()
	}

	// Dispatch the terminal events only after the connection can no longer be
	// written, so handlers observe a fully closed client.
	if len(ended) != 0 {
		event := Event{Error: ErrClientClosed}
		for _, tx := range ended {
			event.TransactionID = [TransactionIDSize]byte(tx.id)
			tx.h(event)
			tx.release()
		}
	}
	if closeErr != nil {
		return closeErr
	}
	if agentErr == nil && connErr == nil {
		return nil
	}

	return CloseErr{
		AgentErr:      agentErr,
		ConnectionErr: connErr,
	}
}

// Indicate sends indication m to server. Shorthand to Start call
// with zero deadline and callback.
func (c *Client) Indicate(m *Message) error {
	return c.Start(m, nil)
}

// callbackWaitHandler blocks on wait() call until callback is called.
type callbackWaitHandler struct {
	handler   Handler
	callback  func(event Event)
	cond      *sync.Cond
	processed bool
}

func (s *callbackWaitHandler) HandleEvent(e Event) {
	s.cond.L.Lock()
	if s.callback == nil {
		panic("s.callback is nil") //nolint
	}
	s.callback(e)
	s.processed = true
	s.cond.Broadcast()
	s.cond.L.Unlock()
}

func (s *callbackWaitHandler) wait() {
	s.cond.L.Lock()
	for !s.processed {
		s.cond.Wait()
	}
	s.processed = false
	s.callback = nil
	s.cond.L.Unlock()
}

func (s *callbackWaitHandler) setCallback(f func(event Event)) {
	if f == nil {
		panic("f is nil") //nolint
	}
	s.cond.L.Lock()
	s.callback = f
	if s.handler == nil {
		s.handler = s.HandleEvent
	}
	s.cond.L.Unlock()
}

var callbackWaitHandlerPool = sync.Pool{ //nolint:gochecknoglobals
	New: func() any {
		return &callbackWaitHandler{
			cond: sync.NewCond(new(sync.Mutex)),
		}
	},
}

// ErrClientNotInitialized means that client connection or agent is nil.
var ErrClientNotInitialized = errors.New("client not initialized")

func (c *Client) checkInit() error {
	if c == nil || c.c == nil || c.a == nil || c.close == nil {
		return ErrClientNotInitialized
	}

	return nil
}

// Do is Start wrapper that waits until callback is called. If no callback
// provided, Indicate is called instead.
//
// Do has cpu overhead due to blocking, see BenchmarkClient_Do.
// Use Start method for less overhead.
func (c *Client) Do(m *Message, f func(Event)) error {
	if err := c.checkInit(); err != nil {
		return err
	}
	if f == nil {
		return c.Indicate(m)
	}
	h := callbackWaitHandlerPool.Get().(*callbackWaitHandler) //nolint:forcetypeassert
	h.setCallback(f)
	defer func() {
		callbackWaitHandlerPool.Put(h)
	}()
	if err := c.Start(m, h.handler); err != nil {
		return err
	}
	h.wait()

	return nil
}

// writeMessage writes b to the underlying connection unless closing has
// started. It guarantees that no new write is issued after Close and that an
// in-flight write finishes before the connection is closed.
func (c *Client) writeMessage(b []byte) (int, error) {
	c.writeMux.Lock()
	defer c.writeMux.Unlock()
	if atomic.LoadInt32(&c.closing) != 0 {
		return 0, ErrClientClosed
	}

	return c.c.Write(b)
}

// abortTransaction removes t from the registry and releases it without
// dispatching a terminal event. If another path already claimed the
// transaction, it leaves the terminal event to that path and reports false.
func (c *Client) abortTransaction(t *clientTransaction) bool {
	c.mux.Lock()
	claimed := c.claimEnd(t)
	c.mux.Unlock()
	if claimed {
		t.release()
	}

	return claimed
}

// endTransaction claims the single terminal transition of t and, if this call
// won the claim, dispatches event and releases it. Any later event for the
// same transaction is dropped.
func (c *Client) endTransaction(t *clientTransaction, event Event) {
	c.mux.Lock()
	claimed := c.claimEnd(t)
	c.mux.Unlock()
	if claimed {
		t.h(event)
		t.release()
	}
}

func (c *Client) handleAgentCallback(event Event) { //nolint:cyclop
	c.mux.Lock()
	if c.closed {
		// Close has already terminated every in-progress transaction, so there
		// is nothing left to notify and this event is a duplicate.
		c.mux.Unlock()

		return
	}
	transaction, found := c.t[event.TransactionID]
	if !found {
		c.mux.Unlock()
		if c.handler != nil && !errors.Is(event.Error, ErrTransactionStopped) {
			c.handler(event)
		}
		// Ignoring.
		return
	}
	if event.Error == nil || atomic.LoadInt32(&c.maxAttempts) <= transaction.attempt {
		// Transaction completed: successful response or retransmissions
		// exhausted. Exactly one terminal event is dispatched per transaction.
		if !c.claimEnd(transaction) {
			c.mux.Unlock()

			return
		}
		c.mux.Unlock()
		transaction.h(event)
		transaction.release()

		return
	}
	// Doing re-transmission. The transaction stays registered until it truly
	// ends, so re-submitting the same ID is rejected during the retry window.
	transaction.attempt++
	attempt := transaction.attempt
	rto := transaction.rto
	id := transaction.id
	raw := transaction.raw
	// Pin the transaction so it can not be recycled while the retransmission is
	// in flight, and take the reference to release once it is done.
	transaction.pin()
	c.mux.Unlock()
	defer transaction.release()

	timeOut := c.clock.Now().Add(time.Duration(attempt+1) * rto)

	// Starting agent transaction.
	if startErr := c.a.Start(id, timeOut); startErr != nil {
		event.Error = startErr
		c.endTransaction(transaction, event)

		return
	}
	// Writing message to connection again. If the client started closing
	// concurrently, skip the write so that no byte is emitted after Close.
	// (A terminal event racing with this retransmission is harmless: the
	// transaction is pinned, and its callback has already been dispatched.)
	c.writeMux.Lock()
	if atomic.LoadInt32(&c.closing) != 0 {
		c.writeMux.Unlock()

		return
	}
	_, writeErr := c.c.Write(raw)
	c.writeMux.Unlock()
	if writeErr != nil {
		event.Error = writeErr
		// Claim the terminal transition before touching the agent: Stop invokes
		// the handler synchronously, and a late ErrTransactionStopped must not
		// win the single callback over the write error.
		c.mux.Lock()
		claimed := c.claimEnd(transaction)
		c.mux.Unlock()
		if !claimed {
			// Close already terminated this transaction; it owns the callback.
			return
		}
		// Stop the agent transaction instead of waiting until its deadline.
		if stopErr := c.a.Stop(id); stopErr != nil {
			// Failed to stop agent transaction. Wrapping the error in StopError.
			event.Error = StopErr{
				Err:   stopErr,
				Cause: writeErr,
			}
		}
		transaction.h(event)
		transaction.release()

		return
	}
}

// Start starts transaction (if h set) and writes message to server, handler
// is called asynchronously.
//
// The same transaction ID may be submitted again only after the previous
// transaction has ended. While it is registered (including during
// retransmission) a duplicate submission is rejected with ErrTransactionExists
// and does not disturb the registered transaction.
func (c *Client) Start(msg *Message, handler Handler) error {
	if err := c.checkInit(); err != nil {
		return err
	}
	// t keeps the transaction alive across the initial write even if Close
	// concurrently ends and recycles it.
	var t *clientTransaction
	if handler != nil {
		// Starting transaction only if h is set. Useful for indications.
		t = acquireClientTransaction()
		t.id = msg.TransactionID
		t.start = c.clock.Now()
		t.h = handler
		t.rto = time.Duration(atomic.LoadInt64(&c.rto))
		t.attempt = 0
		t.raw = append(t.raw[:0], msg.Raw...)
		t.state = txActive
		// Two references: one owned by the registry once registration succeeds,
		// one owned locally until this call returns. The registry reference is
		// released by whichever path claims the terminal transition.
		t.refs = 2
		if startErr := c.start(t); startErr != nil {
			t.release() // registry reference was never taken
			t.release() // local reference

			return startErr
		}
		defer t.release()
		if startErr := c.a.Start(msg.TransactionID, t.nextTimeout(t.start)); startErr != nil {
			// The agent refused the transaction, so it can never produce an
			// event. Drop the registration without a callback and report it.
			c.abortTransaction(t)

			return startErr
		}
	}
	_, err := c.writeMessage(msg.Raw)
	if err != nil && t != nil {
		// The initial write failed: the transaction is over. Remove the
		// registration (so the same ID can be submitted again) and stop the
		// agent transaction instead of waiting for its deadline. The caller
		// observes the error from Start, so no callback is dispatched.
		//
		// If Close won the race and terminated the transaction, the terminal
		// event (ErrClientClosed) has already been dispatched and the caller
		// must neither stop the agent again nor report a competing error.
		if !c.abortTransaction(t) {
			return err
		}
		if stopErr := c.a.Stop(msg.TransactionID); stopErr != nil {
			return StopErr{
				Err:   stopErr,
				Cause: err,
			}
		}
	}

	return err
}
