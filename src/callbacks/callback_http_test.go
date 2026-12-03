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

package callbacks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"strings"

	"openseawave.com/rasbora/internal/config"
	"openseawave.com/rasbora/internal/data"
	"openseawave.com/rasbora/internal/database"
	"openseawave.com/rasbora/internal/logger"
)

const defaultTestRedisAddress = "127.0.0.1:6390"

// queueSequence makes every test construction use its own queue name, so
// repeated runs (-count=N) and parallel runs never share Redis state.
var queueSequence int64

func testRedisAddress() string {
	if addr := os.Getenv("RASBORA_TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return defaultTestRedisAddress
}

func newCallbackTestManager(t *testing.T, checkInterval int, retryLimit int, sendingTimeout int) *HttpCallbackManager {
	t.Helper()

	v := viper.New()
	queueName := fmt.Sprintf("callback_manager_test_%s-%d", strings.ReplaceAll(t.Name(), "/", "-"), atomic.AddInt64(&queueSequence, 1))
	v.Set("Components.CallbackManager.Queue", queueName)
	v.Set("Components.CallbackManager.UniqueID", "callback-manager-test")
	v.Set("Components.CallbackManager.CheckNewCallbackInterval", checkInterval)
	v.Set("Components.CallbackManager.MakeAsFailedAfterRetry", retryLimit)
	v.Set("Components.CallbackManager.Http.SendingTimeout", sendingTimeout)
	v.Set("Heartbeat.Enabled", false)
	v.Set("Heartbeat.SendInterval", 1)
	v.Set("Database.Redis.Structure.Cluster.Heartbeat", "rasbora:cluster:heartbeat")
	v.Set("Database.Redis.Structure.Queue.Waiting", "rasbora:queue:{{name}}:waiting")
	v.Set("Database.Redis.Structure.Queue.Status", "rasbora:queue:{{name}}:status")
	v.Set("Database.Redis.Structure.Queue.Worker", "rasbora:queue:{{name}}:worker")
	v.Set("Database.Redis.Structure.Queue.Retry", "rasbora:queue:{{name}}:retry")
	v.Set("Database.Redis.Structure.Queue.Processing", "rasbora:queue:{{name}}:processing")
	v.Set("Database.Redis.Structure.Queue.Items", "rasbora:queue:{{name}}:items")
	v.Set("Database.Redis.Structure.Queue.Logs", "rasbora:queue:{{name}}:logs")

	return newCallbackTestManagerFromViper(t, v, queueName)
}

func newCallbackTestManagerFromViper(t *testing.T, v *viper.Viper, queueName string) *HttpCallbackManager {
	t.Helper()

	client := redis.NewClient(&redis.Options{Addr: testRedisAddress()})
	require.NoError(t, client.Ping(context.Background()).Err(), "local redis is required for acceptation tests")

	t.Cleanup(func() { _ = client.Close() })

	rdm := &database.RedisDatabaseManager{
		Redis:  client,
		Config: config.New(&config.ViperConfigManager{Viper: v}),
	}

	hcm := &HttpCallbackManager{
		Config:     config.New(&config.ViperConfigManager{Viper: v}),
		Database:   database.New(rdm),
		workerId:   "callback-manager-test",
		_queueName: queueName,
	}

	t.Cleanup(func() {
		_ = client.Del(context.Background(), callbackQueueKeys(queueName)...)
	})

	return hcm
}

// receiver is a controllable HTTP endpoint which records every request and can
// be told to answer with a configurable sequence of status codes.
type receiver struct {
	server   *httptest.Server
	mu       sync.Mutex
	codes    []int
	requests int32
	bodies   []string
}

func newReceiver(t *testing.T, codes ...int) *receiver {
	t.Helper()

	r := &receiver{codes: codes}

	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		atomic.AddInt32(&r.requests, 1)

		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, string(body))
		code := http.StatusOK
		if len(r.codes) > 0 {
			code = r.codes[0]
			r.codes = r.codes[1:]
		}
		r.mu.Unlock()

		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, "receiver answered with %d", code)
	}))

	t.Cleanup(r.server.Close)

	return r
}

func (r *receiver) URL() string { return r.server.URL }

func (r *receiver) Requests() int { return int(atomic.LoadInt32(&r.requests)) }

func (r *receiver) ReceivedBodies() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies...)
}

func callbackQueueKeys(queueName string) []string {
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

func makeCallbackQueueable(t *testing.T, id, url string) data.Queueable {
	t.Helper()

	priority := float64(1)
	callback := data.Callback{
		TaskId:   id,
		Priority: &priority,
		URL:      url,
		Data:     map[string]interface{}{"task_id": id},
		Error:    false,
		Message:  "video transcoded",
	}

	return data.Queueable{ID: id, Priority: priority, Payload: callback}
}

func enqueueCallback(t *testing.T, hcm *HttpCallbackManager, item data.Queueable) {
	t.Helper()
	require.NoError(t, hcm.Database.Enqueue(hcm._queueName, item))
}

func callbackStatus(t *testing.T, hcm *HttpCallbackManager, id string) string {
	t.Helper()
	return hcm.Database.QueueStatus(queueNameOf(hcm), id)
}

func callbackRetry(t *testing.T, hcm *HttpCallbackManager, id string) int {
	t.Helper()
	return hcm.Database.TotalRetry(queueNameOf(hcm), data.Queueable{ID: id})
}

// queueNameOf returns the configured queue name without reading the mutable
// manager field, which is assigned when the polling loop starts.
func queueNameOf(hcm *HttpCallbackManager) string {
	return hcm.Config.GetString("Components.CallbackManager.Queue")
}

// dispatchOnce performs a single claim+delivery cycle without the polling loop.
func dispatchOnce(t *testing.T, hcm *HttpCallbackManager, ctx context.Context) bool {
	t.Helper()

	item, _, err := hcm.Database.Dequeue(hcm._queueName, database.DequeueOptions{
		WorkerID:   "callback-manager-test",
		WorkerType: Name,
		RetryLimit: hcm._retryLimit(),
	})
	if err != nil {
		return false
	}

	hcm._send(ctx, item)
	return true
}

func TestCallbackRetryThenSuccessCountsOnce(t *testing.T) {
	t.Parallel()

	hcm := newCallbackTestManager(t, 1, 3, 2)
	hcm.Logger = newQuietLogger()

	r := newReceiver(t, http.StatusInternalServerError, http.StatusInternalServerError, http.StatusOK)

	item := makeCallbackQueueable(t, "task-1", r.URL())
	enqueueCallback(t, hcm, item)

	ctx := context.Background()

	// Attempt 1 and 2 fail, attempt 3 succeeds.
	for i := 1; i <= 3; i++ {
		require.True(t, dispatchOnce(t, hcm, ctx), "attempt %d should claim the callback", i)
	}

	assert.Equal(t, 3, r.Requests(), "receiver must see exactly one request per attempt")
	assert.Equal(t, 2, callbackRetry(t, hcm, "task-1"), "only failed attempts count as retries")
	assert.Equal(t, data.QueueStatusFinished, callbackStatus(t, hcm, "task-1"))

	// Nothing is left to deliver, so a repeated success can not be sent again.
	assert.False(t, dispatchOnce(t, hcm, ctx))
	assert.Equal(t, 3, r.Requests())
}

func TestCallbackFailsAfterRetryLimitKeepsLastError(t *testing.T) {
	t.Parallel()

	hcm := newCallbackTestManager(t, 1, 2, 2)
	hcm.Logger = newQuietLogger()

	r := newReceiver(t, http.StatusInternalServerError, http.StatusInternalServerError, http.StatusInternalServerError)

	item := makeCallbackQueueable(t, "task-1", r.URL())
	enqueueCallback(t, hcm, item)

	ctx := context.Background()

	// With a limit of two, the second failed attempt is the terminal one.
	require.True(t, dispatchOnce(t, hcm, ctx))
	assert.Equal(t, data.QueueStatusWaiting, callbackStatus(t, hcm, "task-1"))
	assert.Equal(t, 1, callbackRetry(t, hcm, "task-1"))

	require.True(t, dispatchOnce(t, hcm, ctx))
	assert.Equal(t, data.QueueStatusFailed, callbackStatus(t, hcm, "task-1"))
	assert.Equal(t, 2, callbackRetry(t, hcm, "task-1"))
	assert.Contains(t, hcm.Database.LastError(hcm._queueName, "task-1"), "callback receiver responded with status code 500")

	// A failed callback is not delivered any more.
	assert.False(t, dispatchOnce(t, hcm, ctx))
	assert.Equal(t, 2, r.Requests())
}

func TestCallbackInterruptedDeliveryIsNotCounted(t *testing.T) {
	t.Parallel()

	hcm := newCallbackTestManager(t, 1, 3, 30)
	hcm.Logger = newQuietLogger()

	// The receiver reads a POST body and then hangs until the context is
	// cancelled. Reading the body first is required: net/http only notices a
	// cancelled request context while the connection is being served.
	received := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		received <- struct{}{}
		<-req.Context().Done()
	}))
	serverClose := sync.OnceFunc(server.Close)
	defer serverClose()

	item := makeCallbackQueueable(t, "task-1", server.URL)
	enqueueCallback(t, hcm, item)

	ctx, cancel := context.WithCancel(context.Background())

	claimed, _, err := hcm.Database.Dequeue(hcm._queueName, database.DequeueOptions{
		WorkerID:   "callback-manager-test",
		WorkerType: Name,
		RetryLimit: hcm._retryLimit(),
	})
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		hcm._send(ctx, claimed)
	}()

	<-received
	cancel() // simulate SIGTERM while the request is in flight
	<-done

	assert.Equal(t, 0, callbackRetry(t, hcm, "task-1"), "an interrupted delivery must not count as a retry")
	assert.Equal(t, data.QueueStatusWaiting, callbackStatus(t, hcm, "task-1"), "the callback must be back in the waiting queue")

	// It is claimable again after the interruption.
	again, _, err := hcm.Database.Dequeue(hcm._queueName, database.DequeueOptions{
		WorkerID:   "callback-manager-test",
		WorkerType: Name,
		RetryLimit: hcm._retryLimit(),
	})
	require.NoError(t, err)
	assert.Equal(t, "task-1", again.ID)
	assert.Equal(t, 0, callbackRetry(t, hcm, "task-1"))

	// Finish it so the queue is clean.
	require.NoError(t, hcm.Database.Finished(hcm._queueName, again))
}

func TestCallbackWorkerRestartRedeliversAbandonedCallback(t *testing.T) {
	t.Parallel()

	hcm := newCallbackTestManager(t, 1, 3, 2)
	hcm.Logger = newQuietLogger()

	r := newReceiver(t, http.StatusOK)

	item := makeCallbackQueueable(t, "task-1", r.URL())
	enqueueCallback(t, hcm, item)

	// Simulate a crash right after claim: the item stays "working".
	_, _, err := hcm.Database.Dequeue(hcm._queueName, database.DequeueOptions{
		WorkerID:   "callback-manager-test",
		WorkerType: Name,
		RetryLimit: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, data.QueueStatusWorking, callbackStatus(t, hcm, "task-1"))
	assert.Equal(t, 0, r.Requests())

	// The restarted worker reclaims and redelivers it.
	require.True(t, dispatchOnce(t, hcm, context.Background()))

	assert.Equal(t, 1, r.Requests())
	assert.Equal(t, 1, callbackRetry(t, hcm, "task-1"), "an abandoned claim counts as one failed attempt")
	assert.Equal(t, data.QueueStatusFinished, callbackStatus(t, hcm, "task-1"))
}

func TestCallbackReceiverRecoversAfterTemporaryOutage(t *testing.T) {
	t.Parallel()

	hcm := newCallbackTestManager(t, 1, 5, 2)
	hcm.Logger = newQuietLogger()

	// First two attempts fail with 500, then the receiver recovers.
	r := newReceiver(t, http.StatusInternalServerError, http.StatusInternalServerError,
		http.StatusOK, http.StatusOK)

	item := makeCallbackQueueable(t, "task-1", r.URL())
	enqueueCallback(t, hcm, item)

	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		require.True(t, dispatchOnce(t, hcm, ctx))
	}

	assert.Equal(t, 3, r.Requests())
	assert.Equal(t, 2, callbackRetry(t, hcm, "task-1"))
	assert.Equal(t, data.QueueStatusFinished, callbackStatus(t, hcm, "task-1"))
}

func TestCallbackPayloadIsDeliveredAsJson(t *testing.T) {
	t.Parallel()

	hcm := newCallbackTestManager(t, 1, 3, 2)
	hcm.Logger = newQuietLogger()

	r := newReceiver(t, http.StatusOK)
	item := makeCallbackQueueable(t, "task-1", r.URL())
	enqueueCallback(t, hcm, item)

	require.True(t, dispatchOnce(t, hcm, context.Background()))

	bodies := r.ReceivedBodies()
	require.Len(t, bodies, 1)

	var decoded map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(bodies[0]), &decoded))
	assert.Equal(t, "task-1", decoded["task_id"])
	assert.Equal(t, "video transcoded", decoded["message"])
}

// newQuietLogger returns a logger which discards output.
func newQuietLogger() *logger.Logger {
	return logger.NewWithConfig(logger.Options{
		Output: []data.LoggerOutputConfig{
			{OutputType: data.BufferLoggerOutputType, OutputWriter: io.Discard},
		},
		Level: []int{},
	})
}
