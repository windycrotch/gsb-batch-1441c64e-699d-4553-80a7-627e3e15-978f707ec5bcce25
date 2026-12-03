package models

import "time"

// Durable processing statuses for product events.
const (
	EventStatusProcessing   = "processing"
	EventStatusSucceeded    = "succeeded"
	EventStatusDeadLettered = "dead_lettered"
)

// ProcessedEvent is the durable event ledger that makes product event
// consumption idempotent and recoverable. One row exists per unique event key
// (a hash of the exact event payload):
//
//   - the unique index makes concurrent or repeated delivery collapse onto the
//     same row, so an event can only ever have one effective result;
//   - a row stuck in "processing" after a crash is re-applied on restart;
//   - a "dead_lettered" row is the explicit, retained give-up record.
type ProcessedEvent struct {
	ID        uint64 `gorm:"primaryKey;autoIncrement"`
	EventKey  string `gorm:"column:event_key;type:varchar(64);uniqueIndex;not null"`
	EventType string `gorm:"column:event_type;type:varchar(64);not null"`
	ProductID string `gorm:"column:product_id;type:varchar(255);index"`
	Payload   []byte `gorm:"column:payload;type:bytea"`
	Status    string `gorm:"column:status;type:varchar(32);not null;index"`
	Attempts  int    `gorm:"column:attempts;not null;default:0"`
	LastError string `gorm:"column:last_error;type:text"`

	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName pins the table name for the event ledger.
func (ProcessedEvent) TableName() string {
	return "processed_product_events"
}
