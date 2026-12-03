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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"openseawave.com/rasbora/internal/data"
)

// newLoopTestManager builds a callback manager which can run the real polling
// loop (StartCallbackManager) against the local Redis.
func newLoopTestManager(t *testing.T, checkInterval, retryLimit, sendingTimeout int) *HttpCallbackManager {
	t.Helper()

	v := viper.New()

	queueName := "callback_loop_" + strings.ReplaceAll(t.Name(), "/", "-")
	v.Set("Components.CallbackManager.Queue", queueName)
	v.Set("Components.CallbackManager.UniqueID", "callback-loop-worker")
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

	hcm := newCallbackTestManagerFromViper(t, v, queueName)
	hcm.Logger = newQuietLogger()

	return hcm
}

func TestStartCallbackManagerDeliversAfterOutage(t *testing.T) {
	t.Parallel()

	hcm := newLoopTestManager(t, 1, 5, 2)

	var requests int32
	var codes = []int{http.StatusInternalServerError, http.StatusInternalServerError, http.StatusOK}
	var nextCode int32
	received := make(chan struct{}, 8)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		atomic.AddInt32(&requests, 1)
		received <- struct{}{}
		i := atomic.AddInt32(&nextCode, 1) - 1
		code := http.StatusOK
		if int(i) < len(codes) {
			code = codes[i]
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(server.Close)

	queueName := queueNameOf(hcm)

	item := makeCallbackQueueable(t, "task-1", server.URL)
	require.NoError(t, hcm.Database.Enqueue(queueName, item))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		hcm.StartCallbackManager(ctx)
	}()

	waitForStatus(t, hcm, "task-1", data.QueueStatusFinished, 20*time.Second)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("callback manager did not stop after cancel")
	}

	assert.Equal(t, int32(3), atomic.LoadInt32(&requests), "receiver must see one request per attempt")
	assert.Equal(t, 2, callbackRetry(t, hcm, "task-1"))
}

func TestStartCallbackManagerShutdownDuringDeliveryReturnsItem(t *testing.T) {
	t.Parallel()

	hcm := newLoopTestManager(t, 1, 5, 60)

	requestStarted := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		requestStarted <- struct{}{}
		<-req.Context().Done()
	}))
	t.Cleanup(server.Close)

	queueName := queueNameOf(hcm)

	item := makeCallbackQueueable(t, "task-1", server.URL)
	require.NoError(t, hcm.Database.Enqueue(queueName, item))

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)
		hcm.StartCallbackManager(ctx)
	}()

	select {
	case <-requestStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("callback was never delivered")
	}

	cancel() // simulate SIGTERM while the callback is in flight
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("callback manager did not stop after cancel")
	}

	assert.Equal(t, data.QueueStatusWaiting, callbackStatus(t, hcm, "task-1"),
		"the interrupted callback must be back in the waiting queue")
	assert.Equal(t, 0, callbackRetry(t, hcm, "task-1"),
		"an interrupted delivery must not be counted as a retry")
}

func TestStartCallbackManagerStopsPromptlyWhenIdle(t *testing.T) {
	t.Parallel()

	hcm := newLoopTestManager(t, 5, 3, 2)

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)
		hcm.StartCallbackManager(ctx)
	}()

	// The polling interval is five seconds; cancellation must not wait for it.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("callback manager waited for its polling interval instead of stopping")
	}
}

func waitForStatus(t *testing.T, hcm *HttpCallbackManager, id, status string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if callbackStatus(t, hcm, id) == status {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("callback %q did not reach status %q, current status %q", id, status, callbackStatus(t, hcm, id))
}
