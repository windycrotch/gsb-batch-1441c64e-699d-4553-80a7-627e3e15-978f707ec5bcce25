package stream

import (
	"errors"
	"sync"
)

// MemoryMessageSource is an in-process MessageSource used to exercise the full
// consumption loop deterministically without a broker. It models the same
// offset-commit semantics the sarama source relies on:
//
//   - streams deliver messages strictly in insertion order per partition;
//   - MarkProcessed advances a committed offset;
//   - closing a stream without marking leaves the offset untouched, modelling a
//     redelivery after restart;
//   - Reopen() creates fresh streams from the committed offsets, modelling a
//     service restart.
type MemoryMessageSource struct {
	mu sync.Mutex

	topic      string
	partitions map[int32][]*Message
	// committed[partition] is the next offset to consume.
	committed map[int32]int64

	activeStreams map[int32]*memoryPartitionStream
	closed        bool
}

// NewMemoryMessageSource creates a source whose messages are grouped into the
// given partitions.
func NewMemoryMessageSource(topic string, partitions map[int32][]*Message) *MemoryMessageSource {
	committed := make(map[int32]int64, len(partitions))
	for partition := range partitions {
		committed[partition] = -1
	}
	return &MemoryMessageSource{
		topic:         topic,
		partitions:    partitions,
		committed:     committed,
		activeStreams: make(map[int32]*memoryPartitionStream),
	}
}

// Compile-time assertions that the in-memory fakes satisfy the stream ports.
var (
	_ MessageSource   = (*MemoryMessageSource)(nil)
	_ PartitionStream = (*memoryPartitionStream)(nil)
	_ OffsetMarker    = (*memoryPartitionStream)(nil)
)

func (s *MemoryMessageSource) Partitions(topic string) ([]int32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if topic != s.topic {
		return nil, errors.New("unknown topic: " + topic)
	}
	partitions := make([]int32, 0, len(s.partitions))
	for p := range s.partitions {
		partitions = append(partitions, p)
	}
	return partitions, nil
}

func (s *MemoryMessageSource) Consume(topic string, partition int32, fallbackOffset int64) (PartitionStream, error) {
	if topic != s.topic {
		return nil, errors.New("unknown topic: " + topic)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("message source is closed")
	}

	start := s.committed[partition]
	if start < 0 {
		// Negative broker offsets (oldest/newest) both mean "beginning" for
		// the in-memory source.
		start = 0
	}

	stream := &memoryPartitionStream{
		source:    s,
		partition: partition,
		position:  start,
		messages:  make(chan *Message, 256),
		errors:    make(chan error, 8),
		closed:    make(chan struct{}),
	}
	for i := start; i < int64(len(s.partitions[partition])); i++ {
		stream.messages <- s.partitions[partition][i]
	}
	close(stream.messages)
	s.activeStreams[partition] = stream
	return stream, nil
}

// Reopen simulates a process restart: existing streams are discarded and new
// ones will resume from the committed offsets.
func (s *MemoryMessageSource) Reopen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, stream := range s.activeStreams {
		stream.markClosed()
	}
	s.activeStreams = make(map[int32]*memoryPartitionStream)
	s.closed = false
}

func (s *MemoryMessageSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, stream := range s.activeStreams {
		stream.markClosed()
	}
	return nil
}

// CommittedOffset exposes the next-to-consume offset for assertions.
func (s *MemoryMessageSource) CommittedOffset(partition int32) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committed[partition]
}

func (s *MemoryMessageSource) commit(partition int32, nextOffset int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if nextOffset > s.committed[partition] {
		s.committed[partition] = nextOffset
	}
}

type memoryPartitionStream struct {
	source    *MemoryMessageSource
	partition int32
	position  int64
	messages  chan *Message
	errors    chan error
	closeOnce sync.Once
	closed    chan struct{}
}

func (s *memoryPartitionStream) Messages() <-chan *Message { return s.messages }

func (s *memoryPartitionStream) Errors() <-chan error { return s.errors }

func (s *memoryPartitionStream) MarkProcessed(m *Message) {
	s.position = m.Offset + 1
	s.source.commit(s.partition, s.position)
}

func (s *memoryPartitionStream) AsyncClose() {}

func (s *memoryPartitionStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func (s *memoryPartitionStream) markClosed() {
	s.closeOnce.Do(func() { close(s.closed) })
}
