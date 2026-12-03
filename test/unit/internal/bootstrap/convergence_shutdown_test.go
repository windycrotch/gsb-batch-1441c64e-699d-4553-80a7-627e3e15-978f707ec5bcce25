package bootstrap

import (
	"context"
	"errors"
	"testing"
	"time"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	"github.com/NARUBROWN/spine/internal/event/consumer"
	"github.com/NARUBROWN/spine/pkg/boot"
)

// A7: 한 소비자 Reader의 정리 실패는 소비자 에러 히스토리(Stop 반환 오류)에
// 기록되고, 다른 소비자의 정상 종료를 막지 않으며 RunContext 전체는 반환된다.
func TestConvergence_A7_CleanupFailureIsolatedBetweenConsumers(t *testing.T) {
	cause := errors.New("bad consumer reader close failed")

	badStarted := make(chan struct{})
	goodStarted := make(chan struct{})
	badReader := &eventReaderStub{closeErr: cause, started: badStarted}
	goodReader := &eventReaderStub{started: goodStarted}

	registry := consumer.NewRegistry()
	if err := registry.Register("orders", (*testController).Consume); err != nil {
		t.Fatalf("register consumer: %v", err)
	}

	readerFactory := func(r *eventReaderStub) eventFactoryStub {
		return eventFactoryStub{
			consume: true,
			reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
				return r, nil
			},
		}
	}

	cfg := Config{
		Constructors:     []any{func() *testController { return &testController{} }},
		ConsumerRegistry: registry,
		EventAdapters: []EventAdapterBinding{
			{
				Name:    "bad-consumer",
				Factory: readerFactory(badReader),
				Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{MaxAttempts: 1}},
			},
			{
				Name:    "good-consumer",
				Factory: readerFactory(goodReader),
				Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{MaxAttempts: 1}},
			},
		},
		ShutdownTimeout: 5 * time.Second,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunContext(ctx, cfg)
	}()

	waitBootstrapSignal(t, badStarted, "bad consumer did not start reading")
	waitBootstrapSignal(t, goodStarted, "good consumer did not start reading")

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, cause) {
			t.Fatalf("RunContext error must preserve the cleanup cause %v, got %v", cause, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunContext did not return after cancel")
	}

	if got := badReader.closes.Load(); got != 1 {
		t.Fatalf("failing consumer reader closes=%d want 1", got)
	}
	if got := goodReader.closes.Load(); got != 1 {
		t.Fatalf("healthy consumer reader must still close once, closes=%d", got)
	}
}

func waitBootstrapSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal(msg)
	}
}
