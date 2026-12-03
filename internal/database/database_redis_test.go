// Copyright (c) 2022-2023 https://rasbora.openseawave.com
//
// This file is part of Rasbora Distributed Video Transcoding
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package database

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"openseawave.com/rasbora/internal/config"
	"openseawave.com/rasbora/internal/data"
)

// defaultTestRedisAddress is the local Redis instance used by the acceptance
// tests. It can be overridden with RASBORA_TEST_REDIS_ADDR.
const defaultTestRedisAddress = "127.0.0.1:6390"

func testRedisAddress() string {
	if addr := os.Getenv("RASBORA_TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return defaultTestRedisAddress
}

func newTestRedisManager(t *testing.T, heartbeatEnabled bool, heartbeatInterval int) *RedisDatabaseManager {
	t.Helper()

	v := viper.New()
	v.Set("Heartbeat.Enabled", heartbeatEnabled)
	v.Set("Heartbeat.SendInterval", heartbeatInterval)

	return newRedisManager(t, v)
}

func newRedisManager(t *testing.T, v *viper.Viper) *RedisDatabaseManager {
	t.Helper()

	// Mirror the relevant part of config.yaml so real key names are used.
	v.Set("Database.Redis.Structure.Cluster.Heartbeat", "rasbora:cluster:heartbeat")
	v.Set("Database.Redis.Structure.Queue.Waiting", "rasbora:queue:{{name}}:waiting")
	v.Set("Database.Redis.Structure.Queue.Status", "rasbora:queue:{{name}}:status")
	v.Set("Database.Redis.Structure.Queue.Worker", "rasbora:queue:{{name}}:worker")
	v.Set("Database.Redis.Structure.Queue.Retry", "rasbora:queue:{{name}}:retry")
	v.Set("Database.Redis.Structure.Queue.Processing", "rasbora:queue:{{name}}:processing")
	v.Set("Database.Redis.Structure.Queue.Items", "rasbora:queue:{{name}}:items")
	v.Set("Database.Redis.Structure.Queue.Logs", "rasbora:queue:{{name}}:logs")

	client := redis.NewClient(&redis.Options{Addr: testRedisAddress()})
	require.NoError(t, client.Ping(context.Background()).Err(), "local redis is required for acceptation tests")

	t.Cleanup(func() { _ = client.Close() })

	return &RedisDatabaseManager{
		Redis:  client,
		Config: config.New(&config.ViperConfigManager{Viper: v}),
	}
}

func testQueueName(t *testing.T) string {
	t.Helper()
	return "test-" + strings.ReplaceAll(t.Name(), "/", "-")
}

func testQueueKeys(queueName string) []string {
	return []string{
		"rasbora:queue:" + queueName + ":waiting",
		"rasbora:queue:" + queueName + ":status",
		"rasbora:queue:" + queueName + ":worker",
		"rasbora:queue:" + queueName + ":retry",
		"rasbora:queue:" + queueName + ":processing",
		"rasbora:queue:" + queueName + ":items",
		"rasbora:queue:" + queueName + ":logs",
	}
}

func splitClaim(raw string) []string {
	return strings.Split(raw, "|")
}

func joinClaim(parts []string) string {
	return strings.Join(parts, "|")
}

// ageClaim rewrites the claim timestamp of an item so it looks older than the
// configured heartbeat grace period.
func ageClaim(t *testing.T, rdm *RedisDatabaseManager, queueName, itemID string, claimedAt int64) {
	t.Helper()

	_, _, workerKey, _, _, _, _ := rdm._queueStructures(queueName)

	claimRaw, err := rdm.Redis.HGet(context.Background(), workerKey, itemID).Result()
	require.NoError(t, err)

	parts := splitClaim(claimRaw)
	require.Len(t, parts, 4)
	parts[2] = fmt.Sprintf("%d", claimedAt)

	require.NoError(t, rdm.Redis.HSet(context.Background(), workerKey, itemID, joinClaim(parts)).Err())
}

func queueItem(t *testing.T, id string, priority float64) data.Queueable {
	t.Helper()
	return data.Queueable{
		ID:       id,
		Priority: priority,
		Payload: map[string]interface{}{
			"task_id": id,
		},
	}
}

func TestRedisEnqueueDequeueLifecycle(t *testing.T) {
	t.Parallel()

	rdm := newTestRedisManager(t, true, 1)
	queue := testQueueName(t)
	t.Cleanup(func() { _ = rdm.Redis.Del(context.Background(), testQueueKeys(queue)...) })

	item := queueItem(t, "item-1", 1)

	require.NoError(t, rdm.Enqueue(queue, item))
	assert.Equal(t, data.QueueStatusWaiting, rdm.QueueStatus(queue, item.ID))
	assert.Equal(t, 0, rdm.TotalRetry(queue, item))

	claimed, recovered, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-1",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.NoError(t, err)
	assert.Empty(t, recovered)
	assert.Equal(t, item.ID, claimed.ID)
	assert.Equal(t, data.QueueStatusWorking, rdm.QueueStatus(queue, item.ID))
	assert.NotEmpty(t, claimed.Claim)

	require.NoError(t, rdm.Finished(queue, claimed))
	assert.Equal(t, data.QueueStatusFinished, rdm.QueueStatus(queue, item.ID))

	// A finished item is never claimable again and re-enqueue does nothing.
	_, _, err = rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-2",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.ErrorIs(t, err, ErrQueueEmpty)

	require.ErrorIs(t, rdm.Enqueue(queue, item), ErrItemInTerminalState)
	assert.Equal(t, data.QueueStatusFinished, rdm.QueueStatus(queue, item.ID))
}

func TestRedisConcurrentDequeueClaimsOnlyOnce(t *testing.T) {
	t.Parallel()

	rdm := newTestRedisManager(t, true, 1)
	queue := testQueueName(t)
	t.Cleanup(func() { _ = rdm.Redis.Del(context.Background(), testQueueKeys(queue)...) })

	item := queueItem(t, "item-1", 1)
	require.NoError(t, rdm.Enqueue(queue, item))

	const workers = 8
	results := make(chan data.Queueable, workers)
	errs := make(chan error, workers)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			claimed, _, err := rdm.Dequeue(queue, DequeueOptions{
				WorkerID:   fmt.Sprintf("worker-%d", n),
				WorkerType: "VideoTranscoding",
				RetryLimit: 3,
			})
			if err != nil {
				errs <- err
				return
			}
			results <- claimed
		}(i)
	}
	wg.Wait()
	close(results)
	close(errs)

	claimed := make([]data.Queueable, 0, workers)
	for result := range results {
		claimed = append(claimed, result)
	}

	require.Len(t, claimed, 1, "exactly one worker may hold the task")
	for err := range errs {
		require.ErrorIs(t, err, ErrQueueEmpty)
	}

	assert.Equal(t, data.QueueStatusWorking, rdm.QueueStatus(queue, item.ID))
	assert.Equal(t, 0, rdm.TotalRetry(queue, item))
	require.NoError(t, rdm.Finished(queue, claimed[0]))
}

func TestRedisDuplicateDequeueIsImpossible(t *testing.T) {
	t.Parallel()

	rdm := newTestRedisManager(t, true, 1)
	queue := testQueueName(t)
	t.Cleanup(func() { _ = rdm.Redis.Del(context.Background(), testQueueKeys(queue)...) })

	item := queueItem(t, "item-1", 1)
	require.NoError(t, rdm.Enqueue(queue, item))

	// Simulate a duplicate waiting entry left over from a previous bug.
	waiting, _, _, _, _, _, _ := rdm._queueStructures(queue)
	require.NoError(t, rdm.Redis.ZAdd(context.Background(), waiting, redis.Z{
		Score:  7,
		Member: "123456:item-1",
	}).Err())

	first, _, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-1",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, "item-1", first.ID)

	// The duplicate entry must be dropped instead of being handed out again.
	_, _, err = rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-2",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.ErrorIs(t, err, ErrQueueEmpty)
	assert.Equal(t, data.QueueStatusWorking, rdm.QueueStatus(queue, "item-1"))
}

func TestRedisRetryCountingAndFailure(t *testing.T) {
	t.Parallel()

	rdm := newTestRedisManager(t, true, 1)
	queue := testQueueName(t)
	t.Cleanup(func() { _ = rdm.Redis.Del(context.Background(), testQueueKeys(queue)...) })

	item := queueItem(t, "item-1", 1)
	require.NoError(t, rdm.Enqueue(queue, item))

	limit := 2
	for attempt := 1; attempt <= limit; attempt++ {
		claimed, _, err := rdm.Dequeue(queue, DequeueOptions{
			WorkerID:   "worker-1",
			WorkerType: "VideoTranscoding",
			RetryLimit: limit,
		})
		require.NoError(t, err)

		failed, count, retryErr := rdm.Retry(queue, claimed, limit, fmt.Errorf("attempt %d failed", attempt))
		require.NoError(t, retryErr)
		assert.Equal(t, attempt, count, "retry counter must increase exactly once per attempt")
		assert.Equal(t, attempt == limit, failed)

		if attempt < limit {
			// The item goes back to the waiting queue when the limit is not
			// reached yet.
			assert.Equal(t, data.QueueStatusWaiting, rdm.QueueStatus(queue, item.ID))
		}
	}

	assert.Equal(t, data.QueueStatusFailed, rdm.QueueStatus(queue, item.ID))
	assert.Equal(t, fmt.Sprintf("attempt %d failed", limit), rdm.LastError(queue, item.ID))

	// A failed item is no longer claimable.
	_, _, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-1",
		WorkerType: "VideoTranscoding",
		RetryLimit: limit,
	})
	require.ErrorIs(t, err, ErrQueueEmpty)
}

func TestRedisStaleClaimCannotDoubleCount(t *testing.T) {
	t.Parallel()

	rdm := newTestRedisManager(t, true, 1)
	queue := testQueueName(t)
	t.Cleanup(func() { _ = rdm.Redis.Del(context.Background(), testQueueKeys(queue)...) })

	item := queueItem(t, "item-1", 1)
	require.NoError(t, rdm.Enqueue(queue, item))

	first, _, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-1",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.NoError(t, err)

	// The first worker is considered dead (no heartbeat, old claim) and another
	// worker takes the item over.
	ageClaim(t, rdm, queue, item.ID, 1)
	second, _, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-2",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID)
	assert.NotEqual(t, first.Claim, second.Claim)

	// The stale worker must not be able to count a retry or change status.
	before := rdm.TotalRetry(queue, second)
	_, _, retryErr := rdm.Retry(queue, first, 3, fmt.Errorf("stale failure"))
	require.ErrorIs(t, retryErr, ErrClaimLost)
	assert.Equal(t, before, rdm.TotalRetry(queue, second))
	assert.Equal(t, data.QueueStatusWorking, rdm.QueueStatus(queue, second.ID))

	// And it must not be able to finish either.
	require.ErrorIs(t, rdm.Finished(queue, first), ErrClaimLost)

	// The current owner still can.
	require.NoError(t, rdm.Finished(queue, second))
	assert.Equal(t, data.QueueStatusFinished, rdm.QueueStatus(queue, second.ID))
}

func TestRedisWorkerRestartRecoversAbandonedTask(t *testing.T) {
	t.Parallel()

	rdm := newTestRedisManager(t, true, 1)
	queue := testQueueName(t)
	t.Cleanup(func() { _ = rdm.Redis.Del(context.Background(), testQueueKeys(queue)...) })

	item := queueItem(t, "item-1", 1)
	require.NoError(t, rdm.Enqueue(queue, item))

	// Worker crashes after claiming the task: it never completes it and its
	// claim stays in the worker hash.
	_, _, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-1",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, data.QueueStatusWorking, rdm.QueueStatus(queue, item.ID))

	// The same worker restarts and polls again. The previous claim is detected
	// and the item is requeued, not stuck in "working".
	claimed, _, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-1",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, item.ID, claimed.ID)
	assert.Equal(t, 1, rdm.TotalRetry(queue, claimed))
	assert.Equal(t, data.QueueStatusWorking, rdm.QueueStatus(queue, item.ID))
}

func TestRedisFailedKeepsLastError(t *testing.T) {
	t.Parallel()

	rdm := newTestRedisManager(t, true, 1)
	queue := testQueueName(t)
	t.Cleanup(func() { _ = rdm.Redis.Del(context.Background(), testQueueKeys(queue)...) })

	item := queueItem(t, "item-1", 1)
	require.NoError(t, rdm.Enqueue(queue, item))

	claimed, _, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-1",
		WorkerType: "VideoTranscoding",
		RetryLimit: 3,
	})
	require.NoError(t, err)

	require.NoError(t, rdm.Failed(queue, claimed, fmt.Errorf("fatal processing error")))
	assert.Equal(t, data.QueueStatusFailed, rdm.QueueStatus(queue, item.ID))
	assert.Equal(t, "fatal processing error", rdm.LastError(queue, item.ID))

	// A stale holder can not fail somebody else's claim.
	other := claimed
	other.Claim = claimed.Claim + "-stale"
	require.ErrorIs(t, rdm.Failed(queue, other, fmt.Errorf("late failure")), ErrClaimLost)
	assert.Equal(t, "fatal processing error", rdm.LastError(queue, item.ID))
}

func TestRedisDeadWorkerRecoveryMarksFailedAfterLimit(t *testing.T) {
	t.Parallel()

	rdm := newTestRedisManager(t, true, 1)
	queue := testQueueName(t)
	t.Cleanup(func() { _ = rdm.Redis.Del(context.Background(), testQueueKeys(queue)...) })

	item := queueItem(t, "item-1", 1)
	require.NoError(t, rdm.Enqueue(queue, item))

	// Another worker claims the item and then dies without any heartbeat.
	_, _, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-dead",
		WorkerType: "VideoTranscoding",
		RetryLimit: 1,
	})
	require.NoError(t, err)

	// Break the claim age so it is older than the grace period.
	ageClaim(t, rdm, queue, item.ID, 1)

	_, recovered, err := rdm.Dequeue(queue, DequeueOptions{
		WorkerID:   "worker-alive",
		WorkerType: "VideoTranscoding",
		RetryLimit: 1,
	})
	require.ErrorIs(t, err, ErrQueueEmpty)
	require.Len(t, recovered, 1)
	assert.Equal(t, item.ID, recovered[0].Item.ID)
	assert.Equal(t, data.QueueStatusFailed, rdm.QueueStatus(queue, item.ID))
	assert.Equal(t, 1, rdm.TotalRetry(queue, item))
}
