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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"openseawave.com/rasbora/internal/config"
	"openseawave.com/rasbora/internal/data"
	"openseawave.com/rasbora/internal/database"
	"openseawave.com/rasbora/internal/logger"
)

// ErrDeliveryInterrupted marks a callback delivery which was stopped because the
// process received a shutdown signal. Such a delivery must neither be reported
// as failed nor be counted as a retry.
var ErrDeliveryInterrupted = errors.New("callback delivery was interrupted by shutdown")

// HttpCallbackManager use http to send callbacks.
type HttpCallbackManager struct {
	Config     *config.Config
	Logger     *logger.Logger
	Database   *database.Database
	workerId   string
	_queueName string
}

// StartCallbackManager start callback worker who listen for new callbacks
func (hcm *HttpCallbackManager) StartCallbackManager(ctx context.Context) {

	// get callback manager queue name
	hcm._queueName = hcm.Config.GetString("Components.CallbackManager.Queue")

	// get callback manager worker id
	hcm.workerId = hcm.Config.GetString("Components.CallbackManager.UniqueID")

	// get callback manager time interval used to check for new callback.
	checkNewCallbackInterval := hcm.Config.GetInt("Components.CallbackManager.CheckNewCallbackInterval")

	hcm.Logger.Info(
		"http_callback_manager",
		"try to init callback manager worker",
		map[string]interface{}{
			"callback_worker_id": hcm.workerId,
		},
	)

	// A ticker (instead of a blocking sleep) keeps the worker responsive to
	// shutdown signals even when the configured interval is long.
	ticker := time.NewTicker(time.Duration(checkNewCallbackInterval) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			hcm.Logger.Info(
				"http_callback_manager",
				"callback manager is shutting down, no callback is in flight",
				map[string]interface{}{
					"callback_worker_id": hcm.workerId,
				},
			)
			return
		case <-ticker.C:
			callback, recovered, err := hcm.Database.Dequeue(hcm._queueName, database.DequeueOptions{
				WorkerID:   hcm.workerId,
				WorkerType: Name,
				RetryLimit: hcm._retryLimit(),
			})

			// Abandoned callbacks which already exhausted their retries can not
			// be delivered any more; make the terminal failure visible.
			for _, abandoned := range recovered {
				hcm.Logger.Error(
					"http_callback_manager",
					"callback was abandoned by a dead worker and reached the retry limit, it will not be delivered",
					map[string]interface{}{
						"callback_id":        abandoned.Item.ID,
						"callback_worker_id": hcm.workerId,
						"callback_failure":   abandoned.FailureCause,
					},
				)
			}

			if err != nil {
				hcm.Logger.Debug(
					"http_callback_manager",
					"callbacks queue is empty",
					map[string]interface{}{
						"callback_worker_id": hcm.workerId,
					},
				)
				continue
			}

			hcm.Logger.Success(
				"http_callback_manager",
				"preparing new callback to send",
				map[string]interface{}{
					"callback_id":        callback.ID,
					"callback_worker_id": hcm.workerId,
				},
			)

			hcm._send(ctx, callback)
		}
	}
}

// _retryLimit returns the configured retry limit for callbacks.
func (hcm *HttpCallbackManager) _retryLimit() int {
	retryLimit := hcm.Config.GetInt("Components.CallbackManager.MakeAsFailedAfterRetry")
	if retryLimit <= 0 {
		retryLimit = 1
	}
	return retryLimit
}

// _send trying to send callback
func (hcm *HttpCallbackManager) _send(ctx context.Context, item data.Queueable) {

	//recover from panic
	defer func() {
		if r := recover(); r != nil {
			jsonData, _ := json.Marshal(r)
			hcm.Logger.Error(
				"http_callback_manager.send",
				fmt.Sprintf("we got panic: %v", string(jsonData)),
				map[string]interface{}{
					"callback_id":        item.ID,
					"callback_worker_id": hcm.workerId,
				},
			)
			hcm._failed(item, errors.New(string(jsonData)))
		}
	}()

	// get callback payload from queue item.
	callbackAsJsonBytes, errJ := json.Marshal(item.Payload)
	if errJ != nil {
		hcm.Logger.Error(
			"http_callback_manager.send",
			fmt.Sprintf("cannot cast queueable to json string: %v", errJ.Error()),
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
		hcm._failed(item, errJ)
		return
	}

	// set callback payload
	var callbackPayload data.Callback
	if errU := json.Unmarshal(callbackAsJsonBytes, &callbackPayload); errU != nil {
		hcm.Logger.Error(
			"http_callback_manager.send",
			fmt.Sprintf("cannot cast queueable to callback struct: %v", errU.Error()),
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
		hcm._failed(item, errU)
		return
	}

	hcm.Logger.Debug(
		"http_callback_manager.send",
		"preparing callback",
		map[string]interface{}{
			"callback_id":        item.ID,
			"callback_worker_id": hcm.workerId,
			"callback_data":      callbackPayload,
		},
	)

	//generate post request with callback endpoint and payload
	req, err := http.NewRequestWithContext(ctx, "POST", callbackPayload.URL, bytes.NewBuffer(callbackAsJsonBytes))
	if err != nil {
		hcm.Logger.Error(
			"http_callback_manager.send",
			fmt.Sprintf("cannot create http request: %v", err.Error()),
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
		hcm._failed(item, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	//trying to send callback throw http post request
	sendTimeout := hcm.Config.GetInt("Components.CallbackManager.Http.SendingTimeout")
	if sendTimeout <= 0 {
		sendTimeout = 15
	}
	client := &http.Client{
		Timeout: time.Duration(sendTimeout) * time.Second,
	}
	response, err := client.Do(req)
	if err != nil {
		// A request aborted by a shutdown signal is not a failure: the item is
		// returned to the waiting queue untouched so it can be delivered later.
		if ctx.Err() != nil {
			hcm._interrupted(item)
			return
		}

		hcm.Logger.Error(
			"http_callback_manager.send",
			fmt.Sprintf("callback cannot send receiver unreachable: %v", err.Error()),
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
		hcm._failed(item, err)
		return
	}

	defer func(Body io.ReadCloser) {
		_ = Body.Close()
	}(response.Body)

	//read response from receiver
	bodyData, err := io.ReadAll(response.Body)
	if err != nil {
		// Closing the response body after a shutdown signal can surface a read
		// error which is not a delivery failure either.
		if ctx.Err() != nil {
			hcm._interrupted(item)
			return
		}

		hcm.Logger.Error(
			"http_callback_manager.send",
			fmt.Sprintf("cannot read receiver response body: %v", err.Error()),
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
		hcm._failed(item, err)
		return
	}

	hcm.Logger.Debug(
		"http_callback_manager.send",
		"receiver response with data",
		map[string]interface{}{
			"callback_id":        item.ID,
			"callback_worker_id": hcm.workerId,
			"callback_response":  string(bodyData),
		},
	)

	//receiver handle the callback without issues
	if response.StatusCode == http.StatusOK {
		hcm.Logger.Success(
			"http_callback_manager.send",
			"callback successfully sent",
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
		hcm._success(item)
		return
	}

	//receiver can not handle the callback
	hcm.Logger.Error(
		"http_callback_manager.send",
		"callback receiver response with error",
		map[string]interface{}{
			"callback_id":                   item.ID,
			"callback_worker_id":            hcm.workerId,
			"callback_response":             string(bodyData),
			"callback_response_status_code": response.StatusCode,
		},
	)

	//callback fail to send or receive
	cause := fmt.Errorf("callback receiver responded with status code %d: %s", response.StatusCode, string(bodyData))
	hcm._failed(item, cause)
}

// _failed handle failed callback. The retry counter is increased exactly once by
// the queue itself and the decision between retrying and failing is atomic.
func (hcm *HttpCallbackManager) _failed(item data.Queueable, err error) {

	retryLimit := hcm._retryLimit()

	failed, retryCount, queueErr := hcm.Database.Retry(hcm._queueName, item, retryLimit, err)
	if queueErr != nil {
		if errors.Is(queueErr, database.ErrItemInTerminalState) {
			// Another attempt already resolved this callback; do not count or
			// report it twice.
			hcm.Logger.Debug(
				"http_callback_manager.failed",
				"callback already reached a terminal state, failure was not counted again",
				map[string]interface{}{
					"callback_id":        item.ID,
					"callback_worker_id": hcm.workerId,
				},
			)
			return
		}

		if errors.Is(queueErr, database.ErrClaimLost) {
			hcm.Logger.Warn(
				"http_callback_manager.failed",
				"callback claim was taken over by another worker, retry was not counted",
				map[string]interface{}{
					"callback_id":        item.ID,
					"callback_worker_id": hcm.workerId,
				},
			)
			return
		}

		hcm.Logger.Error(
			"http_callback_manager.failed",
			fmt.Sprintf("cannot update callback retry state: %v", queueErr.Error()),
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
		return
	}

	if failed {
		hcm.Logger.Debug(
			"http_callback_manager.failed",
			"failed to send callback after too many retries",
			map[string]interface{}{
				"callback_id":          item.ID,
				"callback_worker_id":   hcm.workerId,
				"callback_retry_count": retryCount,
				"callback_max_retry":   retryLimit,
				"callback_last_error":  err.Error(),
			},
		)
		return
	}

	hcm.Logger.Debug(
		"http_callback_manager.failed",
		"return callback to waiting queue again to retry send callback one more time",
		map[string]interface{}{
			"callback_id":          item.ID,
			"callback_worker_id":   hcm.workerId,
			"callback_retry_count": retryCount,
			"callback_max_retry":   retryLimit,
		},
	)
}

// _interrupted returns an in-flight callback to the waiting queue because the
// process is shutting down. No retry is counted and the item is not lost.
func (hcm *HttpCallbackManager) _interrupted(item data.Queueable) {
	if err := hcm.Database.Release(hcm._queueName, item, ErrDeliveryInterrupted); err != nil {
		hcm.Logger.Error(
			"http_callback_manager.interrupted",
			fmt.Sprintf("cannot return interrupted callback to waiting queue: %v", err.Error()),
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
		return
	}

	hcm.Logger.Warn(
		"http_callback_manager.interrupted",
		"callback delivery was interrupted by shutdown and returned to waiting queue without counting a retry",
		map[string]interface{}{
			"callback_id":        item.ID,
			"callback_worker_id": hcm.workerId,
		},
	)
}

// _success handle successful callback
func (hcm *HttpCallbackManager) _success(item data.Queueable) {
	if err := hcm.Database.Finished(hcm._queueName, item); err != nil {
		if errors.Is(err, database.ErrClaimLost) {
			hcm.Logger.Warn(
				"http_callback_manager.success",
				"callback claim was taken over by another worker, success was not recorded",
				map[string]interface{}{
					"callback_id":        item.ID,
					"callback_worker_id": hcm.workerId,
				},
			)
			return
		}

		hcm.Logger.Error(
			"http_callback_manager.success",
			fmt.Sprintf("cannot mark callback as finished: %v", err.Error()),
			map[string]interface{}{
				"callback_id":        item.ID,
				"callback_worker_id": hcm.workerId,
			},
		)
	}
}
