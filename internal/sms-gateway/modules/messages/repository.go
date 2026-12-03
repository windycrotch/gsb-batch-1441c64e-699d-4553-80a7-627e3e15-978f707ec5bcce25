package messages

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/android-sms-gateway/server/pkg/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maxPendingBatch = 100

type Repository struct {
	db *gorm.DB
}

func NewRepository(db *gorm.DB) *Repository {
	return &Repository{
		db: db,
	}
}

func (r *Repository) count(filter SelectFilter) (int64, error) {
	var total int64
	if err := filter.apply(r.db.Model((*messageModel)(nil))).Count(&total).Error; err != nil {
		return 0, err
	}

	return total, nil
}

func (r *Repository) find(filter SelectFilter, options SelectOptions) ([]messageModel, error) {
	query := filter.apply(r.db.Model((*messageModel)(nil)))

	// Apply pagination
	if options.Limit > 0 {
		query = query.Limit(options.Limit)
	}
	if options.Offset > 0 {
		query = query.Offset(options.Offset)
	}

	// Apply ordering
	switch {
	case options.SortField == SortFieldCreatedAtAsc:
		query = query.Order("messages.created_at ASC, messages.id ASC")
	case options.SortField == SortFieldCreatedAtDesc:
		query = query.Order("messages.created_at DESC, messages.id DESC")
	case options.OrderBy == MessagesOrderFIFO:
		query = query.Order("messages.schedule_at ASC, messages.priority DESC, messages.id ASC")
	default:
		query = query.Order("messages.schedule_at ASC, messages.priority DESC, messages.id DESC")
	}

	// Preload related data
	if options.WithRecipients {
		query = query.Preload("Recipients")
	}
	if filter.UserID == "" && options.WithDevice {
		query = query.Joins("Device")
	}
	if options.WithStates {
		query = query.Preload("States")
	}

	// Apply content filter
	if !options.WithContent {
		query = query.Omit("Content")
	}

	messages := make([]messageModel, 0, options.Limit)
	if err := query.Find(&messages).Error; err != nil {
		return nil, fmt.Errorf("failed to select messages: %w", err)
	}

	return messages, nil
}

func (r *Repository) list(filter SelectFilter, options SelectOptions) ([]messageModel, int64, error) {
	total, err := r.count(filter)
	if err != nil {
		return nil, 0, err
	}

	messages, err := r.find(filter, options)
	if err != nil {
		return nil, 0, err
	}

	return messages, total, nil
}

func (r *Repository) listPending(deviceID string, order Order) ([]messageModel, error) {
	messages, err := r.find(
		*new(SelectFilter).WithDeviceID(deviceID).WithState(ProcessingStatePending).WithState(ProcessingStateCancelling),
		*new(SelectOptions).IncludeContent().IncludeRecipients().WithLimit(maxPendingBatch).WithOrderBy(order),
	)
	if err != nil {
		return nil, err
	}

	return messages, nil
}

func (r *Repository) get(filter SelectFilter, options SelectOptions) (messageModel, error) {
	messages, _, err := r.list(filter, options)
	if err != nil {
		return messageModel{}, fmt.Errorf("failed to get message: %w", err)
	}

	if len(messages) == 0 {
		return messageModel{}, ErrMessageNotFound
	}

	if len(messages) > 1 {
		return messageModel{}, ErrMultipleMessagesFound
	}

	return messages[0], nil
}

func (r *Repository) Insert(message *messageModel) error {
	if err := r.db.Omit("Device").Create(message).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) || mysql.IsDuplicateKeyViolation(err) {
			return ErrMessageAlreadyExists
		}

		return fmt.Errorf("failed to insert message: %w", err)
	}

	return r.loadCreatedAt(message)
}

// loadCreatedAt reads the creation time assigned by the database back into the message.
//
// `created_at` is read-only for GORM (`gorm:"->"`), so the column is excluded from the INSERT and
// is filled in by its `DEFAULT CURRENT_TIMESTAMP(3)`. GORM reads such DB-generated columns back
// only through RETURNING, which the MySQL driver enables for MariaDB >= 10.5 only - on MySQL the
// in-memory value stays zero. Reading the column keeps the state returned by Enqueue identical to
// the one every later read observes.
func (r *Repository) loadCreatedAt(message *messageModel) error {
	if !message.CreatedAt.IsZero() {
		return nil
	}

	if err := r.db.
		Model(message).
		Select("created_at").
		Where("id = ?", message.ID).
		Take(message).Error; err != nil {
		return fmt.Errorf("failed to read created_at of inserted message: %w", err)
	}

	return nil
}

// cancellableStates lists the states a Cancelled report may transition from:
// a pending message reported cancelled by the device, or a cancellation the
// server already requested.
var cancellableStates = []ProcessingState{
	ProcessingStatePending,
	ProcessingStateCancelling,
	ProcessingStateCancelled,
}

func isCancellationState(state ProcessingState) bool {
	return state == ProcessingStateCancelling || state == ProcessingStateCancelled
}

// lockMessageState reads the current state of a message inside a transaction
// with a locking read, so the state cannot change between the read and the
// guarded write that follows it, even when another instance writes concurrently.
func lockMessageState(tx *gorm.DB, messageID uint64) (ProcessingState, error) {
	var message messageModel

	query := tx.Model((*messageModel)(nil)).
		Select("id", "state").
		Where("id = ?", messageID)

	// FOR UPDATE is a server-side locking read on MySQL. SQLite (used by the
	// unit tests) has no row locks and rejects the clause, so it is only applied
	// where the dialect supports it.
	if tx.Dialector.Name() == "mysql" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}

	if err := query.Take(&message).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", ErrMessageNotFound
		}

		return "", fmt.Errorf("failed to read message state: %w", err)
	}

	return message.State, nil
}

// UpdateState applies a device state report.
//
// A report must never undo a cancellation: once a message is in Cancelling or
// Cancelled, a non-cancellation report leaves the stored state, its history and
// the recipient states untouched and is refused with ErrMessageStateLocked. A
// Cancelled report confirms the cancellation (or records a device-initiated
// cancellation of a still pending message) and only records the terminal state.
func (r *Repository) UpdateState(message *messageModel) error {
	_, err := r.updateStateFromDevice(message)
	return err
}

// updateStateFromDevice applies a state reported by the device and reports
// whether it changed the stored message.
func (r *Repository) updateStateFromDevice(message *messageModel) (bool, error) {
	applied := false

	err := r.db.Transaction(func(tx *gorm.DB) error {
		current, err := lockMessageState(tx, message.ID)
		if err != nil {
			return err
		}

		applyPayload, err := applyReportedState(tx, message.ID, current, message.State)
		if err != nil {
			return err
		}

		if !applyPayload {
			// A cancellation confirmation or acknowledgement: the terminal state
			// was already recorded above and the report carries no other progress.
			applied = true
			return nil
		}

		// Cancellation states are terminal for the report payload: the history
		// and recipient states that came with it belong to a delivery the
		// cancellation superseded and must not overwrite what was stored.
		if isCancellationState(current) || isCancellationState(message.State) {
			applied = true
			return nil
		}

		for _, v := range message.States {
			if isCancellationState(v.State) {
				continue
			}

			if err := upsertStateHistory(tx, message.ID, v.State, v.UpdatedAt); err != nil {
				return err
			}
		}

		for _, v := range message.Recipients {
			if err := tx.Model((*messageRecipientModel)(nil)).
				Where("message_id = ? AND phone_number = ?", message.ID, v.PhoneNumber).
				Select("state", "error").
				Updates(map[string]any{"state": v.State, "error": v.Error}).Error; err != nil {
				return err
			}
		}

		applied = true
		return nil
	})

	if err != nil {
		return false, fmt.Errorf("failed to update message state: %w", err)
	}

	return applied, nil
}

// applyReportedState transitions current to reported and reports whether the
// report payload (state history and recipients) should be applied. Cancellation
// confirmations are recorded here and need no payload; acknowledgements of an
// already recorded cancellation are ignored. A report that would undo a
// cancellation is refused with ErrMessageStateLocked.
func applyReportedState(tx *gorm.DB, messageID uint64, current, reported ProcessingState) (bool, error) {
	switch reported {
	case ProcessingStateCancelling:
		// Only the server starts a cancellation; a device report can at most
		// confirm it, which records nothing new. Never downgrade Cancelled.
		// A report for a message that was already processed is ignored too: the
		// device cannot retroactively cancel a message the server already moved on.
		return false, nil

	case ProcessingStateCancelled:
		switch {
		case current == ProcessingStateCancelled:
			return false, nil
		case current == ProcessingStatePending || current == ProcessingStateCancelling:
			res := tx.Model((*messageModel)(nil)).
				Where("id = ? AND state IN ?", messageID, cancellableStates).
				Update("state", ProcessingStateCancelled)
			if res.Error != nil {
				return false, res.Error
			}

			if res.RowsAffected == 0 {
				return false, ErrMessageStateLocked
			}

			return false, upsertStateHistory(tx, messageID, ProcessingStateCancelled, time.Now())
		default:
			// The message was already processed: it can no longer be cancelled.
			return false, ErrMessageStateLocked
		}

	default:
		if isCancellationState(current) {
			return false, ErrMessageStateLocked
		}

		// Guard the write with the state read above: an UPDATE in MySQL is a
		// current read, so if a cancellation committed in between the WHERE no
		// longer matches and the cancellation is not overwritten, even from
		// another instance.
		res := tx.Model((*messageModel)(nil)).
			Where("id = ? AND state = ?", messageID, current).
			Update("state", reported)
		if res.Error != nil {
			return false, res.Error
		}

		if res.RowsAffected == 0 && current != reported {
			// MySQL does not count a row whose value did not change, so zero is
			// ambiguous: either the message already had the reported state, or it
			// moved on in the meantime. Only the second case is a skipped write
			// that must not be overwritten, and it is the one where the reported
			// state differs from the state read above.
			return false, ErrMessageStateLocked
		}

		// The state did not change, but the report still carries history and
		// recipient progress (e.g. a repeated "Sent" with per-recipient updates).
		return true, nil
	}
}

func upsertStateHistory(tx *gorm.DB, messageID uint64, state ProcessingState, updatedAt time.Time) error {
	v := messageStateModel{
		MessageID: messageID,
		State:     state,
		UpdatedAt: updatedAt,
	}

	if err := tx.Model(&v).Clauses(clause.OnConflict{
		DoNothing: true,
	}).Create(&v).Error; err != nil {
		return fmt.Errorf("failed to record message state: %w", err)
	}

	return nil
}

func (r *Repository) HashProcessed(ctx context.Context, ids []uint64) (int64, error) {
	rawSQL := "UPDATE `messages` `m`, `message_recipients` `r`\n" +
		"SET `m`.`is_hashed` = true, `m`.`content` = SHA2(COALESCE(JSON_VALUE(`content`, '$.text'), JSON_VALUE(`content`, '$.data'), JSON_VALUE(`content`, '$.subject'), JSON_EXTRACT(`content`, '$.attachments')), 256), `r`.`phone_number` = LEFT(SHA2(phone_number, 256), 16)\n" +
		"WHERE `m`.`id` = `r`.`message_id` AND `m`.`is_hashed` = false AND `m`.`is_encrypted` = false AND `m`.`state` NOT IN ('Pending', 'Cancelling')"
	params := []any{}
	if len(ids) > 0 {
		rawSQL += " AND `m`.`id` IN (?)"
		params = append(params, ids)
	}

	res := r.db.WithContext(ctx).
		Exec(rawSQL, params...)
	if res.Error != nil {
		return 0, fmt.Errorf("sql error: %w", res.Error)
	}

	return res.RowsAffected, nil
}

// CancelMessage transitions a pending message to Cancelling state.
//
// The transition is conditional on the message still being Pending, so a state
// report that already moved the message to Processed/Failed wins and the cancel
// is refused without changing anything. The Cancelling entry is recorded in the
// state history in the same transaction.
func (r *Repository) CancelMessage(userID string, id string) error {
	err := r.db.Transaction(func(tx *gorm.DB) error {
		var message messageModel
		if err := tx.Model((*messageModel)(nil)).
			Select("id", "state").
			Where("ext_id = ? AND user_id = ?", id, userID).
			Take(&message).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrMessageNotFound
			}

			return fmt.Errorf("failed to read message: %w", err)
		}

		res := tx.Model((*messageModel)(nil)).
			Where("id = ? AND state = ?", message.ID, ProcessingStatePending).
			Update("state", ProcessingStateCancelling)
		if res.Error != nil {
			return fmt.Errorf("failed to cancel message: %w", res.Error)
		}

		if res.RowsAffected == 0 {
			return ErrMessageNotPending
		}

		return upsertStateHistory(tx, message.ID, ProcessingStateCancelling, time.Now())
	})

	if err != nil {
		return fmt.Errorf("failed to cancel message: %w", err)
	}

	return nil
}

func (r *Repository) Cleanup(ctx context.Context, until time.Time) (int64, error) {
	res := r.db.
		WithContext(ctx).
		Where("state NOT IN ?", []ProcessingState{ProcessingStatePending, ProcessingStateCancelling}).
		Where("created_at < ?", until).
		Delete(new(messageModel))
	return res.RowsAffected, res.Error
}

func (r *Repository) CountPending(ctx context.Context, deviceID string) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Where("device_id = ?", deviceID).
		Where("state = ?", ProcessingStatePending).
		Where("schedule_at IS NULL OR schedule_at <= ?", time.Now()).
		Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count pending messages: %w", err)
	}
	return count, nil
}

func (r *Repository) GetOldestPendingTime(ctx context.Context, deviceID string) (*time.Time, error) {
	var msg messageModel
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Select("created_at").
		Where("device_id = ?", deviceID).
		Where("state = ?", ProcessingStatePending).
		Where("schedule_at IS NULL OR schedule_at <= ?", time.Now()).
		Order("id ASC").
		First(&msg).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil //nolint:nilnil // special meaning
		}
		return nil, fmt.Errorf("failed to get oldest pending message: %w", err)
	}
	return &msg.CreatedAt, nil
}

func (r *Repository) GetStatesInTimeWindow(
	ctx context.Context,
	deviceID string,
	since time.Time,
	limit int,
) ([]ProcessingState, error) {
	var states []ProcessingState
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Select("state").
		Where("device_id = ? AND created_at >= ?", deviceID, since).
		Order("id DESC").
		Limit(limit).
		Pluck("state", &states).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get failed message states in time window: %w", err)
	}
	return states, nil
}
