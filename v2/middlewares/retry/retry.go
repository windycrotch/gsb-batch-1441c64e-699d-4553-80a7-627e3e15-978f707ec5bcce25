package retry

import (
	"context"
	"errors"

	"github.com/confluentinc/confluent-kafka-go/v2/kafka"

	"github.com/honestbank/kp/v2/internal/retrycounter"
	"github.com/honestbank/kp/v2/middlewares"
	"github.com/honestbank/kp/v2/middlewares/deadletter"
)

type retry struct {
	producer        Producer
	onProduceErrors func(err error)
}

type Producer interface {
	ProduceRaw(item *kafka.Message) error
}

func (r retry) Process(ctx context.Context, item *kafka.Message, next func(ctx context.Context, item *kafka.Message) error) error {
	err := next(ctx, item)
	if err == nil {
		return nil
	}
	var produceErr *deadletter.ProduceError
	if errors.As(err, &produceErr) {
		// The deadletter middleware already took responsibility for this
		// message: it reached the retry threshold and only the dead letter
		// produce failed. Retrying stops here, so the message is NOT
		// re-queued to the retry topic; the error still propagates so the
		// offset is not committed and the message can be processed again.
		return err
	}
	// Increment the failure count and write it back to the headers BEFORE
	// producing, so the message lands on the retry topic with the updated
	// count and a later consumer (even after a restart) resumes from it.
	retrycounter.SetCount(item, retrycounter.GetCount(item)+1)
	produceRawErr := r.producer.ProduceRaw(&kafka.Message{Value: item.Value, Key: item.Key, Headers: item.Headers, Timestamp: item.Timestamp, TimestampType: item.TimestampType, Opaque: item.Opaque})
	if produceRawErr != nil {
		if r.onProduceErrors != nil {
			r.onProduceErrors(produceRawErr)
		}
		// Do not swallow the error: the caller must not commit the offset, so
		// the original message stays available and can be processed again.
		return produceRawErr
	}

	return nil
}

func NewRetryMiddleware(producer Producer, onProduceErrors func(error)) middlewares.KPMiddleware[*kafka.Message] {
	return retry{onProduceErrors: onProduceErrors, producer: producer}
}
