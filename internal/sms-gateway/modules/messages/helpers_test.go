//nolint:testpackage // the repository, limiter and keyed locks are unexported and are exercised directly.
package messages

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	cacheImpl "github.com/go-core-fx/cachefx/cache"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	testUserID   = "user-test"
	testDeviceID = "device-test"
)

// testMetrics is created once per test binary: newMetrics registers collectors
// with the default Prometheus registry, so a second call would panic.
var (
	testMetricsOnce sync.Once
	testMetrics     *metrics
)

func getTestMetrics() *metrics {
	testMetricsOnce.Do(func() {
		testMetrics = newMetrics()
	})

	return testMetrics
}

func newTestRepository(t *testing.T) *Repository {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Discard,
	})
	require.NoError(t, err)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	require.NoError(t, db.Exec(`CREATE TABLE messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id text NOT NULL,
		device_id text NOT NULL,
		ext_id text NOT NULL,
		type text NOT NULL DEFAULT 'Text',
		content text NOT NULL DEFAULT '{}',
		state text NOT NULL DEFAULT 'Pending',
		valid_until datetime,
		schedule_at datetime,
		sim_number integer,
		with_delivery_report integer NOT NULL DEFAULT 1,
		priority integer NOT NULL DEFAULT 0,
		is_hashed integer NOT NULL DEFAULT 0,
		is_encrypted integer NOT NULL DEFAULT 0,
		created_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
		deleted_at datetime,
		UNIQUE (device_id, ext_id)
	)`).Error)

	require.NoError(t, db.Exec(`CREATE TABLE message_recipients (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		message_id integer NOT NULL,
		phone_number text NOT NULL,
		state text NOT NULL DEFAULT 'Pending',
		error text,
		UNIQUE (message_id, phone_number)
	)`).Error)

	require.NoError(t, db.Exec(`CREATE TABLE message_states (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		message_id integer NOT NULL,
		state text NOT NULL,
		updated_at datetime NOT NULL,
		UNIQUE (message_id, state)
	)`).Error)

	return NewRepository(db)
}

func insertTestMessage(t *testing.T, repo *Repository, deviceID, extID string) *messageModel {
	t.Helper()

	message := newMessageModel(testUserID, extID, deviceID, []string{"+79990001234"}, 0, nil, nil, nil, true, false)
	require.NoError(t, repo.Insert(message))

	return message
}

func insertTestScheduledMessage(
	t *testing.T, repo *Repository, deviceID, extID string, scheduleAt time.Time,
) *messageModel {
	t.Helper()

	message := newMessageModel(
		testUserID, extID, deviceID, []string{"+79990001234"}, 0, nil, nil, &scheduleAt, true, false,
	)
	require.NoError(t, repo.Insert(message))

	return message
}

func loadTestMessage(t *testing.T, repo *Repository, id uint64) messageModel {
	t.Helper()

	var message messageModel
	require.NoError(t, repo.db.Model((*messageModel)(nil)).
		Where("id = ?", id).
		Take(&message).Error)

	return message
}

func loadTestStates(t *testing.T, repo *Repository, id uint64) []messageStateModel {
	t.Helper()

	var states []messageStateModel
	require.NoError(t, repo.db.Where("message_id = ?", id).Order("id ASC").Find(&states).Error)

	return states
}

func loadTestRecipients(t *testing.T, repo *Repository, id uint64) []messageRecipientModel {
	t.Helper()

	var recipients []messageRecipientModel
	require.NoError(t, repo.db.Where("message_id = ?", id).Order("id ASC").Find(&recipients).Error)

	return recipients
}

func newTestLimiter(t *testing.T, repo *Repository, storage cacheImpl.Cache, config QueueConfig) *Limiter {
	t.Helper()

	return NewLimiter(config, repo, storage, getTestMetrics(), zap.NewNop())
}

func refreshNow(ctx context.Context, limiter *Limiter, deviceID string) {
	limiter.processOne(ctx, deviceID)
}

func setLimitItem(t *testing.T, limiter *Limiter, deviceID string, pending int64, reason string) error {
	t.Helper()

	return limiter.cache.Set(context.Background(), limiter.makeKey(deviceID), &limitItem{
		Pending: pending,
		Reason:  reason,
	})
}

func getLimitItem(ctx context.Context, limiter *Limiter, deviceID string) (*limitItem, error) {
	item, err := limiter.cache.Get(ctx, limiter.makeKey(deviceID))
	if err != nil {
		return nil, err
	}

	return item, nil
}

func deleteLimitItem(ctx context.Context, limiter *Limiter, deviceID string) error {
	return limiter.cache.Delete(ctx, limiter.makeKey(deviceID))
}

// errorCache wraps a cache and injects failures on the selected operations,
// so the limiter's failure paths can be exercised deterministically.
type errorCache struct {
	cacheImpl.Cache

	getErr error
	setErr error
}

func (c *errorCache) Get(ctx context.Context, key string, opts ...cacheImpl.GetOption) ([]byte, error) {
	if c.getErr != nil {
		return nil, c.getErr
	}

	return c.Cache.Get(ctx, key, opts...)
}

func (c *errorCache) Set(ctx context.Context, key string, value []byte, opts ...cacheImpl.Option) error {
	if c.setErr != nil {
		return c.setErr
	}

	return c.Cache.Set(ctx, key, value, opts...)
}

var errCacheBoom = errors.New("cache boom")

// messageStateInputForTest builds a device report without exposing the
// smsgateway types to the test bodies.
func messageStateInputForTest(
	id string,
	state ProcessingState,
	states map[string]time.Time,
	recipients []recipientStateForTest,
) MessageStateInput {
	input := MessageStateInput{
		ID:     id,
		State:  state,
		States: states,
	}

	for _, v := range recipients {
		input.Recipients = append(input.Recipients, smsgateway.RecipientState{
			PhoneNumber: v.PhoneNumber,
			State:       smsgateway.ProcessingState(v.State),
			Error:       v.Error,
		})
	}

	return input
}

type recipientStateForTest struct {
	PhoneNumber string
	State       ProcessingState
	Error       *string
}
