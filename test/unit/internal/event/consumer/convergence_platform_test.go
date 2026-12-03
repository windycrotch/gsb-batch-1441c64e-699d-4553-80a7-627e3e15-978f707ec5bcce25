package consumer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	"github.com/NARUBROWN/spine/internal/configuration"
	"github.com/NARUBROWN/spine/internal/container"
	"github.com/NARUBROWN/spine/internal/invoker"
)

// 이 파일은 과제의 수용 기준 A1~A6를 로컬에서 제어 가능한 가짜 이벤트 플랫폼으로
// 검증합니다. 모든 헬퍼는 다른 테스트 파일과 식별자 충돌을 피하기 위해 cv 접두사를
// 사용합니다.

// cvDelivery는 가짜 플랫폼의 메시지 한 건입니다.
type cvDelivery struct {
	id      string
	payload []byte
	broker  *cvBroker

	ackCalls  atomic.Int32
	nackCalls atomic.Int32
	ackErr    error
	nackErr   error

	// blockAckOnce가 true인 첫 Ack는 전달받은 ctx가 끝날 때까지 막힌 뒤
	// ctx.Err()를 반환합니다(브로커 확인이 시간 초과로 실패하는 상황).
	blockAckOnce atomic.Bool

	ackStarted chan struct{}
	ackOnce    sync.Once

	settleOnce sync.Once
}

func cvNewDelivery(id string, payload []byte) *cvDelivery {
	return &cvDelivery{id: id, payload: payload, ackStarted: make(chan struct{})}
}

func (d *cvDelivery) Message() eventadapter.Message {
	return eventadapter.Message{EventName: d.id, Payload: append([]byte(nil), d.payload...)}
}

func (d *cvDelivery) Ack(ctx context.Context) error {
	d.ackCalls.Add(1)
	d.ackOnce.Do(func() { close(d.ackStarted) })
	if d.blockAckOnce.CompareAndSwap(true, false) {
		<-ctx.Done()
		if d.broker != nil {
			d.broker.recordAttempt(d.id, "ack-timeout", ctx.Err())
		}
		return ctx.Err()
	}
	d.settleOnce.Do(func() {
		if d.broker != nil {
			d.broker.settle(d.id, "ack")
		}
	})
	return d.ackErr
}

func (d *cvDelivery) Nack(ctx context.Context) error {
	d.nackCalls.Add(1)
	d.settleOnce.Do(func() {
		if d.broker != nil {
			d.broker.settle(d.id, "nack")
		}
	})
	return d.nackErr
}

// cvSettlementRecord는 플랫폼 관찰용 확인 기록입니다.
type cvSettlementRecord struct {
	id   string
	kind string
	err  error
}

// cvBroker는 재전달 의미론을 가진 로컬 가짜 플랫폼입니다.
// 확인이 성공한 전달만 inflight에서 제거되고, Reader가 닫힐 때
// 아직 확인되지 않은 전달은 pending 앞으로 다시 들어가 새 Reader가 재전달합니다.
type cvBroker struct {
	t *testing.T

	mu       sync.Mutex
	pending  []*cvDelivery
	inflight map[string]*cvDelivery
	readerOf map[string]*cvBrokerReader
	wake     chan struct{}

	records []cvSettlementRecord

	newReaders   atomic.Int32
	active       atomic.Int32
	maxActive    atomic.Int32
	closeCalls   atomic.Int32
	readCalls    atomic.Int32
	onNewReader  func(call int32, sub eventadapter.Subscription) eventadapter.Reader
	newReaderErr func(call int32) error
}

func cvNewBroker(t *testing.T) *cvBroker {
	t.Helper()
	b := &cvBroker{
		t:        t,
		inflight: make(map[string]*cvDelivery),
		readerOf: make(map[string]*cvBrokerReader),
		wake:     make(chan struct{}),
	}
	return b
}

func (b *cvBroker) Capabilities() eventadapter.Capabilities {
	return eventadapter.Capabilities{ContractVersion: eventadapter.ContractVersion, Consume: true}
}

// NewPublisher는 소비 전용 가짜 플랫폼이므로 사용되지 않는 no-op 발행기를 반환합니다.
func (b *cvBroker) NewPublisher(context.Context) (eventadapter.Publisher, error) {
	return cvNoopPublisher{}, nil
}

type cvNoopPublisher struct{}

func (cvNoopPublisher) Publish(context.Context, eventadapter.Message) error { return nil }
func (cvNoopPublisher) Close(context.Context) error                         { return nil }

func (b *cvBroker) Publish(d *cvDelivery) {
	d.broker = b
	b.mu.Lock()
	b.pending = append(b.pending, d)
	b.notifyLocked()
	b.mu.Unlock()
}

func (b *cvBroker) notifyLocked() {
	if b.wake != nil {
		close(b.wake)
		b.wake = nil
	}
}

func (b *cvBroker) recordAttempt(id, kind string, err error) {
	b.mu.Lock()
	b.records = append(b.records, cvSettlementRecord{id: id, kind: kind, err: err})
	b.mu.Unlock()
}

func (b *cvBroker) settle(id, kind string) {
	b.mu.Lock()
	delete(b.inflight, id)
	delete(b.readerOf, id)
	b.records = append(b.records, cvSettlementRecord{id: id, kind: kind})
	b.mu.Unlock()
}

func (b *cvBroker) settlementKinds(id string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var kinds []string
	for _, rec := range b.records {
		if rec.id == id {
			kinds = append(kinds, rec.kind)
		}
	}
	return kinds
}

func (b *cvBroker) pendingIDs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	ids := make([]string, 0, len(b.pending))
	for _, d := range b.pending {
		ids = append(ids, d.id)
	}
	return ids
}

func (b *cvBroker) inflightCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.inflight)
}

func (b *cvBroker) NewReader(ctx context.Context, sub eventadapter.Subscription) (eventadapter.Reader, error) {
	call := b.newReaders.Add(1)
	if b.newReaderErr != nil {
		if err := b.newReaderErr(call); err != nil {
			return nil, err
		}
	}
	var inner eventadapter.Reader
	if b.onNewReader != nil {
		inner = b.onNewReader(call, sub)
	}
	if inner == nil {
		inner = &cvBrokerReader{b: b, topic: sub.Topic}
	}
	b.active.Add(1)
	for {
		cur := b.active.Load()
		max := b.maxActive.Load()
		if cur <= max || b.maxActive.CompareAndSwap(max, cur) {
			break
		}
	}
	return &cvTrackedReader{Reader: inner, b: b}, nil
}

// cvTrackedReader는 활성 Reader 수와 Close 횟수를 집계합니다.
type cvTrackedReader struct {
	eventadapter.Reader
	b *cvBroker
}

func (r *cvTrackedReader) Close(ctx context.Context) error {
	err := r.Reader.Close(ctx)
	r.b.closeCalls.Add(1)
	r.b.active.Add(-1)
	return err
}

// cvBrokerReader는 브로커의 pending 큐에서 순서대로 전달합니다.
type cvBrokerReader struct {
	b      *cvBroker
	topic  string
	closed atomic.Bool
}

func (r *cvBrokerReader) Read(ctx context.Context) (eventadapter.Delivery, error) {
	r.b.readCalls.Add(1)
	for {
		r.b.mu.Lock()
		if len(r.b.pending) > 0 {
			d := r.b.pending[0]
			r.b.pending = r.b.pending[1:]
			r.b.inflight[d.id] = d
			r.b.readerOf[d.id] = r
			r.b.mu.Unlock()
			return d, nil
		}
		wake := r.b.wake
		if wake == nil {
			wake = make(chan struct{})
			r.b.wake = wake
		}
		r.b.mu.Unlock()

		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (r *cvBrokerReader) Close(context.Context) error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	r.b.mu.Lock()
	// 이 리더가 전달했지만 아직 확인되지 않은 메시지를 다시 큐에 올립니다.
	var requeued []*cvDelivery
	for id, d := range r.b.inflight {
		if r.b.readerOf[id] == r {
			requeued = append(requeued, d)
			delete(r.b.inflight, id)
			delete(r.b.readerOf, id)
		}
	}
	if len(requeued) > 0 {
		r.b.pending = append(requeued, r.b.pending...)
		r.b.notifyLocked()
	}
	r.b.mu.Unlock()
	return nil
}

// cvErrorReader는 Read가 항상 오류를 반환하는 리더입니다.
type cvErrorReader struct {
	closeErr error
	reads    atomic.Int32
	closes   atomic.Int32
}

func (r *cvErrorReader) Read(context.Context) (eventadapter.Delivery, error) {
	r.reads.Add(1)
	return nil, errors.New("fake platform read failure")
}

func (r *cvErrorReader) Close(context.Context) error {
	r.closes.Add(1)
	return r.closeErr
}

// cvQueueReader는 미리 넣은 전달을 순서대로 내보내고, 소진 뒤에는 ctx를 기다립니다.
type cvQueueReader struct {
	mu       sync.Mutex
	queue    []*cvDelivery
	reads    atomic.Int32
	closes   atomic.Int32
	closeErr error
	readErr  error
	closed   atomic.Bool
}

func cvNewQueueReader(deliveries ...*cvDelivery) *cvQueueReader {
	return &cvQueueReader{queue: append([]*cvDelivery(nil), deliveries...)}
}

func (r *cvQueueReader) Enqueue(d *cvDelivery) {
	r.mu.Lock()
	r.queue = append(r.queue, d)
	r.mu.Unlock()
}

func (r *cvQueueReader) Read(ctx context.Context) (eventadapter.Delivery, error) {
	r.reads.Add(1)
	r.mu.Lock()
	if len(r.queue) > 0 {
		d := r.queue[0]
		r.queue = r.queue[1:]
		r.mu.Unlock()
		return d, nil
	}
	readErr := r.readErr
	r.mu.Unlock()
	if readErr != nil {
		return nil, readErr
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r *cvQueueReader) Close(context.Context) error {
	if r.closed.CompareAndSwap(false, true) {
		r.closes.Add(1)
	}
	return r.closeErr
}

// cvNewRuntime는 가짜 플랫폼을 생산 연결로 사용하는 Runtime을 만듭니다.
func cvNewRuntime(t *testing.T, broker eventadapter.Factory, opts configuration.EventOptions, handler func() error) *Runtime {
	t.Helper()
	registry := NewRegistry()
	if err := registry.Register("cv-topic", (*runtimeTestController).Handle); err != nil {
		t.Fatalf("register: %v", err)
	}
	setRuntimeTestHandler(registry, handler)
	inv := invoker.NewInvoker(container.New())
	factory := NewPlatformFactory(broker, opts)
	return NewRuntime(registry, factory, inv, nil)
}

func cvWaitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		select {
		case <-time.After(5 * time.Millisecond):
		case <-t.Context().Done():
			t.Fatalf("wait canceled: %s", msg)
		}
	}
	t.Fatalf("timed out waiting for: %s", msg)
}

func cvStopWithin(t *testing.T, rt *Runtime, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_ = rt.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("Runtime.Stop did not return within the bound")
	}
}

// A1: 정상 소비는 메시지당 정확히 한 번 Ack, Nack 없음.
func TestConvergence_A1_AckExactlyOnceOnSuccess(t *testing.T) {
	broker := cvNewBroker(t)
	msg := cvNewDelivery("a1", []byte("hello"))
	broker.Publish(msg)

	var calls atomic.Int32
	rt := cvNewRuntime(t, broker, configuration.EventOptions{SettlementTimeout: time.Second}, func() error {
		calls.Add(1)
		return nil
	})
	rt.Start(context.Background())
	defer func() { _ = rt.Stop() }()

	cvWaitUntil(t, 2*time.Second, func() bool { return msg.ackCalls.Load() == 1 }, "Ack recorded")
	if got := msg.nackCalls.Load(); got != 0 {
		t.Fatalf("success must not Nack, nack=%d", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls=%d want 1", calls.Load())
	}
	if kinds := broker.settlementKinds("a1"); len(kinds) != 1 || kinds[0] != "ack" {
		t.Fatalf("settlement records=%v want single ack", kinds)
	}
	cvStopWithin(t, rt, 3*time.Second)
	if got := msg.ackCalls.Load(); got != 1 || msg.nackCalls.Load() != 0 {
		t.Fatalf("after stop ack=%d nack=%d (must stay exactly once)", msg.ackCalls.Load(), msg.nackCalls.Load())
	}
	if broker.maxActive.Load() > 1 {
		t.Fatalf("more than one active reader: max=%d", broker.maxActive.Load())
	}
}

// A2: 핸들러 오류는 정확히 한 번 Nack, Ack 없음.
func TestConvergence_A2_NackExactlyOnceOnHandlerError(t *testing.T) {
	broker := cvNewBroker(t)
	msg := cvNewDelivery("a2", []byte("bad"))
	broker.Publish(msg)

	rt := cvNewRuntime(t, broker, configuration.EventOptions{SettlementTimeout: time.Second}, func() error {
		return errors.New("handler boom")
	})
	rt.Start(context.Background())
	defer func() { _ = rt.Stop() }()

	cvWaitUntil(t, 2*time.Second, func() bool { return msg.nackCalls.Load() == 1 }, "Nack recorded")
	if got := msg.ackCalls.Load(); got != 0 {
		t.Fatalf("handler failure must not Ack, ack=%d", got)
	}
	if kinds := broker.settlementKinds("a2"); len(kinds) != 1 || kinds[0] != "nack" {
		t.Fatalf("settlement records=%v want single nack", kinds)
	}
	cvStopWithin(t, rt, 3*time.Second)
	if msg.nackCalls.Load() != 1 || msg.ackCalls.Load() != 0 {
		t.Fatalf("after stop ack=%d nack=%d", msg.ackCalls.Load(), msg.nackCalls.Load())
	}
}

// A3: 취소 시 새 Pull을 멈추고, 在途 핸들러가 끝난 뒤에야 확인을 제출한다.
func TestConvergence_A3_CancelStopsPullsAndSettlesAfterHandler(t *testing.T) {
	broker := cvNewBroker(t)
	msg := cvNewDelivery("a3", []byte("in-flight"))
	broker.Publish(msg)

	handlerStarted := make(chan struct{})
	handlerRelease := make(chan struct{})
	handlerReturned := make(chan struct{})
	var once sync.Once
	handler := func() error {
		once.Do(func() { close(handlerStarted) })
		<-handlerRelease
		close(handlerReturned)
		return nil
	}
	rt := cvNewRuntime(t, broker, configuration.EventOptions{SettlementTimeout: 2 * time.Second}, handler)

	ctx, cancel := context.WithCancel(context.Background())
	rt.Start(ctx)

	select {
	case <-handlerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}

	// 핸들러 실행 중 취소.
	cancel()
	// 취소 직후에는 확인이 나가면 안 된다.
	select {
	case <-msg.ackStarted:
		t.Fatal("Ack started while the handler was still blocked")
	case <-time.After(80 * time.Millisecond):
	}
	if got := broker.readCalls.Load(); got != 1 {
		t.Fatalf("cancel must not trigger a new Read, reads=%d", got)
	}

	close(handlerRelease)
	select {
	case <-handlerReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after release")
	}
	select {
	case <-msg.ackStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Ack was not submitted after handler completion")
	}
	cvWaitUntil(t, 2*time.Second, func() bool { return msg.ackCalls.Load() == 1 }, "ack completion")

	cvStopWithin(t, rt, 3*time.Second)
	if got := broker.readCalls.Load(); got != 1 {
		t.Fatalf("no new pull may happen after cancel, reads=%d", got)
	}
	if msg.ackCalls.Load() != 1 || msg.nackCalls.Load() != 0 {
		t.Fatalf("unexpected settlement ack=%d nack=%d", msg.ackCalls.Load(), msg.nackCalls.Load())
	}
}

// A4: 확인이结算超时로 막히면 해당 확인은 포기되고, 메시지는 재전달되어
// 새 런타임에서 다시 처리/확인된다.
func TestConvergence_A4_SettlementTimeoutRedeliversAfterRestart(t *testing.T) {
	broker := cvNewBroker(t)
	msg := cvNewDelivery("a4", []byte("hung-ack"))
	msg.blockAckOnce.Store(true)
	broker.Publish(msg)

	var handlerCalls atomic.Int32
	handler := func() error {
		handlerCalls.Add(1)
		return nil
	}
	opts := configuration.EventOptions{
		SettlementTimeout: 80 * time.Millisecond,
		ConsumerRetry: configuration.ConsumerRetryOptions{
			InitialDelay: time.Millisecond,
			MaxDelay:     2 * time.Millisecond,
			Multiplier:   1,
			Jitter:       0,
			MaxAttempts:  0,
		},
	}

	rt1 := cvNewRuntime(t, broker, opts, handler)
	rt1.Start(context.Background())
	select {
	case <-msg.ackStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first Ack did not start")
	}
	//停机과 결합: Stop은 settlement timeout을 기다린 뒤 한정된 시간 안에 반환해야 한다.
	cvStopWithin(t, rt1, 5*time.Second)

	if got := msg.ackCalls.Load(); got != 1 {
		t.Fatalf("timed-out settlement must be attempted exactly once on rt1, ackCalls=%d", got)
	}
	if msg.nackCalls.Load() != 0 {
		t.Fatalf("timeout path must not Nack, nack=%d", msg.nackCalls.Load())
	}
	if ids := broker.pendingIDs(); len(ids) != 1 || ids[0] != "a4" {
		t.Fatalf("unconfirmed message must be requeued for redelivery, pending=%v", ids)
	}
	if handlerCalls.Load() != 1 {
		t.Fatalf("rt1 handler calls=%d want 1", handlerCalls.Load())
	}

	// "재시작": 같은 가짜 플랫폼을 쓰는 새 런타임이 같은 메시지를 다시 읽는다.
	rt2 := cvNewRuntime(t, broker, opts, handler)
	rt2.Start(context.Background())
	defer func() { _ = rt2.Stop() }()

	cvWaitUntil(t, 3*time.Second, func() bool { return msg.ackCalls.Load() == 2 }, "redelivered Ack")
	if handlerCalls.Load() != 2 {
		t.Fatalf("redelivered message must be handled again, calls=%d", handlerCalls.Load())
	}
	if msg.nackCalls.Load() != 0 {
		t.Fatalf("redelivery success must Ack only, nack=%d", msg.nackCalls.Load())
	}
	if broker.inflightCount() != 0 {
		t.Fatalf("all deliveries must settle, inflight=%d", broker.inflightCount())
	}
	cvStopWithin(t, rt2, 3*time.Second)
	if msg.ackCalls.Load() != 2 {
		t.Fatalf("no extra settlement after restart drain, ackCalls=%d", msg.ackCalls.Load())
	}
}

// A5: 읽기端이 연속 오류를 반환하면 정책대로 간격이 증가하며 재연결되고,
// 복구 후 메시지가 소비되며 동시에 활성 Reader는 항상 하나다.
func TestConvergence_A5_BackoffGrowsAndSingleActiveReader(t *testing.T) {
	broker := cvNewBroker(t)
	good := cvNewDelivery("a5", []byte("recovered"))
	var scriptCall atomic.Int32
	broker.onNewReader = func(call int32, _ eventadapter.Subscription) eventadapter.Reader {
		switch scriptCall.Add(1) {
		case 1, 2, 3, 4:
			return &cvErrorReader{}
		default:
			q := cvNewQueueReader(good)
			return q
		}
	}
	opts := configuration.EventOptions{
		SettlementTimeout: time.Second,
		ConsumerRetry: configuration.ConsumerRetryOptions{
			InitialDelay: 20 * time.Millisecond,
			MaxDelay:     200 * time.Millisecond,
			Multiplier:   2,
			Jitter:       0,
			MaxAttempts:  0,
		},
	}
	rt := cvNewRuntime(t, broker, opts, func() error { return nil })

	var recorded []time.Duration
	var recMu sync.Mutex
	rt.jitterDelay = func(d time.Duration, _ float64) time.Duration { return d }
	rt.waitRetry = func(ctx context.Context, delay time.Duration) bool {
		recMu.Lock()
		recorded = append(recorded, delay)
		recMu.Unlock()
		return waitForRetry(ctx, delay)
	}

	rt.Start(context.Background())
	defer func() { _ = rt.Stop() }()

	cvWaitUntil(t, 3*time.Second, func() bool { return good.ackCalls.Load() == 1 }, "recovered message Ack")
	cvStopWithin(t, rt, 3*time.Second)

	recMu.Lock()
	got := append([]time.Duration(nil), recorded...)
	recMu.Unlock()
	want := []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 160 * time.Millisecond}
	if len(got) != len(want) {
		t.Fatalf("backoff waits=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backoff sequence=%v want %v (intervals must grow per reconnect episode)", got, want)
		}
	}
	if broker.newReaders.Load() != 5 {
		t.Fatalf("new readers=%d want 5 (initial + 4 reconnects)", broker.newReaders.Load())
	}
	if broker.maxActive.Load() != 1 {
		t.Fatalf("concurrent active readers observed: max=%d want 1", broker.maxActive.Load())
	}
	if good.ackCalls.Load() != 1 {
		t.Fatalf("recovered message ack=%d want 1", good.ackCalls.Load())
	}
}

// A6: 재연결 백오프 대기 중 취소되면 새 Reader를 시작하지 않고 Stop이 한정 시간 안에 끝난다.
func TestConvergence_A6_CancelDuringReconnectBackoffStopsWithoutNewReader(t *testing.T) {
	broker := cvNewBroker(t)
	broker.onNewReader = func(int32, eventadapter.Subscription) eventadapter.Reader {
		return &cvErrorReader{}
	}
	opts := configuration.EventOptions{
		ConsumerRetry: configuration.ConsumerRetryOptions{
			InitialDelay: time.Hour, // 대기 자체는 테스트가 ctx로 해제한다
			MaxDelay:     time.Hour,
			Multiplier:   1,
			MaxAttempts:  0,
		},
	}
	rt := cvNewRuntime(t, broker, opts, func() error { return nil })

	entered := make(chan struct{}, 1)
	rt.waitRetry = func(ctx context.Context, _ time.Duration) bool {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return false
	}

	rt.Start(context.Background())
	defer func() { _ = rt.Stop() }()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect backoff did not start")
	}
	if builds := broker.newReaders.Load(); builds != 1 {
		t.Fatalf("only the initial reader may exist during backoff, builds=%d", builds)
	}

	cvStopWithin(t, rt, 3*time.Second)

	if builds := broker.newReaders.Load(); builds != 1 {
		t.Fatalf("cancel during backoff must not start another reader, builds=%d", builds)
	}
	if broker.closeCalls.Load() < 1 {
		t.Fatal("the failed initial reader must be closed during the read-error teardown")
	}
}

// cvCloseFailReader는 Read가 컨텍스트를 기다리고 Close가 항상 오류를 반환합니다.
type cvCloseFailReader struct {
	cause   error
	started chan struct{}
	once    sync.Once
	closes  atomic.Int32
}

func (r *cvCloseFailReader) Read(ctx context.Context) (*Message, error) {
	r.once.Do(func() { close(r.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r *cvCloseFailReader) Close() error {
	r.closes.Add(1)
	return r.cause
}

var cvErrTopicCloseFailed = errors.New("cv topic close failed")

type cvMultiTopicFactory struct {
	bad  Reader
	good Reader
}

func (f cvMultiTopicFactory) Build(reg Registration) (Reader, error) {
	if reg.Topic == "cv-bad-topic" {
		return f.bad, nil
	}
	return f.good, nil
}

// A7 (런타임 내 다중 구독): 한 구독의 Reader 정리 실패가 히스토리에 기록되고
// 다른 구독의 정상 종료를 막지 않으며 Stop은 오류를 반환한다.
func TestConvergence_A7_RuntimeCleanupFailureIsolatedBetweenTopics(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register("cv-bad-topic", (*runtimeTestController).Handle); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register("cv-good-topic", (*runtimeTestController).Handle); err != nil {
		t.Fatal(err)
	}
	bad := &cvCloseFailReader{cause: cvErrTopicCloseFailed, started: make(chan struct{})}
	good := &cvCloseFailReader{started: make(chan struct{})}
	rt := NewRuntime(registry, cvMultiTopicFactory{bad: bad, good: good}, newRuntimeInvoker(t), nil,
		configuration.CleanupErrorHistoryOptions{MaxEntries: 8})

	rt.Start(context.Background())

	select {
	case <-bad.started:
	case <-time.After(2 * time.Second):
		t.Fatal("bad topic reader did not start reading")
	}
	select {
	case <-good.started:
	case <-time.After(2 * time.Second):
		t.Fatal("good topic reader did not start reading")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- rt.Stop() }()
	select {
	case err := <-stopDone:
		if !errors.Is(err, cvErrTopicCloseFailed) {
			t.Fatalf("Stop must preserve the cleanup failure, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return while one reader cleanup failed")
	}
	if got := bad.closes.Load(); got != 1 {
		t.Fatalf("failing reader closes=%d want 1", got)
	}
	if got := good.closes.Load(); got != 1 {
		t.Fatalf("healthy reader must still close once, closes=%d", got)
	}
}

// Message 수준에서도 Ack/Nack 교차 호출과 중복 제출이 불가능함을 확인합니다.
func TestConvergence_MessageSettlesExactlyOnce(t *testing.T) {
	var acks, nacks atomic.Int32
	m := &Message{EventName: "t", Payload: []byte("x")}
	m.SetAckHandler(func() error { acks.Add(1); return nil })
	m.SetNackHandler(func() error { nacks.Add(1); return nil })

	if err := m.Ack(); err != nil {
		t.Fatal(err)
	}
	if err := m.Nack(); err != nil {
		t.Fatal(err)
	}
	if err := m.Ack(); err != nil {
		t.Fatal(err)
	}
	if acks.Load() != 1 || nacks.Load() != 0 {
		t.Fatalf("message must settle once via the first outcome: ack=%d nack=%d", acks.Load(), nacks.Load())
	}
}
