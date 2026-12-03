// Package stream provides a broker-agnostic, at-least-once partition consumer
// loop. The core types depend only on the standard library so the exact same
// processing, retry, offset and shutdown semantics can be exercised in-process
// with an in-memory source; a sarama-backed source lives in the parent kafka
// package for production wiring.
package stream

import (
	"context"
	"log"
	"sync"
)

// Message is the broker-agnostic representation of a consumed record.
type Message struct {
	Topic     string
	Partition int32
	Offset    int64
	Key       []byte
	Value     []byte
	Headers   []RecordHeader
}

// RecordHeader mirrors a broker message header without coupling handlers to a
// concrete client implementation.
type RecordHeader struct {
	Key   []byte
	Value []byte
}

// OffsetMarker marks a message as fully processed. A marker is only advanced
// after the handler has durably completed its work (or explicitly given up and
// moved the message to a dead-letter sink), so an offset commit never overtakes
// processing and a restart cannot skip an in-flight message.
type OffsetMarker interface {
	MarkProcessed(m *Message)
}

// MessageHandler processes a single message. Returning an error means the
// message must be retried: the offset is not advanced. A handler that decides
// a message can never succeed must record that decision itself (e.g. persist a
// dead-letter entry) and return nil, which acknowledges the message.
type MessageHandler func(ctx context.Context, msg *Message) error

// MessageSource abstracts a set of partition streams so the same consumption
// loop can run against sarama in production and an in-memory source in tests.
type MessageSource interface {
	// Partitions returns the partitions currently available for the topic.
	Partitions(topic string) ([]int32, error)
	// Consume opens a stream for one partition starting at the given offset.
	Consume(topic string, partition int32, offset int64) (PartitionStream, error)
	// Close releases every stream and the underlying client.
	Close() error
}

// PartitionStream is one ordered partition of messages plus a way to mark the
// processing position.
type PartitionStream interface {
	Messages() <-chan *Message
	Errors() <-chan error
	OffsetMarker
	// AsyncClose detaches the stream; Close blocks until the broker has
	// acknowledged the committed offsets.
	AsyncClose()
	Close() error
}

// StartOffsetOldest / StartOffsetNewest mirror the conventional broker
// sentinels without importing a client library here.
const (
	StartOffsetOldest int64 = -2
	StartOffsetNewest int64 = -1
)

// Run consumes every partition of a topic through the given source with
// at-least-once, per-partition ordered delivery.
//
// Guarantees:
//   - The next message on a partition is not fetched until the current one has
//     either been processed successfully or been explicitly surrendered, so
//     there are never two in-flight messages on the same partition and no
//     message is ever half-processed when its offset advances.
//   - On a processing error the offset is not marked; the same message is
//     retried with backoff until it succeeds, is dead-lettered by the handler,
//     or the context is cancelled, in which case it stays unacknowledged and is
//     redelivered after restart.
//   - On ctx cancellation the runner stops pulling new messages, lets in-flight
//     work finish (or hands the message back by not marking it), closes the
//     partition streams so marked offsets are committed, and returns.
func Run(
	ctx context.Context,
	source MessageSource,
	topic string,
	handler MessageHandler,
	opts ...Option,
) error {
	cfg := defaultConfig()
	for _, opt := range opts {
		opt(cfg)
	}

	partitions, err := source.Partitions(topic)
	if err != nil {
		return err
	}

	log.Printf("Stream consumer starting; topic=%s partitions=%v startOffset=%s",
		topic, partitions, offsetName(cfg.startOffset))

	var wg sync.WaitGroup
	for _, partition := range partitions {
		stream, err := source.Consume(topic, partition, cfg.startOffset)
		if err != nil {
			log.Printf("Error starting partition consumer topic=%s partition=%d: %v",
				topic, partition, err)
			continue
		}

		wg.Add(1)
		go func(p int32, s PartitionStream) {
			defer wg.Done()
			runPartitionLoop(ctx, p, s, handler, cfg)
		}(partition, stream)
	}

	wg.Wait()
	if err := source.Close(); err != nil {
		log.Printf("Error closing message source: %v", err)
	}
	log.Printf("Stream consumer stopped; topic=%s", topic)
	return nil
}

func runPartitionLoop(
	ctx context.Context,
	partition int32,
	stream PartitionStream,
	handler MessageHandler,
	cfg *consumerConfig,
) {
	// Closing is deferred from the outermost function so every exit path
	// (context cancellation included) commits marked offsets through Close().
	defer func() {
		stream.AsyncClose()
		if err := stream.Close(); err != nil {
			log.Printf("Error closing partition stream partition=%d: %v", partition, err)
		}
	}()

	attempts := 0
	for {
		select {
		case <-ctx.Done():
			// Stop pulling. Whatever is currently in flight has either already
			// been marked or will be redelivered from the last committed offset.
			log.Printf("Shutdown signal received, stopping partition=%d after in-flight work", partition)
			return
		case err, ok := <-stream.Errors():
			if !ok {
				return
			}
			if err != nil {
				log.Printf("Consumer error partition=%d: %v", partition, err)
			}
		case msg, ok := <-stream.Messages():
			if !ok {
				return
			}
			if msg == nil {
				continue
			}

			if err := handleWithRetry(ctx, partition, msg, handler, cfg, &attempts); err != nil {
				// Context ended while retrying: do not mark, hand the message
				// back to the broker by leaving the offset untouched.
				log.Printf("Message surrendered on shutdown partition=%d offset=%d: %v",
					partition, msg.Offset, err)
				return
			}

			// Only durable success (or an explicit dead-letter decision inside
			// the handler) reaches this point.
			stream.MarkProcessed(msg)
			attempts = 0
		}
	}
}

// handleWithRetry keeps processing the same message until it succeeds or the
// context is cancelled. The handler itself owns terminal-failure policy.
func handleWithRetry(
	ctx context.Context,
	partition int32,
	msg *Message,
	handler MessageHandler,
	cfg *consumerConfig,
	attempts *int,
) error {
	for {
		err := handler(ctx, msg)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		*attempts++
		delay := cfg.retryBackoff(*attempts)
		log.Printf("Processing failed partition=%d offset=%d attempts=%d: %v; retrying in %s",
			partition, msg.Offset, *attempts, err, delay)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-cfg.clock.After(delay):
		}
	}
}

func offsetName(offset int64) string {
	switch offset {
	case StartOffsetNewest:
		return "newest"
	case StartOffsetOldest:
		return "oldest"
	default:
		return "custom"
	}
}
