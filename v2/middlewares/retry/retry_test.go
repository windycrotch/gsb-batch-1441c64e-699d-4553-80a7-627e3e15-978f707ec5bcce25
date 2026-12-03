package retry_test

import (
	"context"
	"errors"
	"testing"

	"github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/stretchr/testify/assert"

	"github.com/honestbank/kp/v2/internal/retrycounter"
	"github.com/honestbank/kp/v2/middlewares/deadletter"
	"github.com/honestbank/kp/v2/middlewares/retry"
	"github.com/honestbank/kp/v2/producer"
)

type producerMock struct {
	produceRaw func(message *kafka.Message) error
}

func (r producerMock) Flush() error {
	return nil
}

func (r producerMock) Produce(context context.Context, message any) error {
	return nil
}

func (r producerMock) ProduceRaw(message *kafka.Message) error {
	return r.produceRaw(message)
}

func (r producerMock) Events() <-chan kafka.Event { return nil }

func (r producerMock) Close() {}

func newProducer(cb func(item *kafka.Message) error) producer.Producer[any] {
	return producerMock{produceRaw: cb}
}

func TestRetry_Process(t *testing.T) {
	t.Run("if message processing succeeds, it returns nil without retrying", func(t *testing.T) {
		middleware := retry.NewRetryMiddleware(nil, nil)
		assert.NotPanics(t, func() {
			err := middleware.Process(context.Background(), nil, func(ctx context.Context, item *kafka.Message) error {
				return nil
			})
			assert.NoError(t, err)
		})
	})

	t.Run("producing message works and increments the retry count", func(t *testing.T) {
		middleware := retry.NewRetryMiddleware(newProducer(func(item *kafka.Message) error {
			return nil
		}), func(err error) {
			t.FailNow()
		})
		msg := &kafka.Message{}
		middleware.Process(context.Background(), msg, func(ctx context.Context, item *kafka.Message) error {
			assert.Equal(t, 0, retrycounter.GetCount(item))
			return errors.New("random error")
		})
		middleware.Process(context.Background(), msg, func(ctx context.Context, item *kafka.Message) error {
			assert.Equal(t, 1, retrycounter.GetCount(item))
			return errors.New("random error")
		})
		middleware.Process(context.Background(), msg, func(ctx context.Context, item *kafka.Message) error {
			assert.Equal(t, 2, retrycounter.GetCount(item))
			return errors.New("random error")
		})
	})

	t.Run("if producing fails while retrying, we get a callback", func(t *testing.T) {
		called := false
		middleware := retry.NewRetryMiddleware(newProducer(func(item *kafka.Message) error {
			return errors.New("some error")
		}), func(err error) {
			called = true
		})
		msg := &kafka.Message{}
		middleware.Process(context.Background(), msg, func(ctx context.Context, item *kafka.Message) error {
			assert.Equal(t, 0, retrycounter.GetCount(item))
			return errors.New("random error")
		})
		assert.True(t, called)
	})

	t.Run("if producing fails while retrying, the error is not swallowed", func(t *testing.T) {
		produceErr := errors.New("produce failed")
		middleware := retry.NewRetryMiddleware(newProducer(func(item *kafka.Message) error {
			return produceErr
		}), func(err error) {})
		msg := &kafka.Message{Value: []byte("original-value")}
		err := middleware.Process(context.Background(), msg, func(ctx context.Context, item *kafka.Message) error {
			return errors.New("random error")
		})
		assert.ErrorIs(t, err, produceErr)
		// the original message is untouched apart from the incremented count,
		// so it can be processed again
		assert.Equal(t, "original-value", string(msg.Value))
		assert.Equal(t, 1, retrycounter.GetCount(msg))
	})

	t.Run("the incremented retry count is written to the produced message headers", func(t *testing.T) {
		var produced *kafka.Message
		middleware := retry.NewRetryMiddleware(newProducer(func(item *kafka.Message) error {
			produced = item
			return nil
		}), func(err error) {
			t.FailNow()
		})
		msg := &kafka.Message{}
		retrycounter.SetCount(msg, 2)
		err := middleware.Process(context.Background(), msg, func(ctx context.Context, item *kafka.Message) error {
			return errors.New("random error")
		})
		assert.NoError(t, err)
		assert.NotNil(t, produced)
		assert.Equal(t, 3, retrycounter.GetCount(produced))
	})

	t.Run("a dead letter produce failure is propagated without re-queueing the message", func(t *testing.T) {
		produceErr := &deadletter.ProduceError{Err: errors.New("dead letter topic unavailable")}
		retryProduced := false
		middleware := retry.NewRetryMiddleware(newProducer(func(item *kafka.Message) error {
			retryProduced = true
			return nil
		}), func(err error) {
			t.FailNow()
		})
		msg := &kafka.Message{}
		retrycounter.SetCount(msg, 3)
		err := middleware.Process(context.Background(), msg, func(ctx context.Context, item *kafka.Message) error {
			return produceErr
		})
		assert.ErrorIs(t, err, produceErr)
		assert.False(t, retryProduced, "retrying stops once the deadletter middleware took over")
		assert.Equal(t, 3, retrycounter.GetCount(msg), "the count is not incremented for a dead letter produce failure")
	})
}
