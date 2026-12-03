package messages

import "errors"

var (
	ErrMessageAlreadyExists  = errors.New("message with the same ID already exists")
	ErrMessageNotFound       = errors.New("message not found")
	ErrMultipleMessagesFound = errors.New("multiple messages found")
	ErrNoContent             = errors.New("no text, data or multimedia content")
	ErrMessageNotPending     = errors.New("message is not pending")
	ErrStaleCacheEntry       = errors.New("stale cache entry")
	ErrCountCacheResult      = errors.New("count cache returned an unexpected result")

	// ErrMessageStateLocked is returned when a device state report would overwrite
	// the state of a message that is being cancelled or has already been cancelled.
	// Callers must treat it as a no-op.
	ErrMessageStateLocked = errors.New("message state is locked by cancellation")

	ErrQueueLimitExceeded = errors.New("queue limits exceeded")
	// ErrQueueStatsUnavailable is returned when the cached queue statistics cannot
	// be read for a reason other than the key being absent.
	ErrQueueStatsUnavailable = errors.New("queue stats unavailable")
)

type ValidationError string

func (e ValidationError) Error() string {
	return string(e)
}
