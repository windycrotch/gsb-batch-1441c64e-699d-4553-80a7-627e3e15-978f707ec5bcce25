package oplog

import (
	"fmt"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"log"
	"sync"
	"time"
)

// A TimestampResolver decides on a timestamp from which to start reading an oplog from.
// A result may not be immediately available (see TimestampResolverEarliest), so it is returned in a channel.
//
// shardID identifies the mongodb shard the candidate timestamp is reported by. A shard may
// report more than once (duplicate reports are ignored) and reports may arrive in any order,
// concurrently. Only the first report of each distinct shard participates in the calculation.
type TimestampResolver interface {
	GetResumeTimestamp(shardID int, candidateTs primitive.Timestamp, source string) chan primitive.Timestamp
}

// An oplog resume timestamp saved by a monstache instance
const TS_SOURCE_MONSTACHE = "monstache"

// An oplog resume timestamp taken from the last mongodb operation
const TS_SOURCE_OPLOG = "oplog"

// A simple resolver immediately returns a timestamp it's been given.
type TimestampResolverSimple struct{}

func (r TimestampResolverSimple) GetResumeTimestamp(shardID int, candidateTs primitive.Timestamp, source string) chan primitive.Timestamp {
	tmpResultChan := make(chan primitive.Timestamp, 1)
	tmpResultChan <- candidateTs

	return tmpResultChan
}

// TimestampResolverEarliest waits until oplog resume timestamps have been reported by every
// distinct mongodb shard, and then settles on a single earliest timestamp which every caller,
// present and future, receives.
//
// The resolver is safe for concurrent use. Reports from the same shard are deduplicated:
// only the first report of a shard is taken into account, so duplicate reports neither change
// the settled result nor make the collection finish early. Once all shards have reported, the
// result is finalized once and never changes; further calls return it immediately without waiting.
type TimestampResolverEarliest struct {
	connectionsTotal int

	mu sync.Mutex
	// reported tracks whether a shard has already contributed its first report.
	reported map[int]bool
	// earliestTs and earliestTsSource are only derived from the first report of each shard.
	earliestTs       primitive.Timestamp
	earliestTsSource string
	// settled is set once, after every distinct shard has reported.
	settled bool
	// result is the single settled timestamp, valid once settled is true.
	result primitive.Timestamp
	// waiters holds one buffered channel per caller that arrived before settlement.
	// Every waiter is delivered the exact same result when the resolver settles.
	waiters []chan primitive.Timestamp

	logger *log.Logger
}

func NewTimestampResolverEarliest(connectionsTotal int, logger *log.Logger) *TimestampResolverEarliest {
	return &TimestampResolverEarliest{
		connectionsTotal: connectionsTotal,
		reported:         make(map[int]bool, connectionsTotal),
		logger:           logger,
	}
}

// GetResumeTimestamp reports a candidate resume timestamp for the given shard and returns a
// channel from which the settled earliest resume timestamp can be received.
//
// The returned channel blocks until all distinct shards have made their first report. Once the
// result has settled, every caller - including callers whose report arrives afterwards -
// receives the exact same timestamp, and calls after settlement return immediately.
func (resolver *TimestampResolverEarliest) GetResumeTimestamp(shardID int, candidateTs primitive.Timestamp, source string) chan primitive.Timestamp {
	if shardID < 0 || shardID >= resolver.connectionsTotal {
		panic(fmt.Sprintf(
			"oplog: shard id %d is out of range for %d configured shards",
			shardID,
			resolver.connectionsTotal,
		))
	}

	resolver.mu.Lock()
	defer resolver.mu.Unlock()

	// Already settled: duplicate/late reports must not change the result and must not wait.
	if resolver.settled {
		resolver.logger.Printf(
			"Earliest oplog resume timestamp is already calculated: %s",
			tsToString(resolver.result),
		)
		resolver.logger.Printf(
			"Ignoring duplicate report from shard %d: %s, source: %s",
			shardID,
			tsToString(candidateTs),
			source,
		)
		return resolver.newResultChan(resolver.result)
	}

	// A shard may report more than once; only its first report counts.
	if resolver.reported[shardID] {
		resolver.logger.Printf(
			"Ignoring duplicate report from shard %d: %s, source: %s",
			shardID,
			tsToString(candidateTs),
			source,
		)
	} else {
		resolver.reported[shardID] = true
		resolver.updateEarliestTs(source, candidateTs)

		// The result is only finalized once every distinct shard has reported.
		if len(resolver.reported) == resolver.connectionsTotal {
			resolver.settle()
			return resolver.newResultChan(resolver.result)
		}
	}

	// Not all shards have reported yet: register a waiter that is unblocked at settlement.
	resultChan := make(chan primitive.Timestamp, 1)
	resolver.waiters = append(resolver.waiters, resultChan)
	return resultChan
}

// settle publishes the single finalized timestamp to every caller that is waiting.
// The caller must hold resolver.mu.
func (resolver *TimestampResolverEarliest) settle() {
	resolver.result = resolver.earliestTs
	resolver.settled = true
	resolver.logger.Printf(
		"Earliest oplog resume timestamp calculated: %s, source: %s",
		tsToString(resolver.result),
		resolver.earliestTsSource,
	)
	// Each waiter channel is buffered, so delivery never blocks and every waiter,
	// however many times it eventually reads, observes the same settled timestamp.
	for _, waiter := range resolver.waiters {
		waiter <- resolver.result
	}
	resolver.waiters = nil
}

// newResultChan returns a one-shot buffered channel already carrying the settled result.
// The caller must hold resolver.mu.
func (resolver *TimestampResolverEarliest) newResultChan(result primitive.Timestamp) chan primitive.Timestamp {
	resultChan := make(chan primitive.Timestamp, 1)
	resultChan <- result
	return resultChan
}

// Updates a timestamp to resume syncing from
func (resolver *TimestampResolverEarliest) updateEarliestTs(source string, candidateTs primitive.Timestamp) {
	// a timestamp from oplog has a lower priority
	if resolver.earliestTsSource == TS_SOURCE_MONSTACHE && source == TS_SOURCE_OPLOG {
		return
	}

	// a timestamp from monstache has a higher priority,
	// and among timestamps from the same source, the earlier is preferred
	if resolver.earliestTs.T == 0 ||
		(resolver.earliestTsSource == TS_SOURCE_OPLOG && source == TS_SOURCE_MONSTACHE) ||
		(primitive.CompareTimestamp(candidateTs, resolver.earliestTs) < 0) {
		resolver.logger.Printf(
			"Candidate resume timestamp: %s, source: %s",
			tsToString(candidateTs),
			source,
		)
		resolver.earliestTs = candidateTs
		resolver.earliestTsSource = source
	}
}

// Converts a bson timestamp to string
func tsToString(ts primitive.Timestamp) string {
	return fmt.Sprintf(
		"%s, I=%d",
		time.Unix(int64(ts.T), 0).Format(time.RFC3339),
		ts.I,
	)
}
