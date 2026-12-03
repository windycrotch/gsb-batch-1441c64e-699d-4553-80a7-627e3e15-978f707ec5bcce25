package internal

import (
	"context"
	"log"

	psync "github.com/rasadov/EcommerceAPI/payment/sync"
	"github.com/rasadov/EcommerceAPI/pkg/kafka/stream"
)

// EventConsumer runs the product-events stream with idempotent, recoverable
// processing. All durability guarantees live in the stream runner and the
// processor/ledger; this type only wires them together and owns the lifecycle.
type EventConsumer struct {
	source    stream.MessageSource
	processor *psync.Processor
	topic     string
}

// NewEventConsumer builds the consumer around a message source (sarama in
// production, an in-memory source in tests), the durable event ledger and the
// retry-safe product synchronisation service.
func NewEventConsumer(source stream.MessageSource, ledger psync.Ledger, productService psync.ProductSyncService, topic string) *EventConsumer {
	return &EventConsumer{
		source:    source,
		processor: psync.NewProcessor(ledger, productService),
		topic:     topic,
	}
}

// Start blocks while consuming until ctx is cancelled. On cancellation it
// stops pulling new messages, lets in-flight work finish or hands it back by
// leaving the offset uncommitted, flushes committed offsets and returns.
func (ec *EventConsumer) Start(ctx context.Context) error {
	log.Printf("Product event consumer starting; topic=%s", ec.topic)
	return stream.Run(ctx, ec.source, ec.topic, ec.processor.HandleMessage)
}

// HandleMessage exposes the processor entry point for tests that drive the
// processor directly without a broker.
func (ec *EventConsumer) HandleMessage(ctx context.Context, msg *stream.Message) error {
	return ec.processor.HandleMessage(ctx, msg)
}
