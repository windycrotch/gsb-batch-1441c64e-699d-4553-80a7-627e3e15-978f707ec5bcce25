// SPDX-FileCopyrightText: 2024 Greenbone AG <https://greenbone.net>
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package notificationservice

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/greenbone/opensight-golang-libraries/pkg/notifications"
	"github.com/greenbone/opensight-notification-service/pkg/models"
	"github.com/greenbone/opensight-notification-service/pkg/services/notificationservice/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func Test_NotificationService_CreateNotification_Failure(t *testing.T) {

	// received notification
	notification := models.Notification{
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}

	synctest.Test(t, func(t *testing.T) {
		mockNotificationRepo := mocks.NewNotificationRepository(t)
		ruleService := mocks.NewRuleService(t) // no config, any call to the rule service in this test would be wrong behavior

		// setup mock
		mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(notification, assert.AnError).Once()

		// no config of further mocks, as they are not expected to be called in this test
		notificationService := NewNotificationService(
			mockNotificationRepo, ruleService, nil, nil, nil, nil).(*notificationService)

		defer notificationService.cancelForwardRetriesWorker()

		_, err := notificationService.CreateNotification(context.Background(), notification)
		require.Error(t, err)

		synctest.Wait()
	})

}

func Test_NotificationService_CreateNotification_Forwarding(t *testing.T) {
	// Test verifies that notifications can be forwarded to all channel types.
	// Additionally it verifies that failure in forwarding to one recipient/channel
	// does not affect other recipients/channels.

	synctest.Test(t, func(t *testing.T) {
		notification := models.Notification{
			Origin:      "Test Origin",
			OriginClass: "/serviceID/origin1",
			Timestamp:   "2024-01-01T00:00:00Z",
			Title:       "Test Notification",
			Detail:      "This is a test notification",
			Level:       notifications.LevelInfo,
		}

		matchMailSubject := mock.MatchedBy(func(subject string) bool {
			return strings.Contains(subject, notification.Title)
		})
		matchMessage := mock.MatchedBy(func(message string) bool {
			return strings.Contains(message, notification.Title) && strings.Contains(message, notification.Detail)
		})

		// Create three channels, each with a different type
		mattermostChannel := models.NotificationChannel{
			Id:          "mattermost-channel-id",
			ChannelType: models.ChannelTypeMattermost,
			ChannelName: "Mattermost Channel",
			WebhookUrl:  new("https://mattermost.example.com/webhook"),
		}

		teamsChannel := models.NotificationChannel{
			Id:          "teams-channel-id",
			ChannelType: models.ChannelTypeTeams,
			ChannelName: "Teams Channel",
			WebhookUrl:  new("https://teams.example.com/webhook"),
		}

		mailChannel := models.NotificationChannel{
			Id:          "mail-channel-id",
			ChannelType: models.ChannelTypeMail,
			ChannelName: "Mail Channel",
		}

		actions := []models.Action{ // simulates three matching rules
			{
				Channel: models.ChannelReference{
					ID:   mattermostChannel.Id,
					Type: mattermostChannel.ChannelType,
				},
			},
			{
				Channel: models.ChannelReference{
					ID:   teamsChannel.Id,
					Type: teamsChannel.ChannelType,
				},
			},
			{
				Channel: models.ChannelReference{
					ID:   mailChannel.Id,
					Type: mailChannel.ChannelType,
				},
				Recipient: "a@example.com",
			},
		}

		// Setup mocks
		mockNotificationRepo := mocks.NewNotificationRepository(t)
		ruleService := mocks.NewRuleService(t)
		channelService := mocks.NewNotificationChannelService(t)
		mailService := mocks.NewMailService(t)
		mattermostService := mocks.NewWebhookService(t)
		teamsService := mocks.NewWebhookService(t)

		mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(notification, nil).Once()
		ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(actions, nil)

		// Mock channel service calls - all three channels should be fetched
		channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, mattermostChannel.Id, mattermostChannel.ChannelType).
			Return(mattermostChannel, nil).Once()
		channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, teamsChannel.Id, teamsChannel.ChannelType).
			Return(teamsChannel, nil).Once()
		channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, mailChannel.Id, mailChannel.ChannelType).
			Return(mailChannel, nil).Once()

		// Mock forwarding services
		// Rule/Action 1 (Mattermost) - should succeed
		mattermostService.EXPECT().SendMessage(
			*mattermostChannel.WebhookUrl,
			matchMessage,
		).Return(nil).Once()

		// Rule/Action 2 (Teams) - fails sending
		teamsService.EXPECT().SendMessage(
			*teamsChannel.WebhookUrl,
			matchMessage,
		).Return(assert.AnError).Once()

		// Rule/Action 3 (Mail) - should send despite rule 2 failing
		mailService.EXPECT().SendMail(
			mock.Anything,
			mailChannel,
			"a@example.com",
			matchMailSubject,
			notification.Detail,
		).Return(assert.AnError).Once()

		notificationService := NewNotificationService(
			mockNotificationRepo,
			ruleService,
			channelService,
			mailService,
			mattermostService,
			teamsService,
		).(*notificationService)

		defer notificationService.cancelForwardRetriesWorker()

		// Create notification should succeed even though some forwarding attempts fail
		_, err := notificationService.CreateNotification(context.Background(), notification)
		require.NoError(t, err)

		synctest.Wait()
	})
}

func Test_NotificationService_RetryLogic_MaxRetriesReached(t *testing.T) {
	t.Parallel()

	notification := models.Notification{
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}

	matchMailSubject := mock.MatchedBy(func(subject string) bool {
		return strings.Contains(subject, notification.Title)
	})
	matchMessage := mock.MatchedBy(func(message string) bool {
		return strings.Contains(message, notification.Title) && strings.Contains(message, notification.Detail)
	})

	mailchannel := models.NotificationChannel{
		Id:          "mail-channel-id",
		ChannelType: models.ChannelTypeMail,
		ChannelName: "Mail Channel",
	}
	teamsChannel := models.NotificationChannel{
		Id:          "teams-channel-id",
		ChannelType: models.ChannelTypeTeams,
		ChannelName: "Teams Channel",
		WebhookUrl:  new("https://teams.example.com/webhook"),
	}
	mattermostChannel := models.NotificationChannel{
		Id:          "mattermost-channel-id",
		ChannelType: models.ChannelTypeMattermost,
		ChannelName: "Mattermost Channel",
		WebhookUrl:  new("https://mattermost.example.com/webhook"),
	}
	expectFailedForwardNotification := func(notificationRepo *mocks.NotificationRepository) {
		notificationRepo.EXPECT().CreateNotification(
			mock.Anything,
			mock.MatchedBy(func(failureNotification models.Notification) bool {
				return failureNotification.Title == "Failed to forward notification \"Test Notification\"" &&
					strings.Contains(failureNotification.Detail, notification.Title) &&
					strings.Contains(failureNotification.Detail, notification.Timestamp) &&
					failureNotification.Level == notifications.LevelError
			}),
		).Return(models.Notification{}, nil).Once()
	}

	tests := map[string]struct {
		processRuleFailures int
		actions             []models.Action
		mockConfig          func(
			t *testing.T,
			notificationRepo *mocks.NotificationRepository,
			channelService *mocks.NotificationChannelService,
			mailService *mocks.MailService,
			mattermostService, teamsService *mocks.WebhookService,
		)
	}{
		"ProcessRules is retried up to max retries": {
			processRuleFailures: maxRetries + 1,
			mockConfig: func(t *testing.T, notificationRepo *mocks.NotificationRepository, channelService *mocks.NotificationChannelService, mailService *mocks.MailService, mattermostService, teamsService *mocks.WebhookService) {
				expectFailedForwardNotification(notificationRepo)
				// no more mock calls, as operation is aborted
			},
		},
		"Getting channel is retried up to max retries": {
			actions: []models.Action{{
				Channel: models.ChannelReference{
					ID:   teamsChannel.Id,
					Name: teamsChannel.ChannelName,
					Type: models.ChannelTypeTeams,
				}},
			},
			mockConfig: func(t *testing.T, notificationRepo *mocks.NotificationRepository, channelService *mocks.NotificationChannelService, _ *mocks.MailService, _, _ *mocks.WebhookService) {
				expectFailedForwardNotification(notificationRepo)
				channelService.EXPECT().GetNotificationChannelByIdAndType(
					mock.Anything,
					teamsChannel.Id,
					models.ChannelTypeTeams,
				).Return(models.NotificationChannel{}, assert.AnError).Times(maxRetries + 1)
			},
		},
		"Mail send is retried up to max retries": {
			actions: []models.Action{
				{
					Channel: models.ChannelReference{
						ID:   mailchannel.Id,
						Name: mailchannel.ChannelName,
						Type: mailchannel.ChannelType,
					},
					Recipient: "success@example.com",
				},
				{
					Channel: models.ChannelReference{
						ID:   mailchannel.Id,
						Name: mailchannel.ChannelName,
						Type: mailchannel.ChannelType,
					},
					Recipient: "failure@example.com",
				},
				{
					Channel: models.ChannelReference{
						ID:   mailchannel.Id,
						Name: mailchannel.ChannelName,
						Type: mailchannel.ChannelType,
					},
					Recipient: "maxRetries@example.com",
				},
			},
			mockConfig: func(t *testing.T, notificationRepo *mocks.NotificationRepository, channelService *mocks.NotificationChannelService, mailService *mocks.MailService, _, _ *mocks.WebhookService) {
				expectFailedForwardNotification(notificationRepo)
				channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, mailchannel.Id, models.ChannelTypeMail).
					Return(mailchannel, nil).Times(1 + (maxRetries + 1) + (maxRetries + 1))

				mailService.EXPECT().SendMail(
					mock.Anything,
					mailchannel,
					"success@example.com",
					matchMailSubject,
					notification.Detail,
				).Return(nil).Once()

				mailService.EXPECT().SendMail(
					mock.Anything,
					mailchannel,
					"failure@example.com",
					mock.MatchedBy(func(subject string) bool {
						return strings.Contains(subject, notification.Title)
					}),
					notification.Detail,
				).Return(assert.AnError).Times(maxRetries + 1)

				mailService.EXPECT().SendMail(
					mock.Anything,
					mailchannel,
					"maxRetries@example.com",
					matchMailSubject,
					notification.Detail,
				).Return(assert.AnError).Times(maxRetries)

				mailService.EXPECT().SendMail(
					mock.Anything,
					mailchannel,
					"maxRetries@example.com",
					matchMailSubject,
					notification.Detail,
				).Return(nil).Once()
			},
		},
		"Mattermost send is retried up to max retries": {
			actions: []models.Action{{
				Channel: models.ChannelReference{
					ID:   mattermostChannel.Id,
					Name: mattermostChannel.ChannelName,
					Type: models.ChannelTypeMattermost,
				},
			}},
			mockConfig: func(t *testing.T, notificationRepo *mocks.NotificationRepository, channelService *mocks.NotificationChannelService, _ *mocks.MailService, mattermostService, _ *mocks.WebhookService) {
				expectFailedForwardNotification(notificationRepo)
				channelService.EXPECT().GetNotificationChannelByIdAndType(
					mock.Anything,
					mattermostChannel.Id,
					models.ChannelTypeMattermost,
				).Return(mattermostChannel, nil).Times(maxRetries + 1)

				mattermostService.EXPECT().SendMessage(
					*mattermostChannel.WebhookUrl,
					matchMessage,
				).Return(assert.AnError).Times(maxRetries + 1)
			},
		},
		"Teams send is retried up to max retries": {
			actions: []models.Action{{
				Channel: models.ChannelReference{
					ID:   teamsChannel.Id,
					Name: teamsChannel.ChannelName,
					Type: models.ChannelTypeTeams,
				},
			}},
			mockConfig: func(t *testing.T, notificationRepo *mocks.NotificationRepository, channelService *mocks.NotificationChannelService, _ *mocks.MailService, _, teamsService *mocks.WebhookService) {
				expectFailedForwardNotification(notificationRepo)
				channelService.EXPECT().GetNotificationChannelByIdAndType(
					mock.Anything,
					teamsChannel.Id,
					models.ChannelTypeTeams,
				).Return(teamsChannel, nil).Times(maxRetries + 1)

				teamsService.EXPECT().SendMessage(
					*teamsChannel.WebhookUrl,
					matchMessage,
				).Return(assert.AnError).Times(maxRetries + 1)
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				mockNotificationRepo := mocks.NewNotificationRepository(t)
				ruleService := mocks.NewRuleService(t)
				channelService := mocks.NewNotificationChannelService(t)
				mailService := mocks.NewMailService(t)
				mattermostService := mocks.NewWebhookService(t)
				teamsService := mocks.NewWebhookService(t)

				notificationService := NewNotificationService(
					mockNotificationRepo,
					ruleService,
					channelService,
					mailService,
					mattermostService,
					teamsService,
				).(*notificationService)

				// stop the worker to avoid go routines leak
				defer notificationService.cancelForwardRetriesWorker()

				mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(notification, nil).Once()

				if tt.processRuleFailures > 0 {
					ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(nil, assert.AnError).Times(tt.processRuleFailures)
				}
				if tt.processRuleFailures <= maxRetries {
					ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(tt.actions, nil).Once()
				}

				if tt.mockConfig != nil {
					tt.mockConfig(t, mockNotificationRepo, channelService, mailService, mattermostService, teamsService)
				}

				// Create notification - this triggers initial send which will fail
				_, err := notificationService.CreateNotification(context.Background(), notification)
				require.NoError(t, err)

				// wait until all retries have been processed
				// note: use generous duration, failing with exponential backoff after max retries
				// takes roughly `baseDelayRetryForwarding*(2^(maxRetries+1)-1)`
				time.Sleep(baseDelayRetryForwarding*(1<<uint(maxRetries+1)-1) + 5*time.Hour)
				synctest.Wait()
			})
		})
	}

}

func Test_NotificationService_RetryLogic_QueueOverflow(t *testing.T) {
	// Test verifies that at maximum the configured queue capacity of failed send attempts
	// are retained for retrying. Failed sends beyond the capacity are dropped gracefully,
	// are not retried, and a user facing failure notification is written for every affected
	// forwarding target.

	notification := models.Notification{
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}

	teamsChannel := models.NotificationChannel{
		Id:          "teams-channel-id",
		ChannelType: models.ChannelTypeTeams,
		ChannelName: "Teams Channel",
		WebhookUrl:  new("https://teams.example.com/webhook"),
	}

	// small queue capacity to keep the test fast; the capacity is what makes the drop
	// behavior observable
	const queueCapacity = 3
	const overflow = 4
	const totalAttempts = queueCapacity + overflow

	mockNotificationRepo := mocks.NewNotificationRepository(t)
	channelService := mocks.NewNotificationChannelService(t)
	teamsService := mocks.NewWebhookService(t)

	notificationService := NewNotificationService(
		mockNotificationRepo,
		mocks.NewRuleService(t), // no rule processing expected in this test
		channelService,
		nil,
		nil,
		teamsService,
	).(*notificationService)

	// The retries worker is not started for this test, so the queue cannot drain while
	// the tasks are enqueued. This makes the overflow deterministic.
	notificationService.queueCapacity = queueCapacity

	// each forwarding target (channel + recipient) is reported only once
	mockNotificationRepo.EXPECT().CreateNotification(
		mock.Anything,
		mock.MatchedBy(func(failureNotification models.Notification) bool {
			return failureNotification.Title == `Failed to forward notification "Test Notification"` &&
				strings.Contains(failureNotification.Detail, notification.Title) &&
				strings.Contains(failureNotification.Detail, teamsChannel.ChannelName) &&
				strings.Contains(failureNotification.Detail, "retry queue is full") &&
				failureNotification.Level == notifications.LevelError
		}),
	).Return(models.Notification{}, nil).Once()

	channelService.EXPECT().GetNotificationChannelByIdAndType(
		mock.Anything,
		teamsChannel.Id,
		teamsChannel.ChannelType,
	).Return(teamsChannel, nil).Times(totalAttempts)

	// all initial attempts fail
	teamsService.EXPECT().SendMessage(
		*teamsChannel.WebhookUrl,
		mock.MatchedBy(func(message string) bool {
			return strings.Contains(message, notification.Title)
		}),
	).Return(assert.AnError).Times(totalAttempts)

	// fail the same target more often than the queue can hold; the surplus is dropped and
	// reported exactly once
	for range totalAttempts {
		notificationService.forwardNotification(newFailedSendTask(notification, teamsChannel))
	}

	// the queue is filled up to its capacity, the rest was dropped
	require.Equal(t, queueCapacity, notificationService.queuedTasks())
}

func Test_NotificationService_QueueOverflow_EachTargetReported(t *testing.T) {
	// Test verifies that when the queue is full, a failure notification is written for each
	// affected forwarding target, including multiple recipients of the same mail channel.

	notification := models.Notification{
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}

	mailChannel := models.NotificationChannel{
		Id:          "mail-channel-id",
		ChannelType: models.ChannelTypeMail,
		ChannelName: "Mail Channel",
	}

	recipients := []string{"a@example.com", "b@example.com", "c@example.com"}

	mockNotificationRepo := mocks.NewNotificationRepository(t)
	channelService := mocks.NewNotificationChannelService(t)
	mailService := mocks.NewMailService(t)

	notificationService := NewNotificationService(
		mockNotificationRepo,
		mocks.NewRuleService(t),
		channelService,
		mailService,
		nil,
		nil,
	).(*notificationService)
	notificationService.queueCapacity = 1

	// the first recipient fills the queue, the remaining recipients must each be reported
	for range recipients[1:] {
		mockNotificationRepo.EXPECT().CreateNotification(
			mock.Anything,
			mock.MatchedBy(func(failureNotification models.Notification) bool {
				return failureNotification.Title == `Failed to forward notification "Test Notification"` &&
					strings.Contains(failureNotification.Detail, notification.Title) &&
					strings.Contains(failureNotification.Detail, mailChannel.ChannelName) &&
					strings.Contains(failureNotification.Detail, "retry queue is full") &&
					failureNotification.Level == notifications.LevelError
			}),
		).Return(models.Notification{}, nil).Once()
	}

	channelService.EXPECT().GetNotificationChannelByIdAndType(
		mock.Anything,
		mailChannel.Id,
		mailChannel.ChannelType,
	).Return(mailChannel, nil).Times(len(recipients))

	mailService.EXPECT().SendMail(
		mock.Anything,
		mailChannel,
		mock.Anything,
		mock.MatchedBy(func(subject string) bool { return strings.Contains(subject, notification.Title) }),
		notification.Detail,
	).Return(assert.AnError).Times(len(recipients))

	for _, recipient := range recipients {
		sendTask := newFailedSendTask(notification, mailChannel)
		sendTask.Action.Recipient = recipient
		notificationService.forwardNotification(sendTask)
	}

	require.Equal(t, 1, notificationService.queuedTasks())
}

func Test_NotificationService_QueueOverflow_DuplicateTargetReportedOnce(t *testing.T) {
	// Test verifies that when the queue is full, the same forwarding target is reported
	// only once even if it fails multiple times (e.g. because the same rule matches the
	// notification repeatedly). This keeps the user from receiving duplicate failure
	// notifications for the same target.

	notification := models.Notification{
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}

	teamsChannel := models.NotificationChannel{
		Id:          "teams-channel-id",
		ChannelType: models.ChannelTypeTeams,
		ChannelName: "Teams Channel",
		WebhookUrl:  new("https://teams.example.com/webhook"),
	}

	synctest.Test(t, func(t *testing.T) {
		mockNotificationRepo := mocks.NewNotificationRepository(t)
		ruleService := mocks.NewRuleService(t)
		channelService := mocks.NewNotificationChannelService(t)
		teamsService := mocks.NewWebhookService(t)

		notificationService := NewNotificationService(
			mockNotificationRepo,
			ruleService,
			channelService,
			nil,
			nil,
			teamsService,
		).(*notificationService)
		notificationService.queueCapacity = 1
		defer notificationService.cancelForwardRetriesWorker()

		// Queue full: two failures of the same target cannot be queued.
		sendTask := newFailedSendTask(notification, teamsChannel)

		mockNotificationRepo.EXPECT().CreateNotification(
			mock.Anything,
			mock.MatchedBy(func(failureNotification models.Notification) bool {
				return failureNotification.Level == notifications.LevelError &&
					strings.Contains(failureNotification.Detail, teamsChannel.ChannelName) &&
					strings.Contains(failureNotification.Detail, notification.Title)
			}),
		).Return(models.Notification{}, nil).Once()

		// first failure is accepted into the (empty) queue
		notificationService.scheduleRetry(sendTask)
		// second failure of the same target cannot be queued and is reported
		notificationService.scheduleRetry(sendTask)
		// third failure of the same target cannot be queued and must not be reported again
		notificationService.scheduleRetry(sendTask)

		// queue the first task occupies the only slot, so the 2nd and 3rd drop
		require.Len(t, notificationService.queue, 1)

		synctest.Wait()
	})
}

func Test_NotificationService_RetrySucceeds_NoFailureNotification(t *testing.T) {
	// Test verifies the unchanged behavior when the retry queue has capacity: a failed
	// forward is retried, and a successful retry stops the retrying without writing any
	// failure notification.

	notification := models.Notification{
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}

	teamsChannel := models.NotificationChannel{
		Id:          "teams-channel-id",
		ChannelType: models.ChannelTypeTeams,
		ChannelName: "Teams Channel",
		WebhookUrl:  new("https://teams.example.com/webhook"),
	}

	actions := []models.Action{
		{
			Channel: models.ChannelReference{
				ID:   teamsChannel.Id,
				Name: teamsChannel.ChannelName,
				Type: teamsChannel.ChannelType,
			},
		},
	}

	synctest.Test(t, func(t *testing.T) {
		mockNotificationRepo := mocks.NewNotificationRepository(t)
		ruleService := mocks.NewRuleService(t)
		channelService := mocks.NewNotificationChannelService(t)
		teamsService := mocks.NewWebhookService(t)

		// the original notification is stored once; no user facing failure notification is
		// expected, so the mock is limited to exactly this call
		mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(notification, nil).Once()
		ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(actions, nil)

		channelService.EXPECT().GetNotificationChannelByIdAndType(
			mock.Anything,
			teamsChannel.Id,
			teamsChannel.ChannelType,
		).Return(teamsChannel, nil).Times(2) // initial attempt + one retry

		// initial attempt fails, retry succeeds
		teamsService.EXPECT().SendMessage(
			*teamsChannel.WebhookUrl,
			mock.MatchedBy(func(message string) bool { return strings.Contains(message, notification.Title) }),
		).Return(assert.AnError).Once()
		teamsService.EXPECT().SendMessage(
			*teamsChannel.WebhookUrl,
			mock.MatchedBy(func(message string) bool { return strings.Contains(message, notification.Title) }),
		).Return(nil).Once()

		notificationService := NewNotificationService(
			mockNotificationRepo,
			ruleService,
			channelService,
			nil,
			nil,
			teamsService,
		).(*notificationService)
		defer notificationService.cancelForwardRetriesWorker()

		_, err := notificationService.CreateNotification(context.Background(), notification)
		require.NoError(t, err)

		// wait for the retry (one backoff interval) plus some margin
		time.Sleep(baseDelayRetryForwarding * 2)
		synctest.Wait()

		// the retry succeeded and the queue is empty again
		require.Equal(t, 0, notificationService.queuedTasks())
	})
}

func Test_NotificationService_Shutdown_ReportsPendingRetries(t *testing.T) {
	// Test verifies that on shutdown the retries that are still pending are reported as
	// not completed, while targets that were already forwarded successfully are not
	// reported. It also verifies that a repeated shutdown does not write duplicate
	// notifications.

	notification := models.Notification{
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}

	teamsChannel := models.NotificationChannel{
		Id:          "teams-channel-id",
		ChannelType: models.ChannelTypeTeams,
		ChannelName: "Teams Channel",
		WebhookUrl:  new("https://teams.example.com/webhook"),
	}
	mailChannel := models.NotificationChannel{
		Id:          "mail-channel-id",
		ChannelType: models.ChannelTypeMail,
		ChannelName: "Mail Channel",
	}

	actions := []models.Action{
		{ // fails and is still pending when shutdown happens
			Channel: models.ChannelReference{
				ID:   teamsChannel.Id,
				Name: teamsChannel.ChannelName,
				Type: teamsChannel.ChannelType,
			},
		},
		{ // succeeds, so it must not be reported on shutdown
			Channel: models.ChannelReference{
				ID:   mailChannel.Id,
				Name: mailChannel.ChannelName,
				Type: models.ChannelTypeMail,
			},
			Recipient: "success@example.com",
		},
	}

	synctest.Test(t, func(t *testing.T) {
		mockNotificationRepo := mocks.NewNotificationRepository(t)
		ruleService := mocks.NewRuleService(t)
		channelService := mocks.NewNotificationChannelService(t)
		teamsService := mocks.NewWebhookService(t)
		mailService := mocks.NewMailService(t)

		mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(notification, nil).Once()
		ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(actions, nil)

		channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, teamsChannel.Id, teamsChannel.ChannelType).
			Return(teamsChannel, nil).Once()
		channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, mailChannel.Id, mailChannel.ChannelType).
			Return(mailChannel, nil).Once()

		teamsService.EXPECT().SendMessage(
			*teamsChannel.WebhookUrl,
			mock.MatchedBy(func(message string) bool { return strings.Contains(message, notification.Title) }),
		).Return(assert.AnError).Once()
		mailService.EXPECT().SendMail(
			mock.Anything,
			mailChannel,
			"success@example.com",
			mock.MatchedBy(func(subject string) bool { return strings.Contains(subject, notification.Title) }),
			notification.Detail,
		).Return(nil).Once()

		// exactly one user facing failure notification, for the pending teams target, with
		// the original title, the channel name and the "not completed" reason
		mockNotificationRepo.EXPECT().CreateNotification(
			mock.Anything,
			mock.MatchedBy(func(failureNotification models.Notification) bool {
				return failureNotification.Title == `Failed to forward notification "Test Notification"` &&
					strings.Contains(failureNotification.Detail, notification.Title) &&
					strings.Contains(failureNotification.Detail, teamsChannel.ChannelName) &&
					!strings.Contains(failureNotification.Detail, mailChannel.ChannelName) &&
					strings.Contains(failureNotification.Detail, "shut down") &&
					failureNotification.Level == notifications.LevelError
			}),
		).Return(models.Notification{}, nil).Once()

		notificationService := NewNotificationService(
			mockNotificationRepo,
			ruleService,
			channelService,
			mailService,
			nil,
			teamsService,
		).(*notificationService)

		_, err := notificationService.CreateNotification(context.Background(), notification)
		require.NoError(t, err)

		// wait until the failed teams send has been queued for retry
		require.Eventually(t, func() bool {
			return notificationService.queuedTasks() == 1
		}, 2*time.Second, 10*time.Millisecond)

		// shut down and make sure the shutdown cleanup has completed
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		notificationService.Shutdown(shutdownCtx)

		require.Equal(t, 0, notificationService.queuedTasks())

		// repeated shutdown must not report the same targets again
		notificationService.Shutdown(shutdownCtx)

		synctest.Wait()
	})
}

func Test_NotificationService_Shutdown_DoesNotHangOnNotificationFailure(t *testing.T) {
	// Test verifies that shutdown is bounded: even if writing the user facing failure
	// notifications fails or hangs, shutdown returns and the process can exit.

	notification := models.Notification{
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}
	teamsChannel := models.NotificationChannel{
		Id:          "teams-channel-id",
		ChannelType: models.ChannelTypeTeams,
		ChannelName: "Teams Channel",
		WebhookUrl:  new("https://teams.example.com/webhook"),
	}

	tests := map[string]struct {
		failCreateNotification func(ctx context.Context, release <-chan struct{}) error
	}{
		"notification store returns an error": {
			failCreateNotification: func(context.Context, <-chan struct{}) error {
				return assert.AnError
			},
		},
		"notification store hangs until the cleanup budget expires": {
			failCreateNotification: func(ctx context.Context, _ <-chan struct{}) error {
				<-ctx.Done()
				return ctx.Err()
			},
		},
		"notification store ignores the context and blocks": {
			failCreateNotification: func(_ context.Context, release <-chan struct{}) error {
				// deliberately does not observe the context: a store that cannot be cancelled
				// must not be able to block the shutdown. The test releases it at the end.
				<-release
				return assert.AnError
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mockNotificationRepo := mocks.NewNotificationRepository(t)
				ruleService := mocks.NewRuleService(t)
				channelService := mocks.NewNotificationChannelService(t)
				teamsService := mocks.NewWebhookService(t)

				notificationService := NewNotificationService(
					mockNotificationRepo,
					ruleService,
					channelService,
					nil,
					nil,
					teamsService,
				).(*notificationService)

				// queue a failed send task directly, so the test only exercises shutdown
				sendTask := newFailedSendTask(notification, teamsChannel)
				notificationService.scheduleRetry(sendTask)
				require.Equal(t, 1, notificationService.queuedTasks())

				release := make(chan struct{})
				mockNotificationRepo.EXPECT().CreateNotification(
					mock.Anything,
					mock.Anything,
				).RunAndReturn(func(ctx context.Context, _ models.Notification) (models.Notification, error) {
					return models.Notification{}, tt.failCreateNotification(ctx, release)
				})

				shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()

				start := time.Now()
				notificationService.Shutdown(shutdownCtx)
				elapsed := time.Since(start)

				// shutdown must return within the cleanup budget plus grace
				require.LessOrEqual(t, elapsed, shutdownCleanupBudget+shutdownCleanupGrace,
					"shutdown must be bounded, took %s", elapsed)

				// release any blocked notification write, then let the goroutines settle
				close(release)
				synctest.Wait()
			})
		})
	}
}

func newFailedSendTask(notification models.Notification, channel models.NotificationChannel) SendTask {
	return SendTask{
		ctx:          context.Background(),
		Notification: &notification,
		Action: models.Action{
			Channel: models.ChannelReference{
				ID:   channel.Id,
				Name: channel.ChannelName,
				Type: channel.ChannelType,
			},
		},
	}
}
