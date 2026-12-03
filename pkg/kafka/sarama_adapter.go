package kafka

import (
	"github.com/IBM/sarama"

	"github.com/rasadov/EcommerceAPI/pkg/kafka/stream"
)

// NewSaramaMessageSource builds a production stream.MessageSource backed by a
// sarama client. groupID identifies the consumer group whose committed offsets
// are used to resume after a restart, so processing always continues from the
// last acknowledged message rather than from the newest one.
func NewSaramaMessageSource(brokers []string, groupID string, cfg *sarama.Config) (stream.MessageSource, error) {
	if cfg == nil {
		cfg = DefaultSaramaConfig()
	}

	client, err := sarama.NewClient(brokers, cfg)
	if err != nil {
		return nil, err
	}

	consumer, err := sarama.NewConsumerFromClient(client)
	if err != nil {
		_ = client.Close()
		return nil, err
	}

	offsetManager, err := sarama.NewOffsetManagerFromClient(groupID, client)
	if err != nil {
		_ = consumer.Close()
		_ = client.Close()
		return nil, err
	}

	return &saramaMessageSource{
		client:        client,
		consumer:      consumer,
		offsetManager: offsetManager,
	}, nil
}

// DefaultSaramaConfig returns a configuration tuned for at-least-once
// delivery: offsets are only committed by the explicit MarkProcessed calls and
// flushed when a stream closes.
func DefaultSaramaConfig() *sarama.Config {
	cfg := sarama.NewConfig()
	cfg.Consumer.Return.Errors = true
	cfg.Consumer.Offsets.Initial = sarama.OffsetOldest
	// MarkOffset hands offsets to the PartitionOffsetManager, which commits
	// periodically; an explicit commit is also performed on stream Close(), so
	// marked offsets survive a shutdown even before the interval elapses.
	cfg.Consumer.Offsets.AutoCommit.Enable = true
	return cfg
}

type saramaMessageSource struct {
	client        sarama.Client
	consumer      sarama.Consumer
	offsetManager sarama.OffsetManager
}

// Compile-time assertions that the sarama wiring satisfies the stream ports.
var (
	_ stream.MessageSource   = (*saramaMessageSource)(nil)
	_ stream.PartitionStream = (*saramaPartitionStream)(nil)
)

func (s *saramaMessageSource) Partitions(topic string) ([]int32, error) {
	return s.consumer.Partitions(topic)
}

func (s *saramaMessageSource) Consume(topic string, partition int32, fallbackOffset int64) (stream.PartitionStream, error) {
	pom, err := s.offsetManager.ManagePartition(topic, partition)
	if err != nil {
		return nil, err
	}

	// Resume from the committed offset when one exists; otherwise use the
	// requested start position (oldest by default).
	nextOffset := pom.NextOffset()
	if nextOffset < 0 {
		nextOffset = fallbackOffset
	}

	pc, err := s.consumer.ConsumePartition(topic, partition, nextOffset)
	if err != nil {
		_ = pom.Close()
		return nil, err
	}

	ps := &saramaPartitionStream{
		pc:       pc,
		pom:      pom,
		messages: make(chan *stream.Message, 256),
		errors:   make(chan error, 64),
	}
	ps.runForwarder()
	return ps, nil
}

func (s *saramaMessageSource) Close() error {
	// Per sarama's lifecycle, every PartitionOffsetManager is closed by its
	// partition stream first; closing the root OffsetManager here then flushes
	// the collected commits. The consumer and client release broker connections
	// afterwards. All closes are idempotent/tolerated being called once.
	_ = s.offsetManager.Close()
	_ = s.consumer.Close()
	return s.client.Close()
}

type saramaPartitionStream struct {
	pc  sarama.PartitionConsumer
	pom sarama.PartitionOffsetManager

	messages chan *stream.Message
	errors   chan error
	done     chan struct{}
}

func (s *saramaPartitionStream) runForwarder() {
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		for {
			select {
			case m, ok := <-s.pc.Messages():
				if !ok {
					return
				}
				if m == nil {
					continue
				}
				s.messages <- toStreamMessage(m)
			case err, ok := <-s.pc.Errors():
				if !ok {
					continue
				}
				if err != nil {
					s.errors <- err
				}
			case e, ok := <-s.pom.Errors():
				if !ok {
					continue
				}
				if e != nil {
					s.errors <- e.Err
				}
			}
		}
	}()
}

func (s *saramaPartitionStream) Messages() <-chan *stream.Message { return s.messages }

func (s *saramaPartitionStream) Errors() <-chan error { return s.errors }

// MarkProcessed records the next-to-consume offset (message offset + 1). It is
// only called after the handler has durably finished, so a crash before this
// point causes the message to be redelivered from the committed position.
func (s *saramaPartitionStream) MarkProcessed(m *stream.Message) {
	s.pom.MarkOffset(m.Offset+1, "")
}

func (s *saramaPartitionStream) AsyncClose() {
	s.pc.AsyncClose()
}

func (s *saramaPartitionStream) Close() error {
	// Wait for the forwarder to drain so MarkOffset calls already issued are
	// observed by the offset manager, then force a synchronous commit.
	<-s.done
	return s.pom.Close()
}

func toStreamMessage(m *sarama.ConsumerMessage) *stream.Message {
	headers := make([]stream.RecordHeader, 0, len(m.Headers))
	for _, h := range m.Headers {
		headers = append(headers, stream.RecordHeader{Key: h.Key, Value: h.Value})
	}
	return &stream.Message{
		Topic:     m.Topic,
		Partition: m.Partition,
		Offset:    m.Offset,
		Key:       m.Key,
		Value:     m.Value,
		Headers:   headers,
	}
}
