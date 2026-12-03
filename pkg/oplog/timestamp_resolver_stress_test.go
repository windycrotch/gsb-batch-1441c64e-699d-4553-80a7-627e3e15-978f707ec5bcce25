package oplog

import (
	"go.mongodb.org/mongo-driver/bson/primitive"
	"sync"
	"sync/atomic"
	"testing"
)

// Stress test: many goroutines report repeatedly for each shard; every observed
// result must equal the expected earliest timestamp, and settlement must happen
// exactly once with the internal state fully drained.
func TestTimestampResolverEarliest_StressInvariants(t *testing.T) {
	const shards = 8
	const goroutinesPerShard = 25
	resolver := NewTimestampResolverEarliest(shards, testLogger())

	// shard 0 holds the globally earliest monstache timestamp
	candidate := func(shard int) primitive.Timestamp {
		if shard == 0 {
			return primitive.Timestamp{T: 7, I: 2}
		}
		return primitive.Timestamp{T: uint32(100 + shard), I: 1}
	}
	expected := primitive.Timestamp{T: 7, I: 2}

	var mismatch int64
	var wg sync.WaitGroup
	barrier := make(chan struct{})

	for s := 0; s < shards; s++ {
		for g := 0; g < goroutinesPerShard; g++ {
			wg.Add(1)
			go func(shard int) {
				defer wg.Done()
				<-barrier
				// alternate sources: the earliest monstache value must still win
				source := TS_SOURCE_MONSTACHE
				if shard%2 == 0 {
					source = TS_SOURCE_OPLOG
				}
				if shard == 0 {
					source = TS_SOURCE_MONSTACHE
				}
				got := <-resolver.GetResumeTimestamp(shard, candidate(shard), source)
				if !got.Equal(expected) {
					atomic.AddInt64(&mismatch, 1)
				}
			}(s)
		}
	}
	close(barrier)
	wg.Wait()

	if atomic.LoadInt64(&mismatch) != 0 {
		t.Fatalf("%d callers observed an inconsistent timestamp", mismatch)
	}

	// internal invariants after full convergence
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	if !resolver.settled {
		t.Fatal("resolver must be settled after all shards reported")
	}
	if len(resolver.reported) != shards {
		t.Fatalf("expected %d distinct shards recorded, got %d", shards, len(resolver.reported))
	}
	if len(resolver.waiters) != 0 {
		t.Fatal("all waiters must have been drained at settlement")
	}
	if !resolver.result.Equal(expected) {
		t.Fatalf("settled result %d.%d != expected %d.%d",
			resolver.result.T, resolver.result.I, expected.T, expected.I)
	}
}
