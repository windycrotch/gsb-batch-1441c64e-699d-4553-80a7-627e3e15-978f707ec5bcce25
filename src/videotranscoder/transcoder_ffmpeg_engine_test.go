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

package videotranscoder

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"openseawave.com/rasbora/internal/config"
	"openseawave.com/rasbora/internal/data"
	"openseawave.com/rasbora/internal/database"
	"openseawave.com/rasbora/internal/logger"
)

const defaultTestRedisAddress = "127.0.0.1:6390"

// queueSequence makes every test construction use its own queue names, so
// repeated runs (-count=N) and parallel runs never share Redis state.
var queueSequence int64

func testRedisAddress() string {
	if addr := os.Getenv("RASBORA_TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return defaultTestRedisAddress
}

func newTestConfig(t *testing.T) (*config.Config, *database.Database) {
	t.Helper()

	queueSuffix := fmt.Sprintf("%s-%d", strings.ReplaceAll(t.Name(), "/", "-"), atomic.AddInt64(&queueSequence, 1))

	v := viper.New()
	v.Set("Components.VideoTranscoding.Queue", "video_transcoder_test_"+queueSuffix)
	v.Set("Components.VideoTranscoding.UniqueID", "video-transcoder-test")
	v.Set("Components.VideoTranscoding.MakeAsFailedAfterRetry", 3)
	v.Set("Components.CallbackManager.Queue", "callback_manager_test_"+queueSuffix)
	v.Set("Heartbeat.Enabled", false)
	v.Set("Heartbeat.SendInterval", 1)
	v.Set("Database.Redis.Structure.Cluster.Heartbeat", "rasbora:cluster:heartbeat")
	// The suffix must match the production key layout (lowercase) so the
	// cleanup below and the real queue names agree.
	for _, key := range []string{"waiting", "status", "worker", "retry", "processing", "items", "logs"} {
		v.Set("Database.Redis.Structure.Queue."+strings.ToUpper(key[:1])+key[1:], "rasbora:queue:{{name}}:"+key)
	}

	client := redis.NewClient(&redis.Options{Addr: testRedisAddress()})
	require.NoError(t, client.Ping(context.Background()).Err(), "local redis is required for acceptation tests")
	t.Cleanup(func() { _ = client.Close() })

	rdm := &database.RedisDatabaseManager{
		Redis:  client,
		Config: config.New(&config.ViperConfigManager{Viper: v}),
	}

	clearKeys := func() {
		_ = client.Del(context.Background(),
			"rasbora:queue:video_transcoder_test_"+queueSuffix+":waiting",
			"rasbora:queue:video_transcoder_test_"+queueSuffix+":status",
			"rasbora:queue:video_transcoder_test_"+queueSuffix+":worker",
			"rasbora:queue:video_transcoder_test_"+queueSuffix+":retry",
			"rasbora:queue:video_transcoder_test_"+queueSuffix+":processing",
			"rasbora:queue:video_transcoder_test_"+queueSuffix+":items",
			"rasbora:queue:video_transcoder_test_"+queueSuffix+":logs",
			"rasbora:queue:callback_manager_test_"+queueSuffix+":waiting",
			"rasbora:queue:callback_manager_test_"+queueSuffix+":status",
			"rasbora:queue:callback_manager_test_"+queueSuffix+":worker",
			"rasbora:queue:callback_manager_test_"+queueSuffix+":retry",
			"rasbora:queue:callback_manager_test_"+queueSuffix+":processing",
			"rasbora:queue:callback_manager_test_"+queueSuffix+":items",
			"rasbora:queue:callback_manager_test_"+queueSuffix+":logs",
		)
	}

	// Start from a clean slate so a previous run never leaks into this one.
	clearKeys()
	t.Cleanup(clearKeys)

	return config.New(&config.ViperConfigManager{Viper: v}), database.New(rdm)
}

func newTestEngine(t *testing.T) *FfmpegTranscoderEngine {
	t.Helper()

	cfg, db := newTestConfig(t)

	return &FfmpegTranscoderEngine{
		Config:                   cfg,
		Database:                 db,
		Logger:                   logger.NewWithConfig(logger.Options{Output: []data.LoggerOutputConfig{{OutputType: data.BufferLoggerOutputType, OutputWriter: io.Discard}}}),
		_videoTranscoderWorkerID: "video-transcoder-test",
		_callbackManagerQueue:    cfg.GetString("Components.CallbackManager.Queue"),
	}
}

func TestNotifyAbandonedTaskQueuesFailureCallback(t *testing.T) {
	t.Parallel()

	engine := newTestEngine(t)

	task := data.Task{
		ID:        "task-1",
		Label:     "abandoned task",
		CreatedAt: 123,
	}
	priority := float64(2)
	task.Priority = &priority
	task.Callback.URL = "http://receiver.example/callback"
	task.Callback.Data = map[string]interface{}{"external_ref": "ref-1"}

	engine._notifyAbandonedTask(database.RecoveredItem{
		Item: data.Queueable{
			ID:       "task-1",
			Priority: priority,
			Payload:  task,
		},
		FailureCause: "abandoned",
	})

	item, _, err := engine.Database.Dequeue(engine._callbackManagerQueue, database.DequeueOptions{
		WorkerID:   "test-inspector",
		WorkerType: "CallbackManager",
		RetryLimit: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, "task-1", item.ID)

	payloadBytes, err := json.Marshal(item.Payload)
	require.NoError(t, err)

	var callback data.Callback
	require.NoError(t, json.Unmarshal(payloadBytes, &callback))
	assert.True(t, callback.Error)
	assert.Equal(t, "abandoned", callback.Message)
	assert.Equal(t, "http://receiver.example/callback", callback.URL)
	assert.Equal(t, int64(123), callback.TaskTimeline.Add)
}

func TestNotifyAbandonedTaskIgnoresTaskWithoutCallbackURL(t *testing.T) {
	t.Parallel()

	engine := newTestEngine(t)

	engine._notifyAbandonedTask(database.RecoveredItem{
		Item: data.Queueable{
			ID:      "task-1",
			Payload: data.Task{ID: "task-1"},
		},
		FailureCause: "abandoned",
	})

	_, _, err := engine.Database.Dequeue(engine._callbackManagerQueue, database.DequeueOptions{
		WorkerID:   "test-inspector",
		WorkerType: "CallbackManager",
		RetryLimit: 3,
	})
	require.ErrorIs(t, err, database.ErrQueueEmpty)
}
