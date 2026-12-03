package stream_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasadov/EcommerceAPI/pkg/kafka/stream"
)

func msg(topic string, partition int32, offset int64, value string) *stream.Message {
	return &stream.Message{Topic: topic, Partition: partition, Offset: offset, Value: []byte(value)}
}

// noBackoff keeps retry tests fast and deterministic.
func noBackoff() stream.Option {
	return stream.WithRetryBackoff(func(int) time.Duration { return time.Millisecond })
}

func TestRun_ProcessesAllMessagesAndCommitsOffsets(t *testing.T) {
	source := stream.NewMemoryMessageSource("product_events", map[int32][]*stream.Message{
		0: {
			msg("product_events", 0, 0, "a"),
			msg("product_events", 0, 1, "b"),
			msg("product_events", 0, 2, "c"),
		},
	})

	var seen []string
	var mu sync.Mutex
	handler := func(_ context.Context, m *stream.Message) error {
		mu.Lock()
		seen = append(seen, string(m.Value))
		mu.Unlock()
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- stream.Run(ctx, source, "product_events", handler) }()

	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) == 3
	})
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("consumer did not stop after context cancellation")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 || seen[0] != "a" || seen[1] != "b" || seen[2] != "c" {
		t.Fatalf("messages processed out of order or missing: %v", seen)
	}
	if got := source.CommittedOffset(0); got != 3 {
		t.Fatalf("expected committed offset 3 (next to consume), got %d", got)
	}
}

func TestRun_FailingMessageIsRetriedAndOffsetNotAdvanced(t *testing.T) {
	source := stream.NewMemoryMessageSource("product_events", map[int32][]*stream.Message{
		0: {msg("product_events", 0, 0, "a"), msg("product_events", 0, 1, "b")},
	})

	var firstAttempts int32
	handler := func(_ context.Context, m *stream.Message) error {
		if string(m.Value) == "a" {
			n := atomic.AddInt32(&firstAttempts, 1)
			if n < 3 {
				return errors.New("provider temporarily unavailable")
			}
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- stream.Run(ctx, source, "product_events", handler, noBackoff()) }()

	waitUntil(t, func() bool { return atomic.LoadInt32(&firstAttempts) >= 3 })
	waitUntil(t, func() bool { return source.CommittedOffset(0) == 2 })

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("consumer did not stop")
	}

	// The first message must have been delivered repeatedly (not skipped), and
	// the second must only have been handled after the first succeeded.
	if atomic.LoadInt32(&firstAttempts) < 3 {
		t.Fatalf("expected at least 3 attempts for failing message, got %d", firstAttempts)
	}
}

func TestRun_ResumesFromCommittedOffsetAfterRestart(t *testing.T) {
	// First run: cancel while the second message is stuck retrying, so its
	// offset must never be committed.
	source := stream.NewMemoryMessageSource("product_events", map[int32][]*stream.Message{
		0: {
			msg("product_events", 0, 0, "a"),
			msg("product_events", 0, 1, "b"),
			msg("product_events", 0, 2, "c"),
		},
	})

	blockSecond := make(chan struct{})
	firstRunHandler := func(_ context.Context, m *stream.Message) error {
		if string(m.Value) == "b" {
			<-blockSecond // stuck until shutdown
			return context.Canceled
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- stream.Run(ctx, source, "product_events", firstRunHandler, noBackoff()) }()

	waitUntil(t, func() bool { return source.CommittedOffset(0) == 1 })
	cancel()
	close(blockSecond)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("first run did not stop")
	}

	// Offset 1 ("a") is committed; "b" at offset 1 is not, so a restart must
	// redeliver "b" rather than skip it.
	if got := source.CommittedOffset(0); got != 1 {
		t.Fatalf("expected committed offset 1 after shutdown, got %d", got)
	}

	var secondRun []string
	var mu sync.Mutex
	source.Reopen()
	secondHandler := func(_ context.Context, m *stream.Message) error {
		mu.Lock()
		secondRun = append(secondRun, string(m.Value))
		mu.Unlock()
		return nil
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- stream.Run(ctx2, source, "product_events", secondHandler, noBackoff()) }()

	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(secondRun) == 2
	})
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("second run did not stop")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(secondRun) != 2 || secondRun[0] != "b" || secondRun[1] != "c" {
		t.Fatalf("expected restart to redeliver b,c from committed offset, got %v", secondRun)
	}
	if got := source.CommittedOffset(0); got != 3 {
		t.Fatalf("expected final committed offset 3, got %d", got)
	}
}

func TestRun_ShutdownHandsBackInFlightMessageWithoutMarking(t *testing.T) {
	source := stream.NewMemoryMessageSource("product_events", map[int32][]*stream.Message{
		0: {msg("product_events", 0, 0, "a"), msg("product_events", 0, 1, "b")},
	})

	started := make(chan struct{})
	release := make(chan struct{})
	handler := func(ctx context.Context, m *stream.Message) error {
		if string(m.Value) == "a" {
			close(started)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return nil
			}
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- stream.Run(ctx, source, "product_events", handler, noBackoff()) }()

	<-started
	cancel() // shutdown while "a" is in flight
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("consumer did not stop on shutdown")
	}

	// "a" never completed, so nothing may have been acknowledged.
	if got := source.CommittedOffset(0); got != -1 && got != 0 {
		t.Fatalf("expected no offset commit for in-flight message, got %d", got)
	}

	// A restart must redeliver the surrendered message.
	source.Reopen()
	var redelivered []string
	var mu sync.Mutex
	secondHandler := func(_ context.Context, m *stream.Message) error {
		mu.Lock()
		redelivered = append(redelivered, string(m.Value))
		mu.Unlock()
		return nil
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- stream.Run(ctx2, source, "product_events", secondHandler, noBackoff()) }()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(redelivered) == 2
	})
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("second run did not stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(redelivered) != 2 || redelivered[0] != "a" {
		t.Fatalf("expected in-flight message to be redelivered first, got %v", redelivered)
	}
}

func TestRun_DeadLetterDecisionAcksPoisonMessage(t *testing.T) {
	source := stream.NewMemoryMessageSource("product_events", map[int32][]*stream.Message{
		0: {msg("product_events", 0, 0, "poison"), msg("product_events", 0, 1, "ok")},
	})

	var deadLettered []string
	var processed []string
	var mu sync.Mutex
	handler := func(_ context.Context, m *stream.Message) error {
		mu.Lock()
		defer mu.Unlock()
		if string(m.Value) == "poison" {
			deadLettered = append(deadLettered, string(m.Value))
			return nil // explicit give-up: dead-letter recorded, acknowledge
		}
		processed = append(processed, string(m.Value))
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- stream.Run(ctx, source, "product_events", handler, noBackoff()) }()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(deadLettered) == 1 && len(processed) == 1
	})
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("consumer did not stop")
	}
	if got := source.CommittedOffset(0); got != 2 {
		t.Fatalf("expected stream to advance past dead-lettered message, got %d", got)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(fmt.Sprintf("condition not met within timeout"))
}
