package spine_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NARUBROWN/spine"
	eventadapter "github.com/NARUBROWN/spine/contract/event"
	"github.com/NARUBROWN/spine/pkg/boot"
	handlerspine "github.com/NARUBROWN/spine/pkg/spine"
)

// 이 파일은 공개 App/RunContext 경로에서 가짜 이벤트 플랫폼으로
// 수용 기준 A1, A3, A4를 검증합니다. 내부 런타임 단위 테스트와 별개로
// bootstrap 시작/종료 배선(PrepareWithRetry, Run select, Close 순서)을 통과합니다.

type cvAppDelivery struct {
	id      string
	payload []byte
	plat    *cvAppPlatform
	reader  *cvAppReader

	ackCalls  atomic.Int32
	nackCalls atomic.Int32

	blockFirstAck atomic.Bool
	ackStarted    chan struct{}
	ackOnce       sync.Once

	afterAck func()
}

func cvAppNewDelivery(id string) *cvAppDelivery {
	return &cvAppDelivery{id: id, ackStarted: make(chan struct{})}
}

func (d *cvAppDelivery) Message() eventadapter.Message {
	return eventadapter.Message{EventName: d.id, Payload: append([]byte(nil), d.payload...)}
}

func (d *cvAppDelivery) Ack(ctx context.Context) error {
	d.ackCalls.Add(1)
	d.ackOnce.Do(func() { close(d.ackStarted) })
	if d.blockFirstAck.CompareAndSwap(true, false) {
		// 확인 제출이 settlement ctx에 묶여 시간 초과로 포기되는 상황을 모사합니다.
		<-ctx.Done()
		return ctx.Err()
	}
	d.plat.markSettled(d.id)
	if d.afterAck != nil {
		d.afterAck()
	}
	return nil
}

func (d *cvAppDelivery) Nack(context.Context) error {
	d.nackCalls.Add(1)
	d.plat.markSettled(d.id)
	return nil
}

type cvAppPlatform struct {
	mu       sync.Mutex
	pending  []*cvAppDelivery
	inflight map[string]*cvAppDelivery
	wake     chan struct{}

	newReaders atomic.Int32
	readCalls  atomic.Int32
}

func cvAppNewPlatform() *cvAppPlatform {
	return &cvAppPlatform{inflight: make(map[string]*cvAppDelivery), wake: make(chan struct{})}
}

func (p *cvAppPlatform) Capabilities() eventadapter.Capabilities {
	return eventadapter.Capabilities{ContractVersion: eventadapter.ContractVersion, Consume: true}
}

func (p *cvAppPlatform) NewPublisher(context.Context) (eventadapter.Publisher, error) {
	return cvAppNoopPublisher{}, nil
}

func (p *cvAppPlatform) NewReader(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
	p.newReaders.Add(1)
	return &cvAppReader{plat: p}, nil
}

func (p *cvAppPlatform) Publish(d *cvAppDelivery) {
	d.plat = p
	p.mu.Lock()
	p.pending = append(p.pending, d)
	p.notifyLocked()
	p.mu.Unlock()
}

func (p *cvAppPlatform) markSettled(id string) {
	p.mu.Lock()
	delete(p.inflight, id)
	p.mu.Unlock()
}

func (p *cvAppPlatform) notifyLocked() {
	if p.wake != nil {
		close(p.wake)
		p.wake = nil
	}
}

func (p *cvAppPlatform) pendingContains(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.pending {
		if d.id == id {
			return true
		}
	}
	return false
}

type cvAppNoopPublisher struct{}

func (cvAppNoopPublisher) Publish(context.Context, eventadapter.Message) error { return nil }
func (cvAppNoopPublisher) Close(context.Context) error                         { return nil }

type cvAppReader struct {
	plat   *cvAppPlatform
	closed atomic.Bool
}

func (r *cvAppReader) Read(ctx context.Context) (eventadapter.Delivery, error) {
	r.plat.readCalls.Add(1)
	for {
		r.plat.mu.Lock()
		if len(r.plat.pending) > 0 {
			d := r.plat.pending[0]
			r.plat.pending = r.plat.pending[1:]
			d.reader = r
			r.plat.inflight[d.id] = d
			r.plat.mu.Unlock()
			return d, nil
		}
		wake := r.plat.wake
		if wake == nil {
			wake = make(chan struct{})
			r.plat.wake = wake
		}
		r.plat.mu.Unlock()

		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (r *cvAppReader) Close(context.Context) error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	r.plat.mu.Lock()
	for id, d := range r.plat.inflight {
		if d.reader == r {
			delete(r.plat.inflight, id)
			r.plat.pending = append([]*cvAppDelivery{d}, r.plat.pending...)
		}
	}
	r.plat.notifyLocked()
	r.plat.mu.Unlock()
	return nil
}

type cvAppController struct {
	calls     atomic.Int32
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
}

func (c *cvAppController) Handle(handlerspine.EventCtx) error {
	c.calls.Add(1)
	if c.started != nil {
		c.startOnce.Do(func() { close(c.started) })
	}
	if c.release != nil {
		<-c.release
	}
	return nil
}

func cvAppBuild(t *testing.T, plat *cvAppPlatform, ctrl *cvAppController, opts ...spine.EventAdapterOption) spine.App {
	t.Helper()
	app := spine.New(spine.WithEventAdapter("cv-fake", plat, opts...))
	app.Constructor(func() *cvAppController { return ctrl })
	if err := app.Consumers().Register("cv-topic", (*cvAppController).Handle); err != nil {
		t.Fatalf("register consumer: %v", err)
	}
	return app
}

func cvAppRun(t *testing.T, app spine.App, ctx context.Context) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- app.RunContext(ctx, boot.Options{ShutdownTimeout: 5 * time.Second})
	}()
	return done
}

func cvAppWait(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal(msg)
	}
}

// A1 (공개 경로): 정상 소비 후 App이 정상 종료되고 Ack가 정확히 한 번 기록된다.
func TestAppConvergence_A1_ACKOnceAndCleanShutdown(t *testing.T) {
	plat := cvAppNewPlatform()
	delivery := cvAppNewDelivery("app-a1")
	delivery.payload = []byte(`{"value":"ok"}`)
	plat.Publish(delivery)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctrl := &cvAppController{}
	delivery.afterAck = cancel

	app := cvAppBuild(t, plat, ctrl)
	done := cvAppRun(t, app, ctx)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunContext returned error: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("app did not shut down after the Ack")
	}
	if delivery.ackCalls.Load() != 1 || delivery.nackCalls.Load() != 0 {
		t.Fatalf("settlement ack=%d nack=%d want 1 ack, 0 nack", delivery.ackCalls.Load(), delivery.nackCalls.Load())
	}
	if ctrl.calls.Load() != 1 {
		t.Fatalf("handler calls=%d want 1", ctrl.calls.Load())
	}
}

// A3 (공개 경로): 핸들러 실행 중 취소되면 새 Read가 없고, 핸들러 해제 후 확인이 나간다.
func TestAppConvergence_A3_CancelDuringInFlightHandler(t *testing.T) {
	plat := cvAppNewPlatform()
	delivery := cvAppNewDelivery("app-a3")
	plat.Publish(delivery)

	started := make(chan struct{})
	release := make(chan struct{})
	ctrl := &cvAppController{started: started, release: release}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := cvAppBuild(t, plat, ctrl)
	done := cvAppRun(t, app, ctx)

	cvAppWait(t, started, "handler did not start")
	cancel()

	select {
	case <-delivery.ackStarted:
		t.Fatal("Ack must wait for the blocked handler to finish")
	case <-time.After(120 * time.Millisecond):
	}
	if got := plat.readCalls.Load(); got != 1 {
		t.Fatalf("cancel during handler must not issue new reads, reads=%d", got)
	}

	close(release)
	cvAppWait(t, delivery.ackStarted, "Ack was not submitted after handler release")

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunContext returned error: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("app did not finish graceful shutdown")
	}
	if plat.readCalls.Load() != 1 {
		t.Fatalf("no new pull after cancel, reads=%d", plat.readCalls.Load())
	}
	if delivery.ackCalls.Load() != 1 || delivery.nackCalls.Load() != 0 {
		t.Fatalf("unexpected settlement ack=%d nack=%d", delivery.ackCalls.Load(), delivery.nackCalls.Load())
	}
	if ctrl.calls.Load() != 1 {
		t.Fatalf("handler calls=%d want 1", ctrl.calls.Load())
	}
}

// A4 (공개 경로): 확인 블록이 settlement timeout을 넘으면 첫 App은 확인을 포기하고 종료하고,
// 같은 플랫폼으로 띄운 두 번째 App이 같은 메시지를 재전달받아 처리하고 Ack한다.
func TestAppConvergence_A4_SettlementTimeoutThenRestartRedelivery(t *testing.T) {
	plat := cvAppNewPlatform()
	delivery := cvAppNewDelivery("app-a4")
	delivery.blockFirstAck.Store(true)
	plat.Publish(delivery)

	retry := boot.ConsumerRetryOptions{
		InitialDelay: time.Millisecond,
		MaxDelay:     2 * time.Millisecond,
		Multiplier:   1,
	}
	timeoutOpt := spine.WithEventSettlementTimeout(100 * time.Millisecond)
	retryOpt := spine.WithEventConsumerRetry(retry)

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctrl1 := &cvAppController{}
	app1 := cvAppBuild(t, plat, ctrl1, timeoutOpt, retryOpt)
	done1 := cvAppRun(t, app1, ctx1)

	cvAppWait(t, delivery.ackStarted, "first Ack did not start")
	cancel1()

	select {
	case err := <-done1:
		if err != nil {
			t.Fatalf("first RunContext returned error: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("first app did not stop within the bound")
	}
	if delivery.ackCalls.Load() != 1 {
		t.Fatalf("timed-out Ack must be attempted once on app1, got %d", delivery.ackCalls.Load())
	}
	if !plat.pendingContains("app-a4") {
		t.Fatal("unconfirmed message must be requeued by the fake platform for redelivery")
	}
	if ctrl1.calls.Load() != 1 {
		t.Fatalf("app1 handler calls=%d want 1", ctrl1.calls.Load())
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	delivery.afterAck = cancel2
	ctrl2 := &cvAppController{}
	app2 := cvAppBuild(t, plat, ctrl2, spine.WithEventSettlementTimeout(time.Second), retryOpt)
	done2 := cvAppRun(t, app2, ctx2)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && delivery.ackCalls.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if delivery.ackCalls.Load() != 2 {
		t.Fatalf("restarted app must redeliver and Ack the message, ackCalls=%d", delivery.ackCalls.Load())
	}
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("second RunContext returned error: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("second app did not stop after redelivery Ack")
	}
	if ctrl2.calls.Load() != 1 {
		t.Fatalf("app2 handler calls=%d want 1 (redelivery must run the handler again)", ctrl2.calls.Load())
	}
	if delivery.nackCalls.Load() != 0 {
		t.Fatalf("redelivery success must Ack only, nack=%d", delivery.nackCalls.Load())
	}
}
