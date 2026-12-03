// SPDX-FileCopyrightText: 2024 Greenbone AG <https://greenbone.net>
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package notificationservice

import (
	"context"
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/greenbone/opensight-golang-libraries/pkg/logs"
	"github.com/greenbone/opensight-golang-libraries/pkg/notifications"
	"github.com/greenbone/opensight-golang-libraries/pkg/query"
	"github.com/greenbone/opensight-notification-service/pkg/models"
)

const (
	maxRetries                   = 10
	baseDelayRetryRuleProcessing = 10 * time.Second
	baseDelayRetryForwarding     = time.Minute
	retryPollInterval            = 5 * time.Second // interval to check for pending send tasks
	// maxRetainedFailedSends is the capacity of the in-memory retry queue. Failed send tasks
	// are retained here until their next execution time is due. The queue is bounded to
	// avoid unbounded memory usage. If it is full, no further task can be retained and the
	// affected forwarding target is reported to the user instead.
	maxRetainedFailedSends = 400

	// shutdownCleanupBudget bounds the total time spent writing user facing failure
	// notifications when the service shuts down. Shutdown must not block indefinitely,
	// e.g. if the database is not reachable anymore.
	shutdownCleanupBudget = 5 * time.Second
	// shutdownCleanupGrace is the additional time Shutdown waits for the cleanup to finish
	// after the cleanup budget is used up. It guarantees that Shutdown returns even if a
	// notification write hangs.
	shutdownCleanupGrace = time.Second
)

// failureReason describes why a forwarding target could not be retried anymore.
type failureReason int

const (
	failureReasonMaxRetries failureReason = iota
	failureReasonQueueFull
	failureReasonShutdown
)

// enqueueResult describes whether a send task could be added to the retry queue.
type enqueueResult int

const (
	enqueueAccepted enqueueResult = iota
	enqueueQueueFull
	enqueueQueueClosed
)

// multipleNewlinesRegex matches 2 or more consecutive newlines
var multipleNewlinesRegex = regexp.MustCompile(`\n{2,}`)

type NotificationService interface {
	ListNotifications(
		ctx context.Context,
		resultSelector query.ResultSelector,
	) (notifications []models.Notification, totalResult uint64, err error)
	CreateNotification(
		ctx context.Context,
		notificationIn models.Notification,
	) (notification models.Notification, err error)
	// Shutdown stops accepting new forwarding retries and reports the retries that are
	// still pending as not completed. It is safe to call Shutdown multiple times and it is
	// bounded in time, so that the process can always exit.
	Shutdown(ctx context.Context)
}

type NotificationRepository interface {
	ListNotifications(
		ctx context.Context,
		resultSelector query.ResultSelector,
	) (notifications []models.Notification, totalResult uint64, err error)
	CreateNotification(ctx context.Context, notification models.Notification) (models.Notification, error)
}

type RuleService interface {
	ProcessRules(ctx context.Context, notification models.Notification) ([]models.Action, error)
}

type NotificationChannelService interface {
	GetNotificationChannelByIdAndType(
		ctx context.Context,
		id string,
		channelType models.ChannelType,
	) (models.NotificationChannel, error)
}

type WebhookService interface {
	SendMessage(webhookUrl string, message string) error
}

type MailService interface {
	SendMail(
		ctx context.Context,
		channel models.NotificationChannel,
		recipient string,
		subject string,
		htmlBody string,
	) error
}

type SendTask struct {
	ctx           context.Context
	Notification  *models.Notification // avoid copies, as object can be quite large
	Action        models.Action
	attempt       int
	nextExecution time.Time
}

// targetKey identifies a forwarding target for the purpose of reporting failed forwards.
// A target is the channel together with the recipient, so that e.g. multiple recipients of
// a mail channel are treated as separate targets. The identity of the original notification
// is included as well, so that failures of different notifications to the same channel are
// reported separately.
func targetKey(notification *models.Notification, action models.Action) string {
	return strings.Join([]string{
		notification.Origin,
		notification.Timestamp,
		notification.Title,
		string(action.Channel.Type),
		action.Channel.ID,
		action.Recipient,
	}, "\x00")
}

type notificationService struct {
	store             NotificationRepository
	ruleService       RuleService
	channelService    NotificationChannelService
	mailService       MailService
	mattermostService WebhookService
	teamsService      WebhookService

	// queueMutex guards the retry queue and its closed flag. The queue is only accessed
	// through the helpers below, which makes its capacity and the drop behavior
	// deterministic and observable.
	queueMutex  sync.Mutex
	queue       []*SendTask
	queueClosed bool
	// queueCapacity is the maximum number of failed send tasks retained for retrying.
	// It defaults to maxRetainedFailedSends and is only varied in tests.
	queueCapacity int

	// workerDone is closed by the retries worker when it stops. Shutdown uses it to wait
	// (bounded) for the worker goroutine to end.
	workerDone chan struct{}

	// cancelForwardRetriesWorker stops the forward retries worker without performing the
	// shutdown cleanup. It is used by tests to avoid goroutine leaks.
	cancelForwardRetriesWorker context.CancelFunc

	// reportedTargets tracks forwarding targets for which a user facing failure notification
	// has already been written. This ensures that the same target is not reported twice,
	// e.g. when a queue overflow and a shutdown cleanup affect the same target.
	reportedMutex   sync.Mutex
	reportedTargets map[string]struct{}

	// shutdownOnce guards the shutdown against being executed more than once.
	shutdownOnce sync.Once
}

func NewNotificationService(
	store NotificationRepository,
	ruleService RuleService,
	channelService NotificationChannelService,
	mailService MailService,
	mattermostService WebhookService,
	teamsService WebhookService,
) NotificationService {

	service := &notificationService{
		store:             store,
		ruleService:       ruleService,
		channelService:    channelService,
		mailService:       mailService,
		mattermostService: mattermostService,
		teamsService:      teamsService,
		queue:             make([]*SendTask, 0, maxRetainedFailedSends),
		queueCapacity:     maxRetainedFailedSends,
		workerDone:        make(chan struct{}),
		reportedTargets:   make(map[string]struct{}),
	}

	contextForwardRetriesWorker, cancel := context.WithCancel(context.Background())
	service.cancelForwardRetriesWorker = cancel
	go service.forwardRetriesWorker(contextForwardRetriesWorker)

	return service
}

func (s *notificationService) ListNotifications(
	ctx context.Context,
	resultSelector query.ResultSelector,
) (notifications []models.Notification, totalResult uint64, err error) {
	return s.store.ListNotifications(ctx, resultSelector)
}

func (s *notificationService) CreateNotification(
	ctx context.Context,
	notificationIn models.Notification,
) (models.Notification, error) {

	notification, err := s.store.CreateNotification(ctx, notificationIn)
	if err != nil {
		return models.Notification{}, fmt.Errorf("failed to store notification: %w", err)
	}

	// only process rules after notification was successfully stored, this avoids forwarding
	// the notification multiple times if the client retries creating notification
	go func() {
		ctxForward := context.WithoutCancel(ctx)
		attempt := 0
		for {
			err := s.processRules(ctxForward, notificationIn)
			if err == nil {
				break
			}
			logs.Ctx(ctxForward).Err(err).Int("attempt", attempt).Msg("failed to process rules")
			if attempt >= maxRetries {
				logs.Ctx(ctxForward).Error().Err(err).Int("attempt", attempt+1).Msg("Skip processing of rules after maximum of retries")

				_, err := s.store.CreateNotification(ctxForward, models.Notification{
					Origin: "Communication service",
					// OriginClass unset, no rules will be applied to this, so the value is not utilized
					Timestamp: time.Now().Format(time.RFC3339Nano),
					Title:     fmt.Sprintf("Failed to forward notification %q", notification.Title),
					Detail: fmt.Sprintf("Could not evaluate alert rules for notification %q from %s after %d retries. No more retries will be attempted for this notification, however you can see the notification in this view. Please check the service logs and contact support if the issue persists.",
						notification.Title, notification.Timestamp, maxRetries),
					Level: notifications.LevelError,
				})
				if err != nil { // we are out of options here, so just log
					logs.Ctx(ctxForward).Err(err).Msg("failed to create user facing notification for dropped message")
				}
				break
			}
			time.Sleep(exponentialBackoff(baseDelayRetryRuleProcessing, attempt))
			attempt++
		}
	}()

	return notification, nil
}

func (s *notificationService) processRules(ctx context.Context, notification models.Notification) error {
	actions, err := s.ruleService.ProcessRules(ctx, notification)
	if err != nil {
		return fmt.Errorf("failed to process rules: %w", err)
	}

	for _, action := range actions {
		sendTask := SendTask{
			ctx:          context.WithoutCancel(ctx),
			Notification: &notification,
			Action:       action,
		}
		s.forwardNotification(sendTask)
	}

	return nil
}

// forwardNotification sends the notification according to the action.
// If sending fails, it is scheduled for retry with exponential backoff.
func (s *notificationService) forwardNotification(sendTask SendTask) {
	ctx := sendTask.ctx
	notification := *sendTask.Notification
	action := sendTask.Action

	subject := createSubject(notification)
	body := notification.Detail

	channel, err := s.channelService.GetNotificationChannelByIdAndType(ctx, action.Channel.ID, action.Channel.Type)
	if err != nil {
		logs.Ctx(ctx).Err(err).Int("attempt", sendTask.attempt).Msg("failed to get channel for forwarding notification")
		s.scheduleRetry(sendTask)
		return
	}
	// The channel name from the rule is derived data and may be missing (e.g. for rules
	// created before the channel was renamed). Populate it from the channel, so that user
	// facing failure notifications can always locate the channel by its name.
	if action.Channel.Name == "" {
		sendTask.Action.Channel.Name = channel.ChannelName
	}

	switch channelType := action.Channel.Type; channelType {
	case models.ChannelTypeMail:
		err := s.mailService.SendMail(ctx, channel, action.Recipient, subject, body)
		if err != nil {
			logs.Ctx(ctx).Err(err).Int("attempt", sendTask.attempt).Msg("failed to send mail")
			s.scheduleRetry(sendTask)
		}
	case models.ChannelTypeTeams:
		err := s.teamsService.SendMessage(*channel.WebhookUrl, convertToMarkDownMessage(subject, body))
		if err != nil {
			logs.Ctx(ctx).Err(err).Int("attempt", sendTask.attempt).Msg("failed to send teams message")
			s.scheduleRetry(sendTask)
		}

	case models.ChannelTypeMattermost:
		err := s.mattermostService.SendMessage(*channel.WebhookUrl, convertToMarkDownMessage(subject, body))
		if err != nil {
			logs.Ctx(ctx).Err(err).Int("attempt", sendTask.attempt).Msg("failed to send mattermost message")
			s.scheduleRetry(sendTask)
		}

	default:
		logs.Ctx(ctx).Error().Msgf("invalid channel type: %s, allowed are %v", channelType, models.AllowedChannels)
	}
}

// scheduleRetry calculates the next execution time using exponential backoff and queues the task for retry.
// If the maximum number of retries has been reached or the task cannot be queued (because
// the service is shutting down or the retry queue is full), the message will be dropped and
// the affected forwarding target is reported to the user.
func (s *notificationService) scheduleRetry(sendTask SendTask) {
	if sendTask.attempt >= maxRetries {
		logs.Ctx(sendTask.ctx).Error().
			Str("channel", sendTask.Action.Channel.ID).
			Str("channelName", sendTask.Action.Channel.Name).
			Str("channelType", string(sendTask.Action.Channel.Type)).
			Int("retries", sendTask.attempt).
			Msg("Dropping message after maximum of retries")

		s.reportFailedForward(sendTask, failureReasonMaxRetries)
		return
	}

	sendTask.nextExecution = time.Now().Add(exponentialBackoff(baseDelayRetryForwarding, sendTask.attempt))
	sendTask.attempt++

	switch result := s.enqueue(sendTask); result {
	case enqueueAccepted:
		return
	case enqueueQueueClosed:
		// The service is shutting down and does not accept new retries anymore. The attempt
		// is not completed and will not be retried, so report it. The retries that were still
		// queued are reported by the shutdown cleanup.
		logs.Ctx(sendTask.ctx).Warn().
			Str("channel", sendTask.Action.Channel.ID).
			Str("channelName", sendTask.Action.Channel.Name).
			Str("channelType", string(sendTask.Action.Channel.Type)).
			Msg("Not scheduling retry, service is shutting down")

		s.reportFailedForward(sendTask, failureReasonShutdown)
	case enqueueQueueFull:
		logs.Ctx(sendTask.ctx).Error().
			Str("channel", sendTask.Action.Channel.ID).
			Str("channelName", sendTask.Action.Channel.Name).
			Str("channelType", string(sendTask.Action.Channel.Type)).
			Msg("Dropping message, retry queue is full")

		s.reportFailedForward(sendTask, failureReasonQueueFull)
	}
}

// enqueue adds the task to the retry queue if there is capacity left and the service is not
// shutting down.
func (s *notificationService) enqueue(sendTask SendTask) enqueueResult {
	s.queueMutex.Lock()
	defer s.queueMutex.Unlock()

	if s.queueClosed {
		return enqueueQueueClosed
	}
	if len(s.queue) >= s.queueCapacity {
		return enqueueQueueFull
	}

	s.queue = append(s.queue, &sendTask)
	return enqueueAccepted
}

// takeDueTasks removes and returns all queued tasks whose next execution time has been
// reached.
func (s *notificationService) takeDueTasks(now time.Time) []*SendTask {
	s.queueMutex.Lock()
	defer s.queueMutex.Unlock()

	var due []*SendTask
	newLen := 0
	for _, sendTask := range s.queue {
		if now.Before(sendTask.nextExecution) {
			s.queue[newLen] = sendTask
			newLen++
			continue
		}
		due = append(due, sendTask)
	}
	// release references to the removed tasks so they can be garbage collected
	for i := newLen; i < len(s.queue); i++ {
		s.queue[i] = nil
	}
	s.queue = s.queue[:newLen]
	return due
}

// queuedTasks returns the current number of queued retry tasks. It is only used in tests.
func (s *notificationService) queuedTasks() int {
	s.queueMutex.Lock()
	defer s.queueMutex.Unlock()
	return len(s.queue)
}

// reportFailedForward writes exactly one user facing failure notification for the
// forwarding target of the given send task. If a failure notification has already been
// written for that target, the call is a no-op. This makes reporting idempotent even if
// the same target is affected multiple times, e.g. by a queue overflow and the shutdown
// cleanup.
func (s *notificationService) reportFailedForward(sendTask SendTask, reason failureReason) {
	key := targetKey(sendTask.Notification, sendTask.Action)
	if !s.markTargetReported(key) {
		return // already reported
	}

	notification, err := s.createFailureNotification(sendTask, reason)
	if err != nil {
		// we are out of options here, so just log
		logs.Ctx(sendTask.ctx).Err(err).
			Str("channel", sendTask.Action.Channel.ID).
			Str("channelName", sendTask.Action.Channel.Name).
			Msg("failed to create user facing notification for dropped message")
		// The target was not successfully reported; allow a later attempt to report it again.
		s.unmarkTargetReported(key)
		return
	}

	logs.Ctx(sendTask.ctx).Debug().
		Str("channel", sendTask.Action.Channel.ID).
		Str("channelName", sendTask.Action.Channel.Name).
		Str("notificationId", notification.Id).
		Msg("Created user facing notification for failed forward")
}

func (s *notificationService) createFailureNotification(
	sendTask SendTask,
	reason failureReason,
) (models.Notification, error) {
	// The channel name is used to locate the channel in the user facing message. If it is
	// not available (e.g. because the channel could not be resolved), fall back to the
	// channel ID so that the message still references the affected channel.
	channelName := sendTask.Action.Channel.Name
	if channelName == "" {
		channelName = fmt.Sprintf("%s (%s)", sendTask.Action.Channel.ID, sendTask.Action.Channel.Type)
	}

	var detail string
	switch reason {
	case failureReasonMaxRetries:
		detail = fmt.Sprintf("Notification %q from %s could not be forwarded to channel %s after %d retries. No more retries will be attempted for this notification, however you can see the notification in this view. Please check the channel configuration and availability if the issue persists.",
			sendTask.Notification.Title, sendTask.Notification.Timestamp, channelName, sendTask.attempt)
	case failureReasonQueueFull:
		detail = fmt.Sprintf("Notification %q from %s could not be forwarded to channel %s because the retry queue is full. The forward attempt is not completed and it will not be retried automatically. Please check the channel configuration and availability and consider reducing the amount of notifications matching the rules.",
			sendTask.Notification.Title, sendTask.Notification.Timestamp, channelName)
	case failureReasonShutdown:
		detail = fmt.Sprintf("Notification %q from %s could not be forwarded to channel %s because the notification service was shut down before the retry was completed. The forward attempt is not completed and it will not be retried automatically. Please check the channel configuration and availability if the issue persists.",
			sendTask.Notification.Title, sendTask.Notification.Timestamp, channelName)
	default:
		return models.Notification{}, fmt.Errorf("unknown failure reason: %d", reason)
	}

	return s.store.CreateNotification(sendTask.ctx, models.Notification{
		Origin: "Communication service",
		// OriginClass unset, no rules will be applied to this, so the value is not utilized
		Timestamp: time.Now().Format(time.RFC3339Nano),
		Title:     fmt.Sprintf("Failed to forward notification %q", sendTask.Notification.Title),
		Detail:    detail,
		Level:     notifications.LevelError,
	})
}

// markTargetReported marks the forwarding target as reported and returns true if it was
// not reported before.
func (s *notificationService) markTargetReported(key string) bool {
	s.reportedMutex.Lock()
	defer s.reportedMutex.Unlock()

	if _, exists := s.reportedTargets[key]; exists {
		return false
	}
	s.reportedTargets[key] = struct{}{}
	return true
}

func (s *notificationService) unmarkTargetReported(key string) {
	s.reportedMutex.Lock()
	defer s.reportedMutex.Unlock()
	delete(s.reportedTargets, key)
}

// exponentialBackoff calculates the backoff, retry count is 0-indexed.
func exponentialBackoff(baseDelay time.Duration, retryCount int) time.Duration {
	backoff := baseDelay * (1 << retryCount)                                 // Exponential backoff: baseDelay * 2^retryCount
	jitter := time.Duration(float64(backoff) * 0.2 * (0.5 - rand.Float64())) // Add jitter: +/-10% of the backoff
	return backoff + jitter
}

// forwardRetriesWorker continuously listens for failed send tasks and retries them when their next execution time has come.
// Send attempts are only done periodically to save cpu load.
func (s *notificationService) forwardRetriesWorker(ctx context.Context) {
	defer close(s.workerDone)

	tick := time.NewTicker(retryPollInterval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			// The pending queue is handled by Shutdown. The worker just stops here.
			return
		case now := <-tick.C:
			for _, sendTask := range s.takeDueTasks(now) {
				s.forwardNotification(*sendTask)
			}
		}
	}
}

// Shutdown stops accepting new forwarding retries and reports all send tasks that are
// still pending as not completed. Tasks that were already forwarded successfully are not
// affected, as successful sends are never scheduled for retry.
//
// It is safe to call Shutdown multiple times; the cleanup only runs once. Shutdown is
// bounded in time and does not block on failures when writing the user facing
// notifications, so that the process can always exit.
func (s *notificationService) Shutdown(ctx context.Context) {
	s.shutdownOnce.Do(func() {
		logs.Ctx(ctx).Info().Msg("Shutting down notification service, stopping forwarding retries")

		// Stop accepting new retries and take over the pending queue atomically. This
		// guarantees that no retry is enqueued after the queue was closed and that no queued
		// task is missed by the cleanup.
		s.queueMutex.Lock()
		s.queueClosed = true
		pendingSendTasks := s.queue
		s.queue = nil
		s.queueMutex.Unlock()

		// Stop the retries worker. It does not touch the queue on its own anymore.
		s.cancelForwardRetriesWorker()

		// Report the pending tasks as not completed in a separate goroutine, so that even a
		// notification store that does not honor the context cannot block the shutdown. The
		// wait below is bounded by the cleanup budget plus a grace period.
		cleanupDone := make(chan struct{})
		go func() {
			defer close(cleanupDone)
			s.reportPendingSendTasksOnShutdown(pendingSendTasks)
		}()

		timeout := time.NewTimer(shutdownCleanupBudget + shutdownCleanupGrace)
		defer timeout.Stop()

		select {
		case <-cleanupDone:
		case <-ctx.Done():
			logs.Ctx(ctx).Warn().Err(ctx.Err()).Msg("Shutdown context ended before retry cleanup finished")
		case <-timeout.C:
			logs.Ctx(ctx).Error().Msg("Shutdown cleanup timed out, remaining failed forwards are logged only")
		}

		// Wait (bounded) for the worker goroutine to end before returning. The worker only
		// stops, so this is expected to be fast.
		workerTimeout := time.NewTimer(shutdownCleanupGrace)
		defer workerTimeout.Stop()
		select {
		case <-s.workerDone:
		case <-workerTimeout.C:
			logs.Ctx(ctx).Warn().Msg("Forward retries worker did not stop within the shutdown grace period")
		}
	})
}

// reportPendingSendTasksOnShutdown reports all send tasks that were still queued when the
// service started to shut down.
func (s *notificationService) reportPendingSendTasksOnShutdown(pendingSendTasks []*SendTask) {
	if len(pendingSendTasks) == 0 {
		return
	}

	// Bound the total time spent writing failure notifications. If the budget is used up,
	// the remaining tasks are only logged, so that shutdown cannot be blocked indefinitely.
	cleanupCtx, cancel := context.WithTimeout(context.Background(), shutdownCleanupBudget)
	defer cancel()

	for _, sendTask := range pendingSendTasks {
		if cleanupCtx.Err() != nil {
			logs.Ctx(sendTask.ctx).Error().
				Str("channel", sendTask.Action.Channel.ID).
				Str("channelName", sendTask.Action.Channel.Name).
				Str("channelType", string(sendTask.Action.Channel.Type)).
				Msg("Shutdown cleanup budget exhausted, failed to create user facing notification for pending message")
			continue
		}

		// use the bounded cleanup context so that a hanging write is bounded by the budget
		sendTask.ctx = cleanupCtx
		s.reportFailedForward(*sendTask, failureReasonShutdown)
		// reportFailedForward logs errors itself, so the cleanup continues in any case
	}
}

func createSubject(notification models.Notification) string {
	var icon string
	switch notification.Level {
	case notifications.LevelUrgent, notifications.LevelError:
		icon = "🔴"
	case notifications.LevelWarning:
		icon = "🟡"
	case notifications.LevelInfo:
		icon = "🔵"
	}

	subject := fmt.Sprintf("%s [%s]", notification.Title, notification.Origin)
	if icon != "" {
		subject = fmt.Sprintf("%s %s", icon, subject)
	}

	return subject
}

// convertToMarkDownMessage formats subject and body into valid markdown
// which is displayed well for both mattermost and teams
func convertToMarkDownMessage(subject, body string) string {
	const escapedNewlinePlaceholder = "\x00ESCAPED_NEWLINE\x00"
	const consecutiveNewlinesPlaceholder = "\x00CONSECUTIVE_NEWLINES\x00"

	// Temporarily replace escaped newlines (\\n) with a placeholder
	body = strings.ReplaceAll(body, `\\n`, escapedNewlinePlaceholder)
	// Convert unescaped literal \n strings to actual newlines
	body = strings.ReplaceAll(body, `\n`, "\n")
	// Protect all sequences of 2+ consecutive newlines by replacing each with a placeholder
	body = multipleNewlinesRegex.ReplaceAllStringFunc(body, func(match string) string {
		return strings.Repeat(consecutiveNewlinesPlaceholder, len(match))
	})
	// Now all remaining single newlines become double newlines
	body = strings.ReplaceAll(body, "\n", "\n\n")
	// Restore consecutive newlines (each placeholder back to a newline)
	body = strings.ReplaceAll(body, consecutiveNewlinesPlaceholder, "\n")
	// Restore escaped newlines as literal \n text
	body = strings.ReplaceAll(body, escapedNewlinePlaceholder, `\n`)

	markdownMessage := fmt.Sprintf("**%s**\n\n%s", subject, body)

	return markdownMessage
}
