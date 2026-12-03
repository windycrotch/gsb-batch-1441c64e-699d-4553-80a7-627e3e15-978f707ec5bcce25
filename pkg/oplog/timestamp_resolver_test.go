package oplog

import (
	"go.mongodb.org/mongo-driver/bson/primitive"
	"log"
	"os"
	"sync"
	"testing"
	"time"
)

func testLogger() *log.Logger {
	return log.New(os.Stdout, "INFO ", log.Flags())
}

// Tests an earliest timestamp resolver with 3 mongodb shards
func TestTimestampResolverEarliest_GetResumeTimestamp_ThreeShards(t *testing.T) {
	resolver := NewTimestampResolverEarliest(3, testLogger())

	chanB := resolver.GetResumeTimestamp(
		1,
		// this value is not an expected result,
		// because values with source=monstache have a higher priority
		primitive.Timestamp{
			T: 3,
			I: 1,
		},
		TS_SOURCE_OPLOG,
	)
	chanC := resolver.GetResumeTimestamp(
		2,
		// this value is not an expected result,
		// because it's larger than the next one
		primitive.Timestamp{
			T: 10000,
			I: 10050,
		},
		TS_SOURCE_MONSTACHE,
	)
	chanA := resolver.GetResumeTimestamp(
		0,
		// this is  an expected result
		primitive.Timestamp{
			T: 10,
			I: 15,
		},
		TS_SOURCE_MONSTACHE,
	)

	resultA := <-chanA
	resultB := <-chanB
	resultC := <-chanC

	if resultA.T != 10 || resultA.I != 15 {
		t.Fatalf(
			"Expected an earliest timestamp to be 10.15, got %d.%d",
			resultA.T,
			resultA.I,
		)
	}

	if !resultB.Equal(resultA) || !resultC.Equal(resultA) {
		t.Fatalf(
			"An earliest timestamp must be consistent for all callers",
		)
	}

	repeatedCallResult := <-resolver.GetResumeTimestamp(1, primitive.Timestamp{
		T: 1,
		I: 1,
	}, TS_SOURCE_OPLOG)
	if !repeatedCallResult.Equal(resultA) {
		t.Fatalf(
			"A repeated call to GetResumeTimestamp must return a previously calculated timestamp; got %d.%d.",
			repeatedCallResult.T,
			repeatedCallResult.I,
		)
	}
}

// Tests an earliest timestamp resolver with a single mongodb shard
func TestTimestampResolverEarliest_GetResumeTimestamp_SingleShard(t *testing.T) {
	resolver := NewTimestampResolverEarliest(1, testLogger())

	result := <-resolver.GetResumeTimestamp(0, primitive.Timestamp{
		T: 1000,
		I: 3,
	}, TS_SOURCE_OPLOG)

	if result.T != 1000 || result.I != 3 {
		t.Fatalf(
			"Expected an earliest timestamp to be 1000.3, got %d.%d",
			result.T,
			result.I,
		)
	}
}

// With shard count 1, a single report must be immediately available,
// and repeated reports return the same settled result without waiting.
func TestTimestampResolverEarliest_SingleShard_ImmediateAndIdempotent(t *testing.T) {
	resolver := NewTimestampResolverEarliest(1, testLogger())

	ch := resolver.GetResumeTimestamp(0, primitive.Timestamp{T: 42, I: 7}, TS_SOURCE_MONSTACHE)

	select {
	case got := <-ch:
		if got.T != 42 || got.I != 7 {
			t.Fatalf("expected 42.7, got %d.%d", got.T, got.I)
		}
	case <-time.After(time.Second):
		t.Fatal("a single report for a 1-shard resolver must be immediately available")
	}

	// duplicate reports after settlement return the same result immediately
	for i := 0; i < 5; i++ {
		select {
		case got := <-resolver.GetResumeTimestamp(0, primitive.Timestamp{T: 1, I: 1}, TS_SOURCE_MONSTACHE):
			if got.T != 42 || got.I != 7 {
				t.Fatalf("settled result changed after duplicate report: got %d.%d", got.T, got.I)
			}
		case <-time.After(time.Second):
			t.Fatal("calls after settlement must return immediately")
		}
	}
}

// Duplicate reports from the same shard must neither settle the resolver early
// nor change the final result. No caller may be unblocked until every distinct
// shard has reported.
func TestTimestampResolverEarliest_DuplicateReportsDoNotSettleEarly(t *testing.T) {
	const shards = 3
	resolver := NewTimestampResolverEarliest(shards, testLogger())

	// shard 0 reports three times in a row; the resolver must not settle
	first := resolver.GetResumeTimestamp(0, primitive.Timestamp{T: 100, I: 1}, TS_SOURCE_MONSTACHE)
	resolver.GetResumeTimestamp(0, primitive.Timestamp{T: 50, I: 9}, TS_SOURCE_MONSTACHE)
	resolver.GetResumeTimestamp(0, primitive.Timestamp{T: 1, I: 1}, TS_SOURCE_OPLOG)

	select {
	case <-first:
		t.Fatal("resolver settled while only 1 of 3 distinct shards had reported")
	case <-time.After(50 * time.Millisecond):
	}

	// shard 1 (with duplicates) then shard 2 report
	resolver.GetResumeTimestamp(1, primitive.Timestamp{T: 200, I: 2}, TS_SOURCE_MONSTACHE)
	resolver.GetResumeTimestamp(1, primitive.Timestamp{T: 2, I: 2}, TS_SOURCE_MONSTACHE)
	last := resolver.GetResumeTimestamp(2, primitive.Timestamp{T: 300, I: 3}, TS_SOURCE_OPLOG)
	// an additional waiter registered by a duplicate report after settlement must
	// also observe the same result
	postSettle := resolver.GetResumeTimestamp(0, primitive.Timestamp{T: 1, I: 1}, TS_SOURCE_OPLOG)

	// only now is the result available; duplicates must not have influenced it
	got := <-last
	firstResult := <-first
	expected := primitive.Timestamp{T: 100, I: 1}
	if !got.Equal(expected) {
		t.Fatalf("expected earliest 100.1, got %d.%d", got.T, got.I)
	}

	// every waiter, including the earliest one and the duplicate-report one, got the same result
	if !firstResult.Equal(expected) {
		t.Fatalf("first waiter got inconsistent result %d.%d", firstResult.T, firstResult.I)
	}
	if r := <-postSettle; !r.Equal(expected) {
		t.Fatalf("post-settlement waiter got inconsistent result %d.%d", r.T, r.I)
	}
}

// Reports arriving out of order must still settle on the earliest timestamp
// with the source priority monstache > oplog.
func TestTimestampResolverEarliest_OutOfOrderAndSourcePriority(t *testing.T) {
	resolver := NewTimestampResolverEarliest(3, testLogger())

	// oplog timestamp is numerically smallest but must lose to monstache sources
	ch0 := resolver.GetResumeTimestamp(0, primitive.Timestamp{T: 5, I: 1}, TS_SOURCE_OPLOG)
	// later monstache timestamp wins over the smaller oplog one
	ch1 := resolver.GetResumeTimestamp(1, primitive.Timestamp{T: 500, I: 1}, TS_SOURCE_MONSTACHE)
	// earlier monstache timestamp is the final answer, reported last out of order
	ch2 := resolver.GetResumeTimestamp(2, primitive.Timestamp{T: 20, I: 4}, TS_SOURCE_MONSTACHE)

	expected := primitive.Timestamp{T: 20, I: 4}
	for i, ch := range []chan primitive.Timestamp{ch0, ch1, ch2} {
		select {
		case got := <-ch:
			if !got.Equal(expected) {
				t.Fatalf("caller %d got %d.%d, expected %d.%d", i, got.T, got.I, expected.T, expected.I)
			}
		case <-time.After(time.Second):
			t.Fatalf("caller %d was not unblocked after all shards reported", i)
		}
	}
}

// Under concurrent, interleaved and repeated reports every waiter must receive
// the same timestamp, and nobody may be unblocked before all distinct shards report.
func TestTimestampResolverEarliest_ConcurrentConsistency(t *testing.T) {
	const shards = 5
	const duplicates = 20
	resolver := NewTimestampResolverEarliest(shards, testLogger())

	// fixed, deterministic candidate per shard: shard i reports (100-i, 1), all monstache
	candidate := func(shard int) primitive.Timestamp {
		return primitive.Timestamp{T: uint32(100 - shard), I: 1}
	}
	expected := candidate(shards - 1) // smallest timestamp, shard 4 -> 96.1

	var wg sync.WaitGroup
	results := make([]primitive.Timestamp, shards*duplicates)
	start := make(chan struct{})

	for n := 0; n < shards*duplicates; n++ {
		shard := n % shards
		wg.Add(1)
		go func(n, shard int) {
			defer wg.Done()
			<-start
			ch := resolver.GetResumeTimestamp(shard, candidate(shard), TS_SOURCE_MONSTACHE)
			got := <-ch
			results[n] = primitive.Timestamp{T: got.T, I: got.I}
		}(n, shard)
	}

	close(start)
	wg.Wait()

	for n, got := range results {
		if !got.Equal(expected) {
			t.Fatalf("caller %d got %d.%d, expected %d.%d", n, got.T, got.I, expected.T, expected.I)
		}
	}

	// after settlement, further calls return immediately with the same result
	select {
	case got := <-resolver.GetResumeTimestamp(0, primitive.Timestamp{T: 1, I: 1}, TS_SOURCE_OPLOG):
		if !got.Equal(expected) {
			t.Fatalf("post-settlement call got %d.%d", got.T, got.I)
		}
	case <-time.After(time.Second):
		t.Fatal("post-settlement call blocked")
	}
}

// No caller may observe a result while the collection is still incomplete,
// even when waiters are already blocked on their channels.
func TestTimestampResolverEarliest_WaitersBlockUntilComplete(t *testing.T) {
	const shards = 4
	resolver := NewTimestampResolverEarliest(shards, testLogger())

	candidate := func(shard int) primitive.Timestamp {
		return primitive.Timestamp{T: uint32(10 + shard), I: 1}
	}

	// phase 1: shards 0..2 register waiters concurrently while the set stays incomplete
	var earlyWg sync.WaitGroup
	earlyResults := make(chan primitive.Timestamp, 3)
	earlyStart := make(chan struct{})
	for s := 0; s < shards-1; s++ {
		earlyWg.Add(1)
		go func(shard int) {
			defer earlyWg.Done()
			<-earlyStart
			ch := resolver.GetResumeTimestamp(shard, candidate(shard), TS_SOURCE_OPLOG)
			earlyResults <- <-ch
		}(s)
	}
	close(earlyStart)

	// give every goroutine time to register as a waiter, then prove nothing was delivered
	time.Sleep(100 * time.Millisecond)
	select {
	case got := <-earlyResults:
		t.Fatalf("waiter was unblocked prematurely with %d.%d", got.T, got.I)
	default:
	}

	// phase 2: the final distinct shard reports and settles the resolver exactly once
	lastCh := resolver.GetResumeTimestamp(shards-1, candidate(shards-1), TS_SOURCE_OPLOG)
	earlyWg.Wait()
	close(earlyResults)

	expected := primitive.Timestamp{T: 10, I: 1}
	count := 0
	for got := range earlyResults {
		count++
		if !got.Equal(expected) {
			t.Fatalf("early waiter got %d.%d, expected %d.%d", got.T, got.I, expected.T, expected.I)
		}
	}
	if count != shards-1 {
		t.Fatalf("expected %d early results, got %d", shards-1, count)
	}
	if got := <-lastCh; !got.Equal(expected) {
		t.Fatalf("final waiter got %d.%d, expected %d.%d", got.T, got.I, expected.T, expected.I)
	}
}

// An out-of-range shard id is a programming error and must panic rather than
// corrupt the resolver state.
func TestTimestampResolverEarliest_InvalidShardIDPanics(t *testing.T) {
	resolver := NewTimestampResolverEarliest(2, testLogger())

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected a panic for an out-of-range shard id")
		}
	}()
	resolver.GetResumeTimestamp(2, primitive.Timestamp{T: 1, I: 1}, TS_SOURCE_OPLOG)
}

// The simple resolver keeps its immediate, pass-through behaviour.
func TestTimestampResolverSimple_GetResumeTimestamp(t *testing.T) {
	r := TimestampResolverSimple{}
	ts := primitive.Timestamp{T: 9, I: 9}
	select {
	case got := <-r.GetResumeTimestamp(0, ts, TS_SOURCE_OPLOG):
		if !got.Equal(ts) {
			t.Fatalf("simple resolver must pass the candidate through, got %d.%d", got.T, got.I)
		}
	case <-time.After(time.Second):
		t.Fatal("simple resolver must return immediately")
	}
}
