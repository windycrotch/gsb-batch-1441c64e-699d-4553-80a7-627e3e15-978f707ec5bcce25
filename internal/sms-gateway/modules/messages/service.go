package messages

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/db"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"github.com/capcom6/go-helpers/anys"
	"github.com/capcom6/go-helpers/slices"
	"github.com/nyaruka/phonenumbers"
	"github.com/samber/lo"
	"go.uber.org/zap"
)

type EnqueueOptions struct {
	SkipPhoneValidation bool
}

// eventNotifier publishes device notifications. *events.Service implements it;
// the interface keeps the service testable without the whole event stack.
type eventNotifier interface {
	Notify(userID string, deviceID *string, event events.Event) error
}

type Service struct {
	config Config

	limiter   *Limiter
	messages  *Repository
	eventsSvc eventNotifier

	metrics       *metrics
	cache         *stateCache
	countCache    *countCache
	hashingWorker *hashingWorker

	// messageLocks serializes state reports and cancellations of one message.
	messageLocks *keyedMutex

	logger *zap.Logger
	idgen  func() string
}

func NewService(
	config Config,

	limiter *Limiter,
	messages *Repository,
	eventsSvc *events.Service,

	metrics *metrics,
	cache *stateCache,
	countCache *countCache,
	hashingTask *hashingWorker,

	logger *zap.Logger,
	idgen db.IDGen,
) *Service {
	return &Service{
		config: config,

		limiter:   limiter,
		messages:  messages,
		eventsSvc: eventsSvc,

		metrics:       metrics,
		cache:         cache,
		countCache:    countCache,
		hashingWorker: hashingTask,

		messageLocks: newKeyedMutex(),

		logger: logger,
		idgen:  idgen,
	}
}

func (s *Service) RunBackgroundTasks(ctx context.Context, wg *sync.WaitGroup) {
	wg.Go(func() {
		s.hashingWorker.Run(ctx)
	})
	wg.Go(func() {
		s.limiter.Run(ctx)
	})
}

func (s *Service) SelectPending(deviceID string, order Order) ([]Message, error) {
	if order == "" {
		order = MessagesOrderLIFO
	}

	messages, err := s.messages.listPending(deviceID, order)
	if err != nil {
		return nil, err
	}

	return slices.MapOrError(messages, messageToDomain) //nolint:wrapcheck // already wrapped
}

func (s *Service) UpdateState(device *devices.Device, message MessageStateInput) error {
	if message.State == ProcessingStatePending {
		message.State = ProcessingStateProcessed
	}

	// Serialize with CancelMessage on the same message: the report must observe
	// either the state before the cancellation or after it, never a partially
	// applied one, and the cached snapshot must match that observation.
	unlock := s.messageLocks.Lock(messageLockKey(device.UserID, message.ID))
	defer unlock()

	existing, err := s.messages.get(
		*new(SelectFilter).WithExtID(message.ID).WithDeviceID(device.ID),
		*new(SelectOptions).IncludeContent(),
	)
	if err != nil {
		return err
	}

	existing.State = message.State
	existing.States = lo.MapToSlice(
		message.States,
		func(key string, value time.Time) messageStateModel {
			return messageStateModel{
				ID:        0,
				MessageID: existing.ID,
				State:     ProcessingState(key),
				UpdatedAt: value,
			}
		},
	)
	existing.Recipients = s.recipientsStateToModel(message.Recipients, existing.IsHashed)

	applied, updErr := s.messages.updateStateFromDevice(&existing)
	if updErr != nil {
		// A report that would overwrite a cancellation is not an error the device
		// can act on: the cancel request already won, so treat it as a no-op.
		if errors.Is(updErr, ErrMessageStateLocked) {
			s.logger.Debug(
				"ignored message state report that would overwrite cancellation",
				zap.String("id", message.ID),
				zap.String("state", string(message.State)),
			)
			return nil
		}

		return updErr
	}

	if !applied {
		return nil
	}

	// Reload the stored message so the cached state (including the state history
	// and recipient states) matches what a later read from the database returns.
	stored, reloadErr := s.messages.get(
		*new(SelectFilter).WithExtID(message.ID).WithDeviceID(device.ID),
		*new(SelectOptions).IncludeContent().IncludeRecipients().IncludeStates(),
	)
	if reloadErr != nil {
		if errors.Is(reloadErr, ErrMessageNotFound) {
			return nil
		}

		return reloadErr
	}

	state, err := stored.toStateDomain()
	if err != nil {
		return err
	}

	if cacheErr := s.cache.Set(
		context.Background(),
		device.UserID,
		stored.ExtID,
		state,
	); cacheErr != nil {
		s.logger.Warn("failed to cache message", zap.String("id", stored.ExtID), zap.Error(cacheErr))
	}
	s.hashingWorker.Enqueue(stored.ID)
	s.metrics.IncTotal(string(stored.State))

	return nil
}

func (s *Service) SelectStates(
	userID string,
	filter SelectFilter,
	options SelectOptions,
) ([]MessageState, int64, error) {
	filter.UserID = userID

	total, hit, err := s.countCache.Count(filter.hash(), func() (int64, error) {
		return s.messages.count(filter)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count messages: %w", err)
	}
	s.metrics.IncCountCache(hit)

	messages, err := s.messages.find(filter, options)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to select messages: %w", err)
	}

	result, err := slices.MapOrError(
		messages,
		func(m messageModel) (*MessageState, error) {
			return m.toStateDomain()
		},
	)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to map messages: %w", err)
	}

	return lo.FromSlicePtr(result), total, nil
}

func (s *Service) GetState(userID string, id string) (*MessageState, error) {
	state, err := s.cache.Get(context.Background(), userID, id)
	if err == nil {
		s.metrics.IncCache(true)

		// Cache nil entries represent "not found" and prevent repeated lookups
		if state == nil {
			return nil, ErrMessageNotFound
		}
		return state, nil
	}
	s.metrics.IncCache(false)

	return s.reloadState(userID, id)
}

// reloadState reads the message from the database and refreshes the cached
// snapshot with what it read, bypassing the cache.
func (s *Service) reloadState(userID string, id string) (*MessageState, error) {
	message, err := s.messages.get(
		*new(SelectFilter).WithExtID(id).WithUserID(userID),
		*new(SelectOptions).IncludeRecipients().IncludeDevice().IncludeStates().IncludeContent(),
	)
	if err != nil {
		if errors.Is(err, ErrMessageNotFound) {
			if cacheErr := s.cache.Set(context.Background(), userID, id, nil); cacheErr != nil {
				s.logger.Warn("failed to cache message", zap.String("id", id), zap.Error(cacheErr))
			}
		}

		return nil, err
	}

	state, err := message.toStateDomain()
	if err != nil {
		return nil, err
	}

	if cacheErr := s.cache.Set(context.Background(), userID, id, state); cacheErr != nil {
		s.logger.Warn("failed to cache message", zap.String("id", id), zap.Error(cacheErr))
	}

	return state, nil
}

// CancelMessage transitions a pending message to Cancelling state.
// Returns an error if the message is not in Pending state.
func (s *Service) CancelMessage(userID string, id string) (*MessageState, error) {
	// Serialize with UpdateState on the same message so the state read below, the
	// transition and the cache write cannot interleave with a device report.
	unlock := s.messageLocks.Lock(messageLockKey(userID, id))
	defer unlock()

	message, err := s.messages.get(
		*new(SelectFilter).WithExtID(id).WithUserID(userID),
		*new(SelectOptions).IncludeDevice().IncludeStates(),
	)
	if err != nil {
		return nil, err
	}

	if cancelErr := s.messages.CancelMessage(userID, id); cancelErr != nil {
		return nil, cancelErr
	}

	if cacheErr := s.cache.Delete(context.Background(), userID, id); cacheErr != nil {
		s.logger.Warn("failed to invalidate message cache", zap.String("id", id), zap.Error(cacheErr))
	}

	// Read the state after the transition while still holding the lock and skip
	// the cache read, so the returned and cached state is the cancellation state
	// even if the delete below failed or a report raced with this request. The
	// reload also refreshes the cached snapshot with what the database holds.
	state, stateErr := s.reloadState(userID, id)
	if stateErr != nil {
		return nil, stateErr
	}

	// Notify device about cancellation
	go func(userID, deviceID, messageID string) {
		if ntfErr := s.eventsSvc.Notify(userID, &deviceID, events.NewMessageCancelledEvent(messageID)); ntfErr != nil {
			s.logger.Error(
				"failed to notify device about cancellation",
				zap.Error(ntfErr),
				zap.String("user_id", userID),
				zap.String("device_id", deviceID),
			)
		}
	}(userID, message.DeviceID, id)

	return state, nil
}

func (s *Service) Enqueue(
	ctx context.Context,
	device devices.Device,
	message MessageInput,
	opts EnqueueOptions,
) (*MessageState, error) {
	// Trigger async queue stats refresh for this device
	if err := s.limiter.Refresh(ctx, device.ID); err != nil {
		s.logger.Error("failed to refresh queue stats", zap.String("device_id", device.ID), zap.Error(err))
	}

	if err := s.limiter.Check(ctx, device.ID); err != nil {
		return nil, err
	}

	msg, err := s.prepareMessage(device, message, opts)
	if err != nil {
		s.limiter.Release(device.ID)
		return nil, err
	}

	if insErr := s.messages.Insert(msg); insErr != nil {
		s.limiter.Release(device.ID)
		return nil, insErr
	}

	// The message is stored: it is no longer in flight, but its slot stays
	// reserved until the next stats refresh counts it.
	s.limiter.Commit(device.ID)

	state, err := msg.toStateDomain()
	if err != nil {
		return nil, err
	}

	if cacheErr := s.cache.Set(
		context.Background(),
		device.UserID,
		msg.ExtID,
		state,
	); cacheErr != nil {
		s.logger.Warn("failed to cache message", zap.String("id", msg.ExtID), zap.Error(cacheErr))
	}
	s.metrics.IncTotal(string(msg.State))

	go func(userID, deviceID string) {
		if ntfErr := s.eventsSvc.Notify(userID, &deviceID, events.NewMessageEnqueuedEvent()); ntfErr != nil {
			s.logger.Error(
				"failed to notify device",
				zap.Error(ntfErr),
				zap.String("user_id", userID),
				zap.String("device_id", deviceID),
			)
		}
	}(device.UserID, device.ID)

	return state, nil
}

func (s *Service) prepareMessage(
	device devices.Device,
	message MessageInput,
	opts EnqueueOptions,
) (*messageModel, error) {
	var phone string
	var err error
	for i, v := range message.PhoneNumbers {
		if message.IsEncrypted || opts.SkipPhoneValidation {
			phone = v
		} else {
			if phone, err = cleanPhoneNumber(v); err != nil {
				return nil, fmt.Errorf("failed to use phone in row %d: %w", i+1, err)
			}
		}

		message.PhoneNumbers[i] = phone
	}

	seen := make(map[string]struct{}, len(message.PhoneNumbers))
	for _, phone := range message.PhoneNumbers {
		if _, ok := seen[phone]; ok {
			return nil, ValidationError("phone numbers must be unique")
		}
		seen[phone] = struct{}{}
	}

	validUntil := message.ValidUntil
	if message.TTL != nil && *message.TTL > 0 {
		//nolint:gosec // not a problem
		validUntil = new(
			time.Now().Add(time.Duration(*message.TTL) * time.Second),
		)
	}

	if message.ScheduleAt != nil && validUntil != nil && message.ScheduleAt.After(*validUntil) {
		return nil, ValidationError("scheduleAt must be less than or equal to validUntil")
	}

	msg := newMessageModel(
		device.UserID,
		message.ID,
		device.ID,
		message.PhoneNumbers,
		int8(message.Priority),
		message.SimNumber,
		validUntil,
		message.ScheduleAt,
		anys.OrDefault(message.WithDeliveryReport, true),
		message.IsEncrypted,
	)

	if setErr := setMessageContent(msg, message); setErr != nil {
		return nil, setErr
	}

	if msg.ExtID == "" {
		msg.ExtID = s.idgen()
	}

	return msg, nil
}

func setMessageContent(msg *messageModel, message MessageInput) error {
	switch {
	case message.TextContent != nil:
		if setErr := msg.SetTextContent(*message.TextContent); setErr != nil {
			return fmt.Errorf("failed to set text content: %w", setErr)
		}
	case message.DataContent != nil:
		if setErr := msg.SetDataContent(*message.DataContent); setErr != nil {
			return fmt.Errorf("failed to set data content: %w", setErr)
		}
	case message.MmsContent != nil:
		if setErr := msg.SetMultimediaContent(*message.MmsContent); setErr != nil {
			return fmt.Errorf("failed to set mms content: %w", setErr)
		}
	default:
		return ErrNoContent
	}

	return nil
}

/////////////////////////////////////////////////////////////////////////////

func (s *Service) recipientsStateToModel(input []smsgateway.RecipientState, hash bool) []messageRecipientModel {
	output := make([]messageRecipientModel, len(input))

	for i, v := range input {
		phoneNumber := v.PhoneNumber
		if len(phoneNumber) > 0 && phoneNumber[0] != '+' {
			// compatibility with Android app before 1.1.1
			phoneNumber = "+" + phoneNumber
		}

		if v.State == smsgateway.ProcessingStatePending {
			v.State = smsgateway.ProcessingStateProcessed
		}

		if hash {
			phoneNumber = fmt.Sprintf("%x", sha256.Sum256([]byte(phoneNumber)))[:16]
		}

		output[i] = newMessageRecipient(
			phoneNumber,
			ProcessingState(v.State),
			v.Error,
		)
	}

	return output
}

func cleanPhoneNumber(input string) (string, error) {
	phone, err := phonenumbers.Parse(input, "RU")
	if err != nil {
		return input, ValidationError(fmt.Sprintf("failed to parse phone number: %s", err.Error()))
	}

	if !phonenumbers.IsValidNumber(phone) {
		return input, ValidationError("invalid phone number")
	}

	phoneNumberType := phonenumbers.GetNumberType(phone)
	if phoneNumberType != phonenumbers.MOBILE && phoneNumberType != phonenumbers.FIXED_LINE_OR_MOBILE {
		return input, ValidationError("not mobile phone number")
	}

	return phonenumbers.Format(phone, phonenumbers.E164), nil
}
