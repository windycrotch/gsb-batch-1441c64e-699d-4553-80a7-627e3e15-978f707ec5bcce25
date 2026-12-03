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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"openseawave.com/rasbora/internal/config"
	"openseawave.com/rasbora/internal/data"
	"openseawave.com/rasbora/internal/logger"
)

// Create a new context based on the Background context
var ctx = context.Background()

// ErrQueueEmpty is returned by Dequeue when the waiting queue holds no item
// which can be claimed.
var ErrQueueEmpty = errors.New("there is no items in waiting queue")

// ErrClaimLost is returned when an item transition was attempted by a worker
// which does not own the current claim of the item anymore.
var ErrClaimLost = errors.New("queue item claim is no longer owned by this worker")

// ErrMissingQueueItem is returned when the item itself is gone from the queue.
var ErrMissingQueueItem = errors.New("queue item does not exist")

// ErrItemInTerminalState is returned by Enqueue when the item already reached a
// terminal (finished or failed) state and must not be processed again.
var ErrItemInTerminalState = errors.New("queue item already reached a terminal state")

// ErrItemInFlight is returned by Enqueue when the item is currently claimed by
// a worker, so enqueuing it again would create a second claimable copy.
var ErrItemInFlight = errors.New("queue item is currently claimed by a worker")

// DequeueOptions controls how Dequeue claims and recovers items.
type DequeueOptions struct {
	// WorkerID is the unique id of the component which dequeues the item.
	WorkerID string
	// WorkerType is the component type stored in the cluster heartbeat. It is
	// used to find out whether another owner of a claim is still alive.
	WorkerType string
	// RetryLimit is the number of failed attempts after which an abandoned item
	// is marked as failed instead of being put back into the waiting queue.
	RetryLimit int
}

// RecoveredItem describes an item which was found abandoned by a dead worker
// and, during recovery, reached its retry limit and was marked as failed.
// Having the payload lets the live worker report the terminal failure to the
// outside world (for example by sending a callback).
type RecoveredItem struct {
	Item         data.Queueable
	FailureCause string
}

// Claim values stored in the worker hash are encoded as
// "<worker_id>|<token>|<claimed_at_millis>|<priority>". The token makes every
// claim unique so a stale holder can never pass a claim check performed by the
// current holder.

// _claimQueueScript atomically pops the next claimable item from the waiting
// queue and marks it as working for the given worker. Items which are already
// claimed by somebody else or which reached a terminal state are skipped so a
// duplicate waiting entry can never be delivered twice.
var _claimQueueScript = redis.NewScript(`
local waiting = KEYS[1]
local status = KEYS[2]
local worker = KEYS[3]
local retry = KEYS[5]
local items = KEYS[6]
local workerId = ARGV[1]
local token = ARGV[2]
local now = ARGV[3]
local maxScan = tonumber(ARGV[4])

for i = 1, maxScan do
  local popped = redis.call('ZPOPMIN', waiting, 1)
  if (not popped) or (#popped == 0) then
    return false
  end

  local member = popped[1]
  local sep = string.find(member, ':', 1, true)
  if sep then
    local id = string.sub(member, sep + 1)
    local state = redis.call('HGET', status, id)
    local payload = redis.call('HGET', items, id)

    if payload and state and state ~= 'finished' and state ~= 'failed' then
      if state == 'working' then
        -- The item is already held by a worker; this waiting entry is a
        -- duplicate and is dropped instead of being claimed twice.
      else
        local claim = workerId .. '|' .. token .. '|' .. now .. '|' .. tostring(popped[2])
        redis.call('HSET', status, id, 'working')
        redis.call('HSET', worker, id, claim)
        redis.call('HSETNX', retry, id, '0')
        return {id, payload, claim}
      end
    end
  end
end

return false
`)

// _recoverAbandonedScript scans every claim registered in the worker hash and
// resolves the ones which cannot be owned any more:
//
//   - claims of the calling worker itself are always abandoned because the
//     caller is idle at Dequeue time (this is the restart / re-take case),
//   - claims of another worker are abandoned when the owner is not alive any
//     more according to the cluster heartbeat,
//   - leftover claims on terminal items are simply cleaned up.
//
// Abandoned items are put back into the waiting queue (retry is incremented
// exactly once) or marked as failed once the retry limit is reached. The
// function returns the payloads of items which were marked as failed so the
// caller can notify the business receiver.
var _recoverAbandonedScript = redis.NewScript(`
local worker = KEYS[1]
local status = KEYS[2]
local waiting = KEYS[3]
local processing = KEYS[4]
local retry = KEYS[5]
local items = KEYS[6]
local logs = KEYS[7]
local workerId = ARGV[1]
local now = tonumber(ARGV[2])
local retryLimit = tonumber(ARGV[3])
local heartbeatKey = ARGV[4]
local workerType = ARGV[5]
local heartbeatFreshMs = tonumber(ARGV[6])
local heartbeatGraceMs = tonumber(ARGV[7])
local heartbeatEnabled = ARGV[8] == '1'

local failedItems = {}
local entries = redis.call('HGETALL', worker)

for i = 1, #entries, 2 do
  local id = entries[i]
  local raw = entries[i + 1]
  local owner, token, claimedAt, score = string.match(raw, '^([^|]+)|([^|]+)|([^|]+)|([^|]+)$')

  if not owner then
    -- Legacy claim values are only the worker id.
    owner = raw
    claimedAt = '0'
    score = '0'
  end

  local state = redis.call('HGET', status, id) or ''
  local stale = false
  local reason = ''

  if state == 'finished' or state == 'failed' then
    -- Terminal items never need a claim any more, just clean it up.
    redis.call('HDEL', worker, id)
  elseif state ~= 'working' then
    -- The item is not in flight (for example a leftover claim on a waiting
    -- item); the claim is simply stale bookkeeping and is cleaned up without
    -- counting a retry.
    redis.call('HDEL', worker, id)
  elseif owner == workerId then
    stale = true
    reason = 'previous claim of this worker was never completed'
  elseif heartbeatEnabled then
    local alive = false
    local lastBeat = redis.call('ZSCORE', heartbeatKey, workerType .. ':' .. owner)
    if lastBeat then
      if (now - tonumber(lastBeat)) <= heartbeatFreshMs then
        alive = true
      end
    end

    local claimAge = now - tonumber(claimedAt)
    -- Requiring a grace period avoids racing with a worker which just started
    -- and has not sent its first heartbeat yet.
    if (not alive) and claimAge > heartbeatGraceMs then
      stale = true
      reason = 'owner is not alive anymore'
    end
  else
    -- Without heartbeat we cannot know whether the owner is alive, so only a
    -- sufficiently old claim is considered abandoned.
    local claimAge = now - tonumber(claimedAt)
    if claimAge > heartbeatGraceMs then
      stale = true
      reason = 'claim is older than the allowed grace period'
    end
  end

  if stale then
    do
      local count = redis.call('HINCRBY', retry, id, 1)

      if count >= retryLimit then
        local message = 'item was abandoned (' .. reason .. '); retry limit reached'
        redis.call('HSET', status, id, 'failed')
        redis.call('HSET', logs, id, message)
        redis.call('HDEL', worker, id)
        redis.call('DEL', processing .. ':' .. id)

        local payload = redis.call('HGET', items, id)
        if payload then
          table.insert(failedItems, payload)
        end
      else
        redis.call('HSET', status, id, 'waiting')
        redis.call('ZADD', waiting, tonumber(score) or 0, now .. ':' .. id)
        redis.call('HSET', logs, id, 'item was abandoned (' .. reason .. ') and returned to waiting queue')
        redis.call('HDEL', worker, id)
      end
    end
  end
end

return failedItems
`)

// _enqueueScript registers a new item in the waiting queue. It is idempotent:
// an item which is already waiting, working or terminal is never duplicated in
// the waiting queue, which guarantees that a repeated success callback can not
// be delivered again. The retry counter of a new item starts at zero.
var _enqueueScript = redis.NewScript(`
local waiting = KEYS[1]
local status = KEYS[2]
local worker = KEYS[3]
local retry = KEYS[5]
local items = KEYS[6]
local id = ARGV[1]
local payload = ARGV[2]
local priority = tonumber(ARGV[3])
local now = ARGV[4]

local state = redis.call('HGET', status, id)

if state == 'finished' or state == 'failed' then
  return -1
end

if state == 'waiting' then
  redis.call('HSET', items, id, payload)
  return 0
end

if state == 'working' then
  -- Somebody owns the item right now; do not create a second claimable entry.
  return -2
end

redis.call('ZADD', waiting, priority, now .. ':' .. id)
redis.call('HSET', status, id, 'waiting')
redis.call('HSET', items, id, payload)
redis.call('HSETNX', retry, id, '0')
redis.call('HDEL', worker, id)
return 1
`)

// _finishScript marks an item as finished. The transition is only applied by
// the worker which owns the current claim, unless the item carries no claim
// token at all.
var _finishScript = redis.NewScript(`
local status = KEYS[2]
local worker = KEYS[3]
local processing = KEYS[4]
local items = KEYS[6]
local id = ARGV[1]
local claim = ARGV[2]
local payload = ARGV[3]

local state = redis.call('HGET', status, id)
if not state then
  return -1
end

local expected = redis.call('HGET', worker, id)
if claim ~= '' and expected ~= claim then
  return -2
end

redis.call('HSET', status, id, 'finished')
redis.call('HSET', items, id, payload)
redis.call('HDEL', worker, id)
redis.call('DEL', processing .. ':' .. id)
return 1
`)

// _failScript marks an item as failed and keeps the last error. Claim checked
// the same way as _finishScript.
var _failScript = redis.NewScript(`
local status = KEYS[2]
local worker = KEYS[3]
local processing = KEYS[4]
local items = KEYS[6]
local logs = KEYS[7]
local id = ARGV[1]
local claim = ARGV[2]
local payload = ARGV[3]
local message = ARGV[4]

local state = redis.call('HGET', status, id)
if not state then
  return -1
end

local expected = redis.call('HGET', worker, id)
if claim ~= '' and expected ~= claim then
  return -2
end

redis.call('HSET', status, id, 'failed')
redis.call('HSET', items, id, payload)
if message ~= '' then
  redis.call('HSET', logs, id, message)
end
redis.call('HDEL', worker, id)
redis.call('DEL', processing .. ':' .. id)
return 1
`)

// _retryScript records one failed attempt. The retry counter is incremented
// exactly once inside the same atomic step which either puts the item back into
// the waiting queue or marks it as failed. Stale claims are rejected without
// touching the counter, so a worker which lost its claim can not double count.
var _retryScript = redis.NewScript(`
local waiting = KEYS[1]
local status = KEYS[2]
local worker = KEYS[3]
local processing = KEYS[4]
local retry = KEYS[5]
local items = KEYS[6]
local logs = KEYS[7]
local id = ARGV[1]
local claim = ARGV[2]
local payload = ARGV[3]
local priority = tonumber(ARGV[4])
local limit = tonumber(ARGV[5])
local message = ARGV[6]
local now = ARGV[7]

local state = redis.call('HGET', status, id)
if not state then
  return {-1, 0}
end

if state == 'finished' then
  return {0, 0}
end

if state == 'failed' then
  return {0, 0}
end

local expected = redis.call('HGET', worker, id)
if claim ~= '' and expected ~= claim then
  return {-2, 0}
end

local count = redis.call('HINCRBY', retry, id, 1)

if count >= limit then
  redis.call('HSET', status, id, 'failed')
  redis.call('HSET', items, id, payload)
  if message ~= '' then
    redis.call('HSET', logs, id, message)
  end
  redis.call('HDEL', worker, id)
  redis.call('DEL', processing .. ':' .. id)
  return {2, count}
end

redis.call('HSET', status, id, 'waiting')
redis.call('HSET', items, id, payload)
if message ~= '' then
  redis.call('HSET', logs, id, message)
end
redis.call('HDEL', worker, id)
redis.call('ZADD', waiting, priority, now .. ':' .. id)
return {1, count}
`)

// _releaseScript gives an item back to the waiting queue without counting a
// retry. It is used when a delivery was interrupted by shutdown: the item must
// neither be lost nor be charged for an attempt which did not really fail.
var _releaseScript = redis.NewScript(`
local waiting = KEYS[1]
local status = KEYS[2]
local worker = KEYS[3]
local items = KEYS[6]
local id = ARGV[1]
local claim = ARGV[2]
local payload = ARGV[3]
local priority = tonumber(ARGV[4])
local now = ARGV[5]

local state = redis.call('HGET', status, id)
if not state then
  return -1
end

if state == 'finished' or state == 'failed' then
  return 0
end

local expected = redis.call('HGET', worker, id)
if claim ~= '' and expected ~= claim then
  return -2
end

redis.call('HSET', status, id, 'waiting')
redis.call('HSET', items, id, payload)
redis.call('HDEL', worker, id)
redis.call('ZADD', waiting, priority, now .. ':' .. id)
return 1
`)

// RedisDatabaseManager holds an instance
type RedisDatabaseManager struct {
	Redis  *redis.Client
	Config *config.Config
	Logger *logger.Logger
}

// SendLogsToDatabase save rasbora logs at database.
func (rdm *RedisDatabaseManager) SendLogsToDatabase(log map[string]interface{}) error {
	res := rdm.Redis.XAdd(ctx, &redis.XAddArgs{
		Stream: rdm.Config.GetString("Database.Redis.Structure.Logger"),
		Values: log,
	})

	if res.Err() != nil {
		return res.Err()
	}

	return nil
}

// SendHeartbeat send heartbeat to update cluster status.
func (rdm *RedisDatabaseManager) SendHeartbeat(workerId, workerType string) error {
	clusterHeartbeatList := rdm.Config.GetString("Database.Redis.Structure.Cluster.Heartbeat")

	workerWithType := fmt.Sprintf("%s:%s", workerType, workerId)

	if zAddResult := rdm.Redis.ZAdd(
		ctx,
		clusterHeartbeatList,
		redis.Z{
			Score:  float64(time.Now().UnixMilli()),
			Member: workerWithType,
		},
	); zAddResult.Err() != nil {
		return zAddResult.Err()
	}

	return nil
}

// Enqueue add item to waiting queue. The operation is idempotent: the item is
// only inserted when it is not already known to the queue.
func (rdm *RedisDatabaseManager) Enqueue(queueName string, item data.Queueable) error {
	waiting, status, worker, _, retry, items, _ := rdm._queueStructures(queueName)

	payload, err := json.Marshal(item)
	if err != nil {
		return err
	}

	code, err := _enqueueScript.Run(
		ctx,
		rdm.Redis,
		[]string{waiting, status, worker, rdm._processingPrefix(queueName), retry, items, rdm._logsKey(queueName)},
		item.ID,
		string(payload),
		item.Priority,
		time.Now().UnixMilli(),
	).Int64()

	if err != nil {
		return err
	}

	if code == -1 {
		return ErrItemInTerminalState
	}

	if code == -2 {
		return ErrItemInFlight
	}

	return nil
}

// Dequeue fetch and claim an item from the waiting queue. Before claiming, every
// abandoned claim is resolved so the same item can never stay "working" forever
// and can never be owned by two workers at the same time.
func (rdm *RedisDatabaseManager) Dequeue(queueName string, opts DequeueOptions) (item data.Queueable, recovered []RecoveredItem, err error) {
	waiting, status, worker, processing, retry, items, logs := rdm._queueStructures(queueName)

	heartbeatKey := rdm.Config.GetString("Database.Redis.Structure.Cluster.Heartbeat")
	heartbeatEnabled := rdm.Config.GetBool("Heartbeat.Enabled")
	heartbeatInterval := rdm.Config.GetInt("Heartbeat.SendInterval")
	if heartbeatInterval <= 0 {
		heartbeatInterval = 60
	}
	heartbeatFreshMs := int64(3*heartbeatInterval) * 1000
	heartbeatGraceMs := int64(2*heartbeatInterval) * 1000

	heartbeatFlag := "0"
	if heartbeatEnabled {
		heartbeatFlag = "1"
	}

	recoveredRaw, recErr := _recoverAbandonedScript.Run(
		ctx,
		rdm.Redis,
		[]string{worker, status, waiting, processing, retry, items, logs},
		opts.WorkerID,
		time.Now().UnixMilli(),
		opts.RetryLimit,
		heartbeatKey,
		opts.WorkerType,
		heartbeatFreshMs,
		heartbeatGraceMs,
		heartbeatFlag,
	).Result()

	if recErr != nil {
		return item, nil, recErr
	}

	if recoveredRawSlice, ok := recoveredRaw.([]interface{}); ok {
		for _, raw := range recoveredRawSlice {
			rawAsString, isString := raw.(string)
			if !isString {
				continue
			}
			var recoveredItem data.Queueable
			if jsonErr := json.Unmarshal([]byte(rawAsString), &recoveredItem); jsonErr != nil {
				continue
			}
			recovered = append(recovered, RecoveredItem{
				Item:         recoveredItem,
				FailureCause: "item was abandoned by a worker and reached the retry limit",
			})
		}
	}

	claimedRaw, claimErr := _claimQueueScript.Run(
		ctx,
		rdm.Redis,
		[]string{waiting, status, worker, processing, retry, items, logs},
		opts.WorkerID,
		rdm._newClaimToken(),
		time.Now().UnixMilli(),
		1000,
	).Result()

	if claimErr != nil {
		if errors.Is(claimErr, redis.Nil) {
			return item, recovered, ErrQueueEmpty
		}
		return item, recovered, claimErr
	}

	claimedSlice, ok := claimedRaw.([]interface{})
	if !ok || len(claimedSlice) < 2 {
		return item, recovered, ErrQueueEmpty
	}

	itemID, idOk := claimedSlice[0].(string)
	if !idOk {
		return item, recovered, ErrQueueEmpty
	}

	// The Lua reply is a table, Lua 1-based indices map to 0-based here; the
	// claim was returned as the third element.
	claim := ""
	if len(claimedSlice) > 2 {
		claim = _stringValue(claimedSlice[2])
	}

	if jsonParserError := json.Unmarshal([]byte(_stringValue(claimedSlice[1])), &item); jsonParserError != nil {
		return item, recovered, jsonParserError
	}

	item.ID = itemID
	item.Claim = claim

	return item, recovered, nil
}

// Failed change item status to failed and keep the last error.
func (rdm *RedisDatabaseManager) Failed(queueName string, item data.Queueable, err error) error {
	_, status, worker, processing, _, items, logs := rdm._queueStructures(queueName)

	payload, marshalErr := json.Marshal(item)
	if marshalErr != nil {
		return marshalErr
	}

	message := ""
	if err != nil {
		message = err.Error()
	}

	code, scriptErr := _failScript.Run(
		ctx,
		rdm.Redis,
		[]string{rdm._waitingKey(queueName), status, worker, processing, rdm._retryKey(queueName), items, logs},
		item.ID,
		item.Claim,
		string(payload),
		message,
	).Int64()

	if scriptErr != nil {
		return scriptErr
	}

	if code == -2 {
		return ErrClaimLost
	}

	if code == -1 {
		return ErrMissingQueueItem
	}

	return nil
}

// Finished change item status to finished. A finished item can never be claimed
// and delivered again because Dequeue skips terminal items.
func (rdm *RedisDatabaseManager) Finished(queueName string, item data.Queueable) error {
	_, status, worker, processing, _, items, _ := rdm._queueStructures(queueName)

	payload, marshalErr := json.Marshal(item)
	if marshalErr != nil {
		return marshalErr
	}

	code, scriptErr := _finishScript.Run(
		ctx,
		rdm.Redis,
		[]string{rdm._waitingKey(queueName), status, worker, processing, rdm._retryKey(queueName), items, rdm._logsKey(queueName)},
		item.ID,
		item.Claim,
		string(payload),
	).Int64()

	if scriptErr != nil {
		return scriptErr
	}

	if code == -2 {
		return ErrClaimLost
	}

	if code == -1 {
		return ErrMissingQueueItem
	}

	return nil
}

// Retry records one failed attempt for the item. The retry counter is increased
// exactly once. When the configured limit is reached the item is marked as
// failed and the last error is kept, otherwise it goes back to the waiting
// queue.
func (rdm *RedisDatabaseManager) Retry(queueName string, item data.Queueable, limit int, cause error) (failed bool, retryCount int, err error) {
	waiting, status, worker, processing, retry, items, logs := rdm._queueStructures(queueName)

	payload, marshalErr := json.Marshal(item)
	if marshalErr != nil {
		return false, 0, marshalErr
	}

	message := ""
	if cause != nil {
		message = cause.Error()
	}

	raw, scriptErr := _retryScript.Run(
		ctx,
		rdm.Redis,
		[]string{waiting, status, worker, processing, retry, items, logs},
		item.ID,
		item.Claim,
		string(payload),
		item.Priority,
		limit,
		message,
		time.Now().UnixMilli(),
	).Result()

	if scriptErr != nil {
		return false, 0, scriptErr
	}

	values, ok := raw.([]interface{})
	if !ok || len(values) < 2 {
		return false, 0, fmt.Errorf("unexpected retry script response")
	}

	code, _ := values[0].(int64)
	countRaw, _ := values[1].(int64)
	retryCount = int(countRaw)

	switch code {
	case 1:
		return false, retryCount, nil
	case 2:
		// This attempt exhausted the limit, the item transitioned to failed.
		return true, retryCount, nil
	case 0:
		// The item already reached a terminal state; nothing was counted and
		// the caller must not produce a duplicate terminal callback.
		return true, retryCount, ErrItemInTerminalState
	case -2:
		return false, retryCount, ErrClaimLost
	case -1:
		return false, retryCount, ErrMissingQueueItem
	}

	return false, retryCount, fmt.Errorf("unexpected retry script response code: %d", code)
}

// Release returns an in-flight item to the waiting queue without counting a
// retry. It is meant for interrupted work (for example a callback delivery
// aborted by a shutdown signal), so the item is neither lost nor charged.
func (rdm *RedisDatabaseManager) Release(queueName string, item data.Queueable, cause error) error {
	waiting, status, worker, _, _, items, _ := rdm._queueStructures(queueName)

	payload, marshalErr := json.Marshal(item)
	if marshalErr != nil {
		return marshalErr
	}

	code, scriptErr := _releaseScript.Run(
		ctx,
		rdm.Redis,
		[]string{waiting, status, worker, rdm._processingPrefix(queueName), rdm._retryKey(queueName), items, rdm._logsKey(queueName)},
		item.ID,
		item.Claim,
		string(payload),
		item.Priority,
		time.Now().UnixMilli(),
	).Int64()

	if scriptErr != nil {
		return scriptErr
	}

	switch code {
	case 0:
		// Already terminal, nothing to release.
		return nil
	case -1:
		return ErrMissingQueueItem
	case -2:
		return ErrClaimLost
	}

	return nil
}

// Processing send single content a processing status.
func (rdm *RedisDatabaseManager) Processing(queueName string, data map[string]interface{}) error {
	_, _, _, processing, _, _, _ := rdm._queueStructures(queueName)

	res := rdm.Redis.XAdd(ctx, &redis.XAddArgs{
		Stream: fmt.Sprintf("%v:%v", processing, data["task_id"]),
		Values: data,
	})

	if res.Err() != nil {
		return res.Err()
	}

	return nil
}

// TotalRetry get total failed retry.
func (rdm *RedisDatabaseManager) TotalRetry(queueName string, item data.Queueable) int {
	_, _, _, _, retry, _, _ := rdm._queueStructures(queueName)

	resH, hGetError := rdm.Redis.HGet(ctx, retry, item.ID).Result()
	if hGetError != nil {
		return 0
	}

	resP, err := strconv.ParseInt(resH, 10, 64)
	if err != nil {
		return 0
	}

	return int(resP)
}

// QueueStatus returns the current lifecycle status of an item.
func (rdm *RedisDatabaseManager) QueueStatus(queueName string, itemID string) string {
	_, status, _, _, _, _, _ := rdm._queueStructures(queueName)

	res, err := rdm.Redis.HGet(ctx, status, itemID).Result()
	if err != nil {
		return ""
	}

	return res
}

// LastError returns the last error recorded for an item.
func (rdm *RedisDatabaseManager) LastError(queueName string, itemID string) string {
	_, _, _, _, _, _, logs := rdm._queueStructures(queueName)

	res, err := rdm.Redis.HGet(ctx, logs, itemID).Result()
	if err != nil {
		return ""
	}

	return res
}

// SendSystemRadarScannerData send system radar scanning data content full information about running node.
func (rdm *RedisDatabaseManager) SendSystemRadarScannerData(scanner map[string]interface{}) error {
	res := rdm.Redis.XAdd(ctx, &redis.XAddArgs{
		Stream: rdm.Config.GetString("Database.Redis.Structure.Cluster.Radar"),
		Values: scanner,
	})

	if res.Err() != nil {
		return res.Err()
	}

	return nil
}

// _claimValue converts a Lua script reply value to a string.
func _stringValue(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// _newClaimToken returns a random token which makes every claim unique even
// when the same worker dequeues the same item again.
func (rdm *RedisDatabaseManager) _newClaimToken() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return hex.EncodeToString(buf)
}

// _waitingKey returns the waiting queue key name.
func (rdm *RedisDatabaseManager) _waitingKey(queueName string) string {
	return strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Waiting"), "{{name}}", queueName, 1)
}

// _retryKey returns the retry hash key name.
func (rdm *RedisDatabaseManager) _retryKey(queueName string) string {
	return strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Retry"), "{{name}}", queueName, 1)
}

// _logsKey returns the logs hash key name.
func (rdm *RedisDatabaseManager) _logsKey(queueName string) string {
	return strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Logs"), "{{name}}", queueName, 1)
}

// _processingPrefix returns the processing stream key prefix.
func (rdm *RedisDatabaseManager) _processingPrefix(queueName string) string {
	return strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Processing"), "{{name}}", queueName, 1)
}

// _queueStructures shortcut to fetch all key names
func (rdm *RedisDatabaseManager) _queueStructures(queueName string) (waiting, status, worker, processing, retry, items, logs string) {
	waiting = strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Waiting"), "{{name}}", queueName, 1)
	status = strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Status"), "{{name}}", queueName, 1)
	worker = strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Worker"), "{{name}}", queueName, 1)
	processing = strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Processing"), "{{name}}", queueName, 1)
	retry = strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Retry"), "{{name}}", queueName, 1)
	items = strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Items"), "{{name}}", queueName, 1)
	logs = strings.Replace(rdm.Config.GetString("Database.Redis.Structure.Queue.Logs"), "{{name}}", queueName, 1)
	return
}
