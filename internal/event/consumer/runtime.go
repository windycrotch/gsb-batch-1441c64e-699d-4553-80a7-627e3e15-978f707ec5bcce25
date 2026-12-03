package consumer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	validation "github.com/NARUBROWN/spine/contract/validator"
	"github.com/NARUBROWN/spine/internal/configuration"
	"github.com/NARUBROWN/spine/internal/event/cleanup"
	eventresolver "github.com/NARUBROWN/spine/internal/event/consumer/resolver"
	"github.com/NARUBROWN/spine/internal/invoker"
)

type runnerFactory interface {
	Build(reg Registration) (Reader, error)
}

type contextRunnerFactory interface {
	BuildContext(context.Context, Registration) (Reader, error)
}

type Runtime struct {
	registry          *Registry
	factory           runnerFactory
	invoker           *invoker.Invoker
	argumentResolvers []eventresolver.ArgumentResolver
	lifecycleMu       sync.Mutex
	prepared          map[string]Reader
	cleanupMu         sync.Mutex
	cleanupOnce       sync.Once
	cleanupErr        error
	cleanupHistory    cleanup.History
	workers           sync.WaitGroup
	started           bool
	stopped           bool
	stopOnce          sync.Once
	doneOnce          sync.Once
	cancel            context.CancelFunc
	errChan           chan error
	done              chan struct{}
	waitRetry         func(context.Context, time.Duration) bool
	jitterDelay       func(time.Duration, float64) time.Duration
}

const (
	consumerReadRetryInitialDelay = 100 * time.Millisecond
	consumerReadRetryMaxDelay     = 5 * time.Second
)

// TransportRetryPolicy는 브로커 전송 오류가 발생한 뒤 Reader를 다시 생성하는 방식을 제어합니다.
// 핸들러 실패는 이 정책과 별개로 메시지 ACK/NACK에 따라 처리됩니다.
type TransportRetryPolicy struct {
	InitialDelay time.Duration
	MaxDelay     time.Duration
	Multiplier   float64
	Jitter       float64
	MaxAttempts  int
}

type retryPolicyProvider interface {
	ConsumerRetryPolicy() TransportRetryPolicy
}

type startupValidator interface {
	ValidateStartup(context.Context, Registration) error
}

func NewTransportRetryPolicy(initialDelay, maxDelay time.Duration, multiplier, jitter float64, maxAttempts int) TransportRetryPolicy {
	policy := TransportRetryPolicy{
		InitialDelay: initialDelay,
		MaxDelay:     maxDelay,
		Multiplier:   multiplier,
		Jitter:       jitter,
		MaxAttempts:  maxAttempts,
	}
	if policy.InitialDelay == 0 {
		policy.InitialDelay = consumerReadRetryInitialDelay
	}
	if policy.MaxDelay == 0 {
		policy.MaxDelay = consumerReadRetryMaxDelay
	}
	if policy.Multiplier == 0 {
		policy.Multiplier = 2
	}
	if policy.Jitter == 0 {
		policy.Jitter = 0.2
	}
	return policy
}

func NewRuntime(registry *Registry, factory runnerFactory, handlerInvoker *invoker.Invoker, validator validation.Validator, history ...configuration.CleanupErrorHistoryOptions) *Runtime {
	if registry == nil {
		panic("consumer: registry cannot be nil")
	}
	if factory == nil {
		panic("consumer: factory cannot be nil")
	}
	if handlerInvoker == nil {
		panic("consumer: invoker cannot be nil")
	}

	return &Runtime{
		registry:          registry,
		factory:           factory,
		invoker:           handlerInvoker,
		argumentResolvers: ArgumentResolvers(validator),
		errChan:           make(chan error, max(1, len(registry.Registrations()))),
		done:              make(chan struct{}),
		waitRetry:         waitForRetry,
		jitterDelay:       jitteredDelay,
		cleanupHistory:    cleanup.NewHistory(history...),
	}
}

func (r *Runtime) retryPolicy() TransportRetryPolicy {
	if provider, ok := r.factory.(retryPolicyProvider); ok {
		return provider.ConsumerRetryPolicy()
	}
	return NewTransportRetryPolicy(0, 0, 0, 0, 0)
}

// Errors는 런타임 내부에서 발생한 치명적 에러를 전달받기 위한 채널입니다.
// 치명적 에러로 중단할 때는 에러를 먼저 채널에 기록한 뒤 Done을 닫습니다.
// Errors와 Done을 함께 기다리는 호출자는 Done을 관찰한 경우 Errors를 한 번 더
// 확인해야 합니다. 채널은 close되지 않습니다.
func (r *Runtime) Errors() <-chan error {
	return r.errChan
}

func (r *Runtime) Done() <-chan struct{} {
	return r.done
}

func (r *Runtime) Start(ctx context.Context) {
	r.lifecycleMu.Lock()
	if r.started || r.stopped {
		r.lifecycleMu.Unlock()
		return
	}
	ctx, r.cancel = context.WithCancel(ctx)
	r.started = true
	registrations := r.registry.Registrations()
	r.workers.Add(len(registrations))
	for _, registration := range registrations {
		log.Printf("[Event Consumer] Starting consumer for topic '%s'", registration.Topic)
		initial := r.prepared[registration.Topic]
		delete(r.prepared, registration.Topic)
		go func(reg Registration, initial Reader) {
			defer r.workers.Done()
			r.runConsumer(ctx, reg, initial)
		}(registration, initial)
	}
	r.lifecycleMu.Unlock()
	go func() {
		r.workers.Wait()
		r.finish()
	}()
}

// reconnectBackoff는 한 소비 워커가 연속으로 겪는 세션 실패(읽기 오류,
// ACK/NACK 실패 또는 리더 무효화) 사이의 재연결 지연을 누적합니다.
// 정상적인 전달 한 건이 확인까지 끝나면 초기 지연으로 되돌립니다.
// 이 상태는 워커 고루틴 하나에서만 접근하므로 별도 동기화가 필요 없습니다.
type reconnectBackoff struct {
	delay time.Duration
}

func newReconnectBackoff(policy TransportRetryPolicy) *reconnectBackoff {
	return &reconnectBackoff{delay: policy.InitialDelay}
}

func (b *reconnectBackoff) reset(policy TransportRetryPolicy) {
	b.delay = policy.InitialDelay
}

func (b *reconnectBackoff) advance(policy TransportRetryPolicy) {
	b.delay = nextRetryDelay(b.delay, policy)
}

// runConsumer는 구독 하나의 읽기 -> 핸들러 -> Ack/Nack 직렬 파이프라인을 실행합니다.
// 컨텍스트가 취소되면 새 메시지를 읽지 않고, 이미 읽은 전달은 핸들러와 확인이
// 끝날 때까지 기다린 뒤 종료합니다. 재연결 대기 중 취소되면 새 Reader를 만들지 않습니다.
func (r *Runtime) runConsumer(ctx context.Context, reg Registration, initial Reader) {
	reader := initial
	defer func() {
		if reader != nil {
			_ = r.closeReader(reader)
		}
	}()

	if ctx.Err() != nil {
		return
	}

	retryPolicy := r.retryPolicy()
	backoff := newReconnectBackoff(retryPolicy)

	if reader == nil {
		var ok bool
		reader, ok = r.acquireReader(ctx, reg, retryPolicy, nil, true, "initialization")
		if !ok {
			return
		}
	}

	for {
		// 취소가 확정된 뒤에는 select default의 임의 선택 없이 즉시 종료하여,
		// 취소 이후 새 Pull(Read)이 플랫폼으로 나가지 않게 합니다.
		if err := ctx.Err(); err != nil {
			return
		}

		msg, err := reader.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[Event Consumer] Transport read failed (topic=%s): %v", reg.Topic, err)
			r.discardReader(reader)
			reader = nil
			next, ok := r.reconnectReader(ctx, reg, retryPolicy, backoff, err, "reconnect")
			if !ok {
				return
			}
			reader = next
			continue
		}

		// 이 시점의 msg는 이미 플랫폼에서 전달된 in-flight 메시지입니다.
		// 핸들러가 끝날 때까지 기다린 뒤 결과에 따라 정확히 한 번만 확인합니다.
		executionErr := r.executeMessage(ctx, reg, msg)
		if executionErr != nil {
			log.Printf(
				"[Event Consumer] Handler execution failed (%s): %v",
				reg.Topic,
				executionErr,
			)
			// 핸들러 실패 시 NACK. Message의 settleOnce가 Ack와의 교차 호출도 막습니다.
			if nackErr := msg.Nack(); nackErr != nil {
				r.logSettlementFailure("NACK", reg.Topic, nackErr)
				// 실패한 전달을 다시 읽기 위해 reader 세션을 폐기하고 백오프 후 재생성합니다.
				r.discardReader(reader)
				reader = nil
				next, ok := r.reconnectReader(ctx, reg, retryPolicy, backoff, nackErr, "reconnect")
				if !ok {
					return
				}
				reader = next
				continue
			}
			// NACK이 플랫폼에 수락된 경우 현재 세션은 건강합니다.
			backoff.reset(retryPolicy)
			continue
		}

		// 핸들러 성공 시 ACK
		if ackErr := msg.Ack(); ackErr != nil {
			r.logSettlementFailure("ACK", reg.Topic, ackErr)
			// ACK 실패도 같은 offset을 다시 읽게 되므로 세션을 폐기하고
			// 누적 백오프 경계를 적용해 재연결합니다.
			r.discardReader(reader)
			reader = nil
			next, ok := r.reconnectReader(ctx, reg, retryPolicy, backoff, ackErr, "reconnect")
			if !ok {
				return
			}
			reader = next
			continue
		}

		// 확인까지 성공한 정상 주기입니다. 재연결 백오프를 초기화합니다.
		backoff.reset(retryPolicy)
	}
}

// discardReader는 현재 Reader 세션을 닫고 정리 오류를 히스토리에 기록합니다.
// closeReader는 panic 복구와 오류 기록을 모두 처리합니다.
func (r *Runtime) discardReader(reader Reader) {
	_ = r.closeReader(reader)
}

func (r *Runtime) logSettlementFailure(kind, topic string, err error) {
	// ErrReaderInvalidated는 다음 offset을 읽기 전 세션을 재생성하라는 정상 신호입니다.
	if errors.Is(err, ErrReaderInvalidated) {
		return
	}
	log.Printf("[Event Consumer] %s failed (%s): %v", kind, topic, err)
}

// reconnectReader는 세션 실패 뒤 설정된 정책에 따라 백오프를 기다리고 Reader를
// 다시 생성합니다. backoff는 호출 간 지연을 누적해 연속 실패 시 재연결 간격이
// 증가하도록 합니다. ctx가 취소되면 대기/생성 중단 후 false를 반환하며
// 취소 뒤 새 Reader를 시작하지 않습니다.
func (r *Runtime) reconnectReader(
	ctx context.Context,
	reg Registration,
	policy TransportRetryPolicy,
	backoff *reconnectBackoff,
	lastErr error,
	stage string,
) (Reader, bool) {
	if err := ctx.Err(); err != nil {
		return nil, false
	}
	for attempts := 1; ; attempts++ {
		if policy.MaxAttempts > 0 && attempts > policy.MaxAttempts {
			runtimeErr := fmt.Errorf("[Event Consumer] Transport %s attempts exhausted (topic=%s attempts=%d): %w", stage, reg.Topic, policy.MaxAttempts, lastErr)
			r.forwardError(runtimeErr)
			r.initiateStop()
			return nil, false
		}
		delay := r.jitterDelay(backoff.delay, policy.Jitter)
		if !r.waitRetry(ctx, delay) {
			return nil, false
		}
		reader, err := r.buildReader(ctx, reg)
		backoff.advance(policy)
		if err == nil {
			return reader, true
		}
		if permanentFactoryError(err) {
			r.forwardError(err)
			r.initiateStop()
			return nil, false
		}
		lastErr = err
		log.Printf("[Event Consumer] Transport %s failed (topic=%s attempt=%d): %v", stage, reg.Topic, attempts, err)
	}
}

func (r *Runtime) acquireReader(
	ctx context.Context,
	reg Registration,
	policy TransportRetryPolicy,
	lastErr error,
	buildImmediately bool,
	stage string,
) (Reader, bool) {
	select {
	case <-ctx.Done():
		return nil, false
	default:
	}
	if buildImmediately {
		reader, err := r.buildReader(ctx, reg)
		if err == nil {
			return reader, true
		}
		if permanentFactoryError(err) {
			r.forwardError(err)
			r.initiateStop()
			return nil, false
		}
		lastErr = err
		log.Printf("[Event Consumer] Transport %s failed (topic=%s): %v", stage, reg.Topic, err)
	}

	delay := policy.InitialDelay
	for attempts := 1; ; attempts++ {
		if policy.MaxAttempts > 0 && attempts > policy.MaxAttempts {
			runtimeErr := fmt.Errorf("[Event Consumer] Transport %s attempts exhausted (topic=%s attempts=%d): %w", stage, reg.Topic, policy.MaxAttempts, lastErr)
			r.forwardError(runtimeErr)
			r.initiateStop()
			return nil, false
		}
		if !r.waitRetry(ctx, r.jitterDelay(delay, policy.Jitter)) {
			return nil, false
		}
		reader, err := r.buildReader(ctx, reg)
		delay = nextRetryDelay(delay, policy)
		if err == nil {
			return reader, true
		}
		if permanentFactoryError(err) {
			r.forwardError(err)
			r.initiateStop()
			return nil, false
		}
		lastErr = err
		log.Printf("[Event Consumer] Transport %s failed (topic=%s attempt=%d): %v", stage, reg.Topic, attempts, err)
	}
}

func (r *Runtime) buildReader(ctx context.Context, reg Registration) (Reader, error) {
	var reader Reader
	var err error
	if factory, ok := r.factory.(contextRunnerFactory); ok {
		reader, err = factory.BuildContext(ctx, reg)
	} else {
		reader, err = r.factory.Build(reg)
	}
	if err == nil && reader == nil {
		err = errors.New("consumer factory returned a nil reader")
	}
	if err != nil && reader != nil {
		_ = r.closeReader(reader)
	}
	return reader, err
}

func (r *Runtime) forwardError(err error) {
	select {
	case r.errChan <- err:
	default:
		log.Printf("%v (could not forward because the error channel is full)", err)
	}
}

func nextRetryDelay(delay time.Duration, policy TransportRetryPolicy) time.Duration {
	if float64(delay)*policy.Multiplier >= float64(policy.MaxDelay) {
		return policy.MaxDelay
	}
	return time.Duration(float64(delay) * policy.Multiplier)
}

func jitteredDelay(delay time.Duration, jitter float64) time.Duration {
	if jitter <= 0 {
		return delay
	}
	factor := 1 - jitter + rand.Float64()*(2*jitter)
	return max(0, time.Duration(float64(delay)*factor))
}

func waitForRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *Runtime) Validate() error {
	for _, reg := range r.registry.Registrations() {
		reader, err := r.buildValidationReader(context.Background(), reg)
		if err != nil {
			return fmt.Errorf("Consumer initialization failed (%s): %w", reg.Topic, err)
		}
		if err := reader.Close(); err != nil {
			return fmt.Errorf("Consumer shutdown failed (%s): %w", reg.Topic, err)
		}
	}
	return nil
}

// ValidateWithRetry verifies that every configured reader can be created before
// an ingress listener is exposed. Unlike Validate, transient build failures use
// the configured ConsumerRetry policy and can be interrupted by ctx.
func (r *Runtime) ValidateWithRetry(ctx context.Context) error {
	return r.validateWithRetry(ctx, false)
}

// PrepareWithRetry는 준비한 Reader를 보관하며 Start가 같은 연결을 이어받습니다.
func (r *Runtime) PrepareWithRetry(ctx context.Context) error { return r.validateWithRetry(ctx, true) }

func (r *Runtime) validateWithRetry(ctx context.Context, retain bool) (resultErr error) {
	if retain {
		r.lifecycleMu.Lock()
		defer r.lifecycleMu.Unlock()
		if r.started || r.stopped || len(r.prepared) > 0 {
			return eventadapter.ErrInvalidState
		}
	}
	acquired := make(map[string]Reader)
	defer func() {
		if resultErr != nil {
			for _, reader := range acquired {
				resultErr = errors.Join(resultErr, r.closeReader(reader))
			}
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	policy := r.retryPolicy()
	for _, reg := range r.registry.Registrations() {
		reader, err := r.buildValidationReader(ctx, reg)
		delay := policy.InitialDelay
		for retries := 1; err != nil; retries++ {
			if permanentFactoryError(err) {
				return err
			}
			if policy.MaxAttempts > 0 && retries > policy.MaxAttempts {
				return fmt.Errorf("Consumer initialization retries exhausted (%s retries=%d): %w", reg.Topic, policy.MaxAttempts, err)
			}
			if !r.waitRetry(ctx, r.jitterDelay(delay, policy.Jitter)) {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return fmt.Errorf("Consumer initialization canceled (%s): %w", reg.Topic, ctxErr)
				}
				return fmt.Errorf("Consumer initialization retry interrupted (%s): %w", reg.Topic, err)
			}
			reader, err = r.buildValidationReader(ctx, reg)
			delay = nextRetryDelay(delay, policy)
		}
		if retain {
			acquired[reg.Topic] = reader
		} else if err := r.closeReader(reader); err != nil {
			return fmt.Errorf("Consumer shutdown failed (%s): %w", reg.Topic, err)
		}
	}
	if retain {
		r.prepared = acquired
	}
	return nil
}

func (r *Runtime) buildValidationReader(ctx context.Context, reg Registration) (Reader, error) {
	if validator, ok := r.factory.(startupValidator); ok {
		if err := validator.ValidateStartup(ctx, reg); err != nil {
			return nil, err
		}
	}
	return r.buildReader(ctx, reg)
}

func (r *Runtime) Stop() error {
	r.initiateStop()
	r.workers.Wait()
	r.cleanupOnce.Do(func() {
		r.lifecycleMu.Lock()
		prepared := r.prepared
		r.prepared = nil
		r.lifecycleMu.Unlock()
		for _, reader := range prepared {
			_ = r.closeReader(reader)
		}
		r.cleanupMu.Lock()
		r.cleanupErr = r.cleanupHistory.Take()
		r.cleanupMu.Unlock()
		r.finish()
	})
	r.cleanupMu.Lock()
	defer r.cleanupMu.Unlock()
	return r.cleanupErr
}

func permanentFactoryError(err error) bool {
	return errors.Is(err, eventadapter.ErrInvalidAdapter) || errors.Is(err, eventadapter.ErrUnsupportedCapability) || errors.Is(err, eventadapter.ErrInvalidState)
}

func (r *Runtime) closeReader(reader Reader) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if cause, ok := recovered.(error); ok {
				err = fmt.Errorf("consumer reader cleanup panicked: %w", cause)
			} else {
				err = fmt.Errorf("consumer reader cleanup panicked: %v", recovered)
			}
		}
		if err != nil {
			r.cleanupMu.Lock()
			r.cleanupHistory.Add(err)
			r.cleanupMu.Unlock()
			log.Printf("[Event Consumer] Reader cleanup failed: %v", err)
		}
	}()
	return reader.Close()
}

func (r *Runtime) initiateStop() {
	r.stopOnce.Do(func() {
		r.lifecycleMu.Lock()
		r.stopped = true
		cancel := r.cancel
		r.lifecycleMu.Unlock()
		if cancel != nil {
			cancel() // 모든 goroutine 중지
		}
	})
}

func (r *Runtime) finish() {
	r.doneOnce.Do(func() {
		r.lifecycleMu.Lock()
		r.stopped = true
		r.lifecycleMu.Unlock()
		close(r.done)
		log.Printf("[Event Consumer] All consumers stopped")
	})
}
