// Package sync contains the broker- and persistence-agnostic logic for
// synchronising product events into the payment provider. It depends only on
// the standard library so its idempotency, retry and dead-letter behaviour can
// be verified with in-memory fakes; the gorm ledger and sarama wiring live in
// the payment/internal package.
package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/rasadov/EcommerceAPI/pkg/kafka/stream"
)

// Event statuses persisted by the Ledger.
const (
	StatusProcessing   = "processing"
	StatusSucceeded    = "succeeded"
	StatusDeadLettered = "dead_lettered"
)

// Product event types emitted by the product service.
const (
	TypeProductCreated = "product_created"
	TypeProductUpdated = "product_updated"
	TypeProductDeleted = "product_deleted"
)

// DefaultMaxAttempts is the explicit give-up threshold: a message that keeps
// failing is moved to the dead-letter status after this many attempts instead
// of being retried forever or silently discarded.
const DefaultMaxAttempts = 5

// ProductEvent mirrors the product service Kafka payload.
type ProductEvent struct {
	Type string           `json:"type"`
	Data ProductEventData `json:"data"`
}

type ProductEventData struct {
	ProductID   *string  `json:"product_id"`
	Name        *string  `json:"name"`
	Description *string  `json:"description"`
	Price       *float64 `json:"price"`
	AccountID   *int     `json:"accountID"`
}

// EventRecord is one durable row in the processed-event ledger.
type EventRecord struct {
	EventKey  string
	EventType string
	ProductID string
	Payload   []byte
	Status    string
	Attempts  int
	LastError string
}

// ErrNotFound is returned by a ledger when no record exists for an event key.
var ErrNotFound = errors.New("event record not found")

// Ledger is the durable idempotency and dead-letter store. Implementations
// must enforce uniqueness of EventKey so concurrent or repeated delivery can
// never create two rows for the same event.
type Ledger interface {
	// Get returns the record for eventKey or ErrNotFound.
	Get(ctx context.Context, eventKey string) (*EventRecord, error)
	// CreateIfAbsent stores rec when no row with the same EventKey exists. It
	// returns inserted=true when this call created the row. On a unique-key
	// collision it returns the existing record and inserted=false.
	CreateIfAbsent(ctx context.Context, rec *EventRecord) (existing *EventRecord, inserted bool, err error)
	// MarkSucceeded moves a record to the succeeded status.
	MarkSucceeded(ctx context.Context, eventKey string) error
	// MarkDeadLettered moves a record to the dead-letter status with the final
	// failure reason; the row itself remains as the dead-letter sink.
	MarkDeadLettered(ctx context.Context, eventKey, reason string) error
	// IncrementAttempt records another failed attempt and returns the new total.
	IncrementAttempt(ctx context.Context, eventKey, lastError string) (attempts int, err error)
}

// ProductSyncService applies one validated event to the payment provider and
// the local product record. Implementations must themselves be safe to retry:
// re-applying an event must not create a second provider object or corrupt the
// local record (existence checks / upserts).
type ProductSyncService interface {
	RegisterProduct(ctx context.Context, name string, priceCents int64, productID string) error
	UpdateProduct(ctx context.Context, productID, name string, priceCents int64) error
	DeleteProduct(ctx context.Context, productID string) error
}

// Processor turns raw stream messages into idempotent product synchronisation
// calls. It is safe for concurrent use only when the underlying Ledger and
// ProductSyncService are; the stream runner invokes it sequentially per
// partition.
type Processor struct {
	ledger      Ledger
	service     ProductSyncService
	maxAttempts int
}

// NewProcessor builds a Processor with the default give-up threshold.
func NewProcessor(ledger Ledger, service ProductSyncService) *Processor {
	return &Processor{ledger: ledger, service: service, maxAttempts: DefaultMaxAttempts}
}

// WithMaxAttempts overrides the dead-letter threshold, mainly for tests.
func (p *Processor) WithMaxAttempts(n int) *Processor {
	if n > 0 {
		p.maxAttempts = n
	}
	return p
}

// HandleMessage is the stream.MessageHandler entry point.
//
// Delivery semantics:
//   - a duplicate of an already succeeded event is acknowledged without any
//     provider or database side effect;
//   - a recoverable failure is returned as an error so the stream layer retries
//     the same message without advancing its offset;
//   - after maxAttempts failures (or for a message that can never be valid) the
//     event is persisted with dead-letter status and acknowledged, which is the
//     explicit give-up condition;
//   - a record left in "processing" by a crashed process is retried, and the
//     retry-safe service ensures no duplicate provider object is created.
func (p *Processor) HandleMessage(ctx context.Context, m *stream.Message) error {
	event, err := parseEvent(m.Value)
	if err != nil {
		// Malformed payload: retrying cannot help. Record a dead-letter row keyed
		// by the broker position so even unparseable messages are never dropped
		// silently.
		return p.surrender(ctx, deadLetterKey(m), "unknown", "", m.Value,
			fmt.Sprintf("unparseable event: %v", err))
	}

	key := EventKey(m.Value)
	productID := ""
	if event.Data.ProductID != nil {
		productID = *event.Data.ProductID
	}

	if reason, valid := validate(event); !valid {
		return p.surrender(ctx, key, event.Type, productID, m.Value, reason)
	}

	existing, err := p.claim(ctx, key, event, m.Value)
	if err != nil {
		return err
	}
	if existing != nil {
		switch existing.Status {
		case StatusSucceeded:
			// Duplicate delivery of a fully processed event: idempotent success
			// with no side effects.
			log.Printf("Duplicate product event ignored eventKey=%s type=%s product=%s",
				key, event.Type, productID)
			return nil
		case StatusDeadLettered:
			// Already given up; do not resurrect it.
			log.Printf("Dead-lettered product event skipped eventKey=%s product=%s", key, productID)
			return nil
		case StatusProcessing:
			// Recovered after a crash mid-processing: safe to re-apply because
			// the service is retry-safe.
			log.Printf("Recovering in-flight product event eventKey=%s product=%s", key, productID)
		}
	}

	if err := p.apply(ctx, event); err != nil {
		attempts, incErr := p.ledger.IncrementAttempt(ctx, key, err.Error())
		if incErr != nil {
			// If we cannot durably record the attempt, return an error without
			// dead-lettering: the message stays unacknowledged and is retried.
			log.Printf("Failed to record attempt eventKey=%s: %v", key, incErr)
			return err
		}
		if attempts >= p.maxAttempts {
			if dlErr := p.ledger.MarkDeadLettered(ctx, key, err.Error()); dlErr != nil {
				log.Printf("Failed to dead-letter eventKey=%s: %v", key, dlErr)
				return err
			}
			log.Printf("Product event dead-lettered after %d attempts eventKey=%s: %v",
				attempts, key, err)
			return nil
		}
		return err
	}

	if err := p.ledger.MarkSucceeded(ctx, key); err != nil {
		// The provider side already succeeded but the bookkeeping failed:
		// returning an error replays the event; the retry-safe service and the
		// succeeded-ledger check on the next run keep this idempotent.
		return fmt.Errorf("mark event succeeded: %w", err)
	}
	return nil
}

// claim ensures a ledger row exists in processing status for the event.
func (p *Processor) claim(
	ctx context.Context,
	key string,
	event ProductEvent,
	payload []byte,
) (*EventRecord, error) {
	rec := &EventRecord{
		EventKey:  key,
		EventType: event.Type,
		Status:    StatusProcessing,
		Payload:   payload,
	}
	if event.Data.ProductID != nil {
		rec.ProductID = *event.Data.ProductID
	}

	existing, inserted, err := p.ledger.CreateIfAbsent(ctx, rec)
	if err != nil {
		return nil, err
	}
	if inserted {
		return nil, nil
	}
	return existing, nil
}

// surrender persists a terminal dead-letter decision for a message that cannot
// be processed successfully and acknowledges it (returns nil to the stream
// layer). Ledger failures are surfaced as errors so the message is retried
// rather than lost.
func (p *Processor) surrender(
	ctx context.Context,
	key, eventType, productID string,
	payload []byte,
	reason string,
) error {
	rec := &EventRecord{
		EventKey:  key,
		EventType: eventType,
		ProductID: productID,
		Payload:   payload,
		Status:    StatusProcessing,
		LastError: reason,
		Attempts:  p.maxAttempts,
	}

	existing, inserted, err := p.ledger.CreateIfAbsent(ctx, rec)
	if err != nil {
		return err
	}
	if !inserted {
		if existing.Status == StatusSucceeded || existing.Status == StatusDeadLettered {
			return nil
		}
	}

	log.Printf("Dead-lettering product event eventKey=%s reason=%s", key, reason)
	if err := p.ledger.MarkDeadLettered(ctx, key, reason); err != nil {
		return err
	}
	return nil
}

func (p *Processor) apply(ctx context.Context, event ProductEvent) error {
	productID := *event.Data.ProductID
	switch event.Type {
	case TypeProductCreated:
		name := ""
		if event.Data.Name != nil {
			name = *event.Data.Name
		}
		return p.service.RegisterProduct(ctx, name, priceToCents(*event.Data.Price), productID)
	case TypeProductUpdated:
		name := ""
		if event.Data.Name != nil {
			name = *event.Data.Name
		}
		var price float64
		if event.Data.Price != nil {
			price = *event.Data.Price
		}
		return p.service.UpdateProduct(ctx, productID, name, priceToCents(price))
	case TypeProductDeleted:
		return p.service.DeleteProduct(ctx, productID)
	default:
		// Unknown event versions cannot be handled by this build; dead-letter
		// them instead of silently skipping.
		return fmt.Errorf("%w: %s", errUnknownEventType, event.Type)
	}
}

var errUnknownEventType = errors.New("unknown event type")

func parseEvent(raw []byte) (ProductEvent, error) {
	var event ProductEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return ProductEvent{}, err
	}
	return event, nil
}

// validate returns a human-readable reason when the event cannot be applied.
func validate(event ProductEvent) (string, bool) {
	if event.Data.ProductID == nil || *event.Data.ProductID == "" {
		return "missing product_id", false
	}
	switch event.Type {
	case TypeProductCreated:
		if event.Data.Name == nil || event.Data.Price == nil {
			return "created event missing name or price", false
		}
	case TypeProductUpdated:
		if event.Data.Name == nil || event.Data.Price == nil {
			return "updated event missing name or price", false
		}
	case TypeProductDeleted:
		// Only the product ID is required.
	default:
		return "unknown event type: " + event.Type, false
	}
	return "", true
}

// EventKey derives a stable identifier for an event from its exact payload.
// Identical redelivered messages therefore map to the same ledger row, while
// genuinely different changes to the same product get distinct rows.
func EventKey(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func deadLetterKey(m *stream.Message) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("dead-letter:%s:%d:%d", m.Topic, m.Partition, m.Offset)))
	return hex.EncodeToString(sum[:])
}

// priceToCents converts the event's decimal price to the integer minor-unit
// amount expected by the payment provider.
func priceToCents(price float64) int64 {
	return int64(price*100 + 0.5)
}
