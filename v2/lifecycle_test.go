package v2_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/honestbank/kp/v2"
	"github.com/honestbank/kp/v2/internal/middleware"
	"github.com/honestbank/kp/v2/internal/retrycounter"
	"github.com/honestbank/kp/v2/middlewares/consumer"
	"github.com/honestbank/kp/v2/middlewares/deadletter"
	"github.com/honestbank/kp/v2/middlewares/retry"
)

// memoryProducer is an in-memory producer. Messages produced to it are stored
// (deep-copied, as a broker would) so tests can inspect them and feed them
// back into a chain as if a consumer had polled them from the topic.
type memoryProducer struct {
	mu       sync.Mutex
	messages []*kafka.Message
	err      error // injected produce failure
}

func (p *memoryProducer) ProduceRaw(message *kafka.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	copied := *message
	copied.Headers = append([]kafka.Header(nil), message.Headers...)
	copied.Value = append([]byte(nil), message.Value...)
	copied.Key = append([]byte(nil), message.Key...)
	p.messages = append(p.messages, &copied)

	return nil
}

func (p *memoryProducer) produced() []*kafka.Message {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]*kafka.Message(nil), p.messages...)
}

// memoryConsumer is an in-memory consumer serving a fixed queue and recording
// the commit/close ordering.
type memoryConsumer struct {
	mu     sync.Mutex
	queue  []*kafka.Message
	events []string
}

func (c *memoryConsumer) GetMessage() *kafka.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return nil
	}
	msg := c.queue[0]
	c.queue = c.queue[1:]

	return msg
}

func (c *memoryConsumer) Commit(message *kafka.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, "commit")

	return nil
}

func (c *memoryConsumer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, "close")

	return nil
}

func (c *memoryConsumer) Events() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]string(nil), c.events...)
}

// newLifecycleChain builds the retry -> deadletter -> processor chain the same
// way kp composes it: retry is the outer middleware, deadletter the inner one.
func newLifecycleChain(retryTopic, deadletterTopic *memoryProducer, threshold int, processor func(ctx context.Context, msg *kafka.Message) error) middleware.Processor[*kafka.Message, error] {
	chain := middleware.New[*kafka.Message, error]()
	chain.AddMiddleware(retry.NewRetryMiddleware(retryTopic, func(err error) {}))
	chain.AddMiddleware(deadletter.NewDeadletterMiddleware(deadletterTopic, threshold, func(err error) {}))
	chain.AddMiddleware(middleware.FinalMiddleware[*kafka.Message, error](processor))

	return chain
}

func alwaysFail(ctx context.Context, msg *kafka.Message) error {
	return errors.New("processing failed")
}

// Scenario 1: normal transfer. A failing message is moved to the retry topic
// with an incremented count in its headers on every failure, and once the
// count reaches the threshold it is moved to the dead letter topic and the
// retrying stops.
func TestLifecycle_NormalTransfer(t *testing.T) {
	retryTopic := &memoryProducer{}
	deadletterTopic := &memoryProducer{}
	const threshold = 2
	processed := 0
	chain := newLifecycleChain(retryTopic, deadletterTopic, threshold, func(ctx context.Context, msg *kafka.Message) error {
		processed++
		return alwaysFail(ctx, msg)
	})

	// First failure: count 0 -> 1, the message moves to the retry topic.
	msg := &kafka.Message{Value: []byte("payload"), Key: []byte("key")}
	err := chain.Process(context.Background(), msg)
	require.NoError(t, err, "a successful transfer to the retry topic resolves the message")
	retried := retryTopic.produced()
	require.Len(t, retried, 1)
	assert.Equal(t, 1, retrycounter.GetCount(retried[0]), "the incremented count must be in the produced headers")
	assert.Equal(t, "payload", string(retried[0].Value))
	assert.Equal(t, "key", string(retried[0].Key))
	assert.Empty(t, deadletterTopic.produced())

	// Second failure (message consumed back from the retry topic): count 1 -> 2.
	err = chain.Process(context.Background(), retried[0])
	require.NoError(t, err)
	retried = retryTopic.produced()
	require.Len(t, retried, 2)
	assert.Equal(t, 2, retrycounter.GetCount(retried[1]))
	assert.Empty(t, deadletterTopic.produced())

	// Third failure: the count reached the threshold. The message moves to the
	// dead letter topic and is NOT produced to the retry topic again.
	err = chain.Process(context.Background(), retried[1])
	require.NoError(t, err)
	assert.Len(t, retryTopic.produced(), 2, "no more retries once the threshold is reached")
	dead := deadletterTopic.produced()
	require.Len(t, dead, 1)
	assert.Equal(t, 2, retrycounter.GetCount(dead[0]))
	assert.Equal(t, "payload", string(dead[0].Value))
	assert.Equal(t, 3, processed)
}

// Scenario 2: produce failure. When the transfer to the retry or dead letter
// topic fails, the error reaches the caller and the original message stays
// processable: the offset is not committed.
func TestLifecycle_ProduceFailure(t *testing.T) {
	t.Run("retry produce failure propagates and keeps the message", func(t *testing.T) {
		produceErr := errors.New("retry topic unavailable")
		retryTopic := &memoryProducer{err: produceErr}
		deadletterTopic := &memoryProducer{}
		chain := newLifecycleChain(retryTopic, deadletterTopic, 3, alwaysFail)

		msg := &kafka.Message{Value: []byte("payload")}
		err := chain.Process(context.Background(), msg)
		assert.ErrorIs(t, err, produceErr, "the produce error must not be swallowed")
		assert.Equal(t, "payload", string(msg.Value), "the original message is preserved")
		assert.Equal(t, 1, retrycounter.GetCount(msg), "the incremented count is on the message for the next attempt")
		assert.Empty(t, retryTopic.produced())
		assert.Empty(t, deadletterTopic.produced())
	})

	t.Run("dead letter produce failure propagates", func(t *testing.T) {
		produceErr := errors.New("dead letter topic unavailable")
		retryTopic := &memoryProducer{}
		deadletterTopic := &memoryProducer{err: produceErr}
		chain := newLifecycleChain(retryTopic, deadletterTopic, 1, alwaysFail)

		msg := &kafka.Message{Value: []byte("payload")}
		retrycounter.SetCount(msg, 1)
		err := chain.Process(context.Background(), msg)
		assert.ErrorIs(t, err, produceErr)
		assert.Empty(t, retryTopic.produced())
		assert.Empty(t, deadletterTopic.produced())
	})

	t.Run("a failed transfer is not committed, so the message can be consumed again", func(t *testing.T) {
		produceErr := errors.New("retry topic unavailable")
		retryTopic := &memoryProducer{err: produceErr}
		deadletterTopic := &memoryProducer{}
		c := &memoryConsumer{queue: []*kafka.Message{{Value: []byte("payload")}}}

		chain := middleware.New[*kafka.Message, error]()
		chain.AddMiddleware(consumer.NewConsumerMiddleware(c))
		chain.AddMiddleware(retry.NewRetryMiddleware(retryTopic, func(err error) {}))
		chain.AddMiddleware(deadletter.NewDeadletterMiddleware(deadletterTopic, 3, func(err error) {}))
		chain.AddMiddleware(middleware.FinalMiddleware[*kafka.Message, error](alwaysFail))

		err := chain.Process(context.Background(), nil)
		assert.ErrorIs(t, err, produceErr)
		assert.Empty(t, c.Events(), "no commit may happen when the transfer failed")
	})
}

// Scenario 3: the failure count survives a restart. The count lives in the
// message headers, so a chain built from scratch (a restarted service) resumes
// counting where the previous one left off instead of resetting to zero and
// looping between retry and dead letter forever.
func TestLifecycle_CountSurvivesRestart(t *testing.T) {
	const threshold = 2

	// First "process": fails once, moves the message to the retry topic.
	firstRetryTopic := &memoryProducer{}
	firstChain := newLifecycleChain(firstRetryTopic, &memoryProducer{}, threshold, alwaysFail)
	err := firstChain.Process(context.Background(), &kafka.Message{Value: []byte("payload")})
	require.NoError(t, err)
	onRetryTopic := firstRetryTopic.produced()
	require.Len(t, onRetryTopic, 1)
	require.Equal(t, 1, retrycounter.GetCount(onRetryTopic[0]))

	// The service restarts: brand new middleware chain and producers. The
	// consumer delivers the message from the retry topic with the headers it
	// was produced with.
	restartedRetryTopic := &memoryProducer{}
	restartedDeadletterTopic := &memoryProducer{}
	restartedChain := newLifecycleChain(restartedRetryTopic, restartedDeadletterTopic, threshold, alwaysFail)
	redelivered := &kafka.Message{
		Value:   append([]byte(nil), onRetryTopic[0].Value...),
		Key:     append([]byte(nil), onRetryTopic[0].Key...),
		Headers: append([]kafka.Header(nil), onRetryTopic[0].Headers...),
	}

	// It fails again: the count continues from 1 (not from 0), so the message
	// is produced to the retry topic with count 2.
	err = restartedChain.Process(context.Background(), redelivered)
	require.NoError(t, err)
	retried := restartedRetryTopic.produced()
	require.Len(t, retried, 1)
	assert.Equal(t, 2, retrycounter.GetCount(retried[0]), "the count resumes from the headers, it does not reset to zero")

	// One more failure and the count reaches the threshold: the message goes
	// to the dead letter topic instead of looping between retry and dead letter.
	err = restartedChain.Process(context.Background(), retried[0])
	require.NoError(t, err)
	assert.Len(t, restartedRetryTopic.produced(), 1, "no more retries once the threshold is reached")
	dead := restartedDeadletterTopic.produced()
	require.Len(t, dead, 1)
	assert.Equal(t, 2, retrycounter.GetCount(dead[0]))
}

// Scenario 4: concurrent shutdown. A message that is being processed when Stop
// is called finishes its transfer before Run returns, and because its offset
// is committed before the consumer is closed, it is not consumed again.
func TestLifecycle_ConcurrentShutdown(t *testing.T) {
	c := &memoryConsumer{queue: []*kafka.Message{{Value: []byte("payload")}}}
	retryTopic := &memoryProducer{}
	deadletterTopic := &memoryProducer{}

	started := make(chan struct{})
	release := make(chan struct{})

	kp := v2.New[kafka.Message]()
	kp.AddMiddleware(consumer.NewConsumerMiddleware(c))
	kp.AddMiddleware(retry.NewRetryMiddleware(retryTopic, func(err error) {}))
	kp.AddMiddleware(deadletter.NewDeadletterMiddleware(deadletterTopic, 3, func(err error) {}))

	done := make(chan error, 1)
	go func() {
		done <- kp.Run(func(ctx context.Context, message *kafka.Message) error {
			close(started)
			<-release // hold the message mid-processing while Stop is called
			return errors.New("processing failed")
		})
	}()

	<-started
	kp.Stop()

	select {
	case <-done:
		t.Fatal("Run returned while the in-flight message had not finished its transfer")
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the in-flight message finished")
	}

	// The in-flight message completed its transfer to the retry topic, with
	// the incremented count in the headers.
	produced := retryTopic.produced()
	require.Len(t, produced, 1)
	assert.Equal(t, 1, retrycounter.GetCount(produced[0]))
	assert.Equal(t, "payload", string(produced[0].Value))
	assert.Empty(t, deadletterTopic.produced())

	// The offset was committed before the consumer was closed, so the
	// transferred message is not consumed again after the shutdown.
	assert.Equal(t, []string{"commit", "close"}, c.Events())
}
