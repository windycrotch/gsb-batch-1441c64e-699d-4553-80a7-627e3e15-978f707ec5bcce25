package internal

import (
	"context"
	"errors"

	"github.com/rasadov/EcommerceAPI/payment/models"
	psync "github.com/rasadov/EcommerceAPI/payment/sync"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// EventLedger adapts the gorm-backed processed_product_events table to the
// broker-agnostic psync.Ledger port.
type EventLedger struct {
	db *gorm.DB
}

// NewEventLedger builds a ledger and ensures the table (with its unique event
// key index) exists.
func NewEventLedger(db *gorm.DB) (*EventLedger, error) {
	if err := db.AutoMigrate(&models.ProcessedEvent{}); err != nil {
		return nil, err
	}
	return &EventLedger{db: db}, nil
}

var _ psync.Ledger = (*EventLedger)(nil)

func (l *EventLedger) Get(ctx context.Context, eventKey string) (*psync.EventRecord, error) {
	var row models.ProcessedEvent
	err := l.db.WithContext(ctx).First(&row, "event_key = ?", eventKey).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, psync.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return toEventRecord(&row), nil
}

// CreateIfAbsent relies on the unique event_key index. The conflict clause
// makes concurrent claim attempts collapse onto the same row rather than
// failing the transaction.
func (l *EventLedger) CreateIfAbsent(ctx context.Context, rec *psync.EventRecord) (*psync.EventRecord, bool, error) {
	row := &models.ProcessedEvent{
		EventKey:  rec.EventKey,
		EventType: rec.EventType,
		ProductID: rec.ProductID,
		Payload:   rec.Payload,
		Status:    rec.Status,
		Attempts:  rec.Attempts,
		LastError: rec.LastError,
	}

	result := l.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "event_key"}},
		DoNothing: true,
	}).Create(row)
	if result.Error != nil {
		return nil, false, result.Error
	}
	if result.RowsAffected > 0 {
		return nil, true, nil
	}

	existing, err := l.Get(ctx, rec.EventKey)
	if err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

func (l *EventLedger) MarkSucceeded(ctx context.Context, eventKey string) error {
	return l.db.WithContext(ctx).
		Model(&models.ProcessedEvent{}).
		Where("event_key = ?", eventKey).
		Updates(map[string]any{
			"status":     models.EventStatusSucceeded,
			"last_error": "",
		}).Error
}

func (l *EventLedger) MarkDeadLettered(ctx context.Context, eventKey, reason string) error {
	return l.db.WithContext(ctx).
		Model(&models.ProcessedEvent{}).
		Where("event_key = ?", eventKey).
		Updates(map[string]any{
			"status":     models.EventStatusDeadLettered,
			"last_error": reason,
		}).Error
}

func (l *EventLedger) IncrementAttempt(ctx context.Context, eventKey, lastError string) (int, error) {
	err := l.db.WithContext(ctx).
		Model(&models.ProcessedEvent{}).
		Where("event_key = ?", eventKey).
		Updates(map[string]any{
			"attempts":   gorm.Expr("attempts + ?", 1),
			"last_error": lastError,
		}).Error
	if err != nil {
		return 0, err
	}

	rec, err := l.Get(ctx, eventKey)
	if err != nil {
		return 0, err
	}
	return rec.Attempts, nil
}

func toEventRecord(row *models.ProcessedEvent) *psync.EventRecord {
	return &psync.EventRecord{
		EventKey:  row.EventKey,
		EventType: row.EventType,
		ProductID: row.ProductID,
		Payload:   row.Payload,
		Status:    row.Status,
		Attempts:  row.Attempts,
		LastError: row.LastError,
	}
}
