//nolint:testpackage // the repository transitions are unexported and are exercised directly.
package messages

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func mustCancel(t *testing.T, repo *Repository, id string) {
	t.Helper()

	require.NoError(t, repo.CancelMessage(testUserID, id))
}

// TestCancelRejectsProcessedMessage pins that cancelling a message the device
// already processed fails and leaves the original state untouched.
func TestCancelRejectsProcessedMessage(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{
		ID:         message.ID,
		State:      ProcessingStateProcessed,
		Recipients: nil,
		States:     nil,
	}))

	err := repo.CancelMessage(testUserID, "msg-1")
	require.ErrorIs(t, err, ErrMessageNotPending)

	got := loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateProcessed, got.State)
}

// TestCancelRejectsFailedMessage pins the same for a message that already failed.
func TestCancelRejectsFailedMessage(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateFailed,
	}))

	require.ErrorIs(t, repo.CancelMessage(testUserID, "msg-1"), ErrMessageNotPending)

	got := loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateFailed, got.State)
}

// TestCancelRejectsUnknownMessage pins that cancelling a missing message is
// reported as not found rather than as "not pending".
func TestCancelRejectsUnknownMessage(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)

	require.ErrorIs(t, repo.CancelMessage(testUserID, "missing"), ErrMessageNotFound)
}

// TestCancelRecordsCancellingHistory pins that a successful cancellation moves
// the message to Cancelling and records that state in the history.
func TestCancelRecordsCancellingHistory(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")
	mustCancel(t, repo, "msg-1")

	got := loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateCancelling, got.State)

	states := loadTestStates(t, repo, message.ID)
	require.Contains(t, stateNames(states), string(ProcessingStateCancelling))
}

// TestReportDoesNotOverwriteCancelling pins the race: a report that arrives
// after the cancel request must not move the message back to Processed or
// overwrite the history or the recipient state.
func TestReportDoesNotOverwriteCancelling(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")
	mustCancel(t, repo, "msg-1")

	pendingState := ProcessingStatePending
	report := &messageModel{
		ID:    message.ID,
		State: ProcessingStateProcessed,
		States: []messageStateModel{
			{State: ProcessingStateProcessed, UpdatedAt: time.Now()},
			{State: ProcessingStateSent, UpdatedAt: time.Now()},
		},
		Recipients: []messageRecipientModel{
			newMessageRecipient("+79990001234", ProcessingStateSent, nil),
		},
	}
	_ = pendingState

	err := repo.UpdateState(report)
	require.ErrorIs(t, err, ErrMessageStateLocked)

	got := loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateCancelling, got.State)

	states := loadTestStates(t, repo, message.ID)
	require.NotContains(t, stateNames(states), string(ProcessingStateProcessed))
	require.NotContains(t, stateNames(states), string(ProcessingStateSent))

	recipients := loadTestRecipients(t, repo, message.ID)
	require.Len(t, recipients, 1)
	// No recipient update was applied, so no row was created for the report.
	require.Equal(t, string(ProcessingStatePending), string(recipients[0].State))
}

// TestReportDoesNotOverwriteCancelled pins the same protection for the terminal
// Cancelled state.
func TestReportDoesNotOverwriteCancelled(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")
	mustCancel(t, repo, "msg-1")
	require.NoError(t, repo.UpdateState(&messageModel{ID: message.ID, State: ProcessingStateCancelled}))

	got := loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateCancelled, got.State)

	err := repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateDelivered,
		States: []messageStateModel{
			{State: ProcessingStateDelivered, UpdatedAt: time.Now()},
		},
		Recipients: []messageRecipientModel{
			newMessageRecipient("+79990001234", ProcessingStateDelivered, nil),
		},
	})
	require.ErrorIs(t, err, ErrMessageStateLocked)

	got = loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateCancelled, got.State)

	states := loadTestStates(t, repo, message.ID)
	require.NotContains(t, stateNames(states), string(ProcessingStateDelivered))

	recipients := loadTestRecipients(t, repo, message.ID)
	require.Equal(t, string(ProcessingStatePending), string(recipients[0].State))
}

// TestConfirmationMovesCancellingToCancelled pins the device confirmation path:
// a Cancelled report while Cancelling is stable and terminal.
func TestConfirmationMovesCancellingToCancelled(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")
	mustCancel(t, repo, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{ID: message.ID, State: ProcessingStateCancelled}))

	got := loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateCancelled, got.State)

	// A repeated confirmation is a no-op, not an error.
	require.NoError(t, repo.UpdateState(&messageModel{ID: message.ID, State: ProcessingStateCancelled}))
	require.Equal(t, ProcessingStateCancelled, loadTestMessage(t, repo, message.ID).State)
}

// TestConfirmationCarryingNonCancelledStatesIsIgnored pins that the payload of a
// confirmation cannot smuggle delivery states back in.
func TestConfirmationCarryingNonCancelledStatesIsIgnored(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")
	mustCancel(t, repo, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateCancelled,
		States: []messageStateModel{
			{State: ProcessingStateSent, UpdatedAt: time.Now()},
		},
		Recipients: []messageRecipientModel{
			newMessageRecipient("+79990001234", ProcessingStateSent, nil),
		},
	}))

	got := loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateCancelled, got.State)

	states := loadTestStates(t, repo, message.ID)
	require.NotContains(t, stateNames(states), string(ProcessingStateSent))

	recipients := loadTestRecipients(t, repo, message.ID)
	require.Equal(t, string(ProcessingStatePending), string(recipients[0].State))
}

// TestNormalReportStillApplies pins that the protections do not regress the
// regular device reporting path.
func TestNormalReportStillApplies(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")

	report := &messageModel{
		ID:    message.ID,
		State: ProcessingStateSent,
		States: []messageStateModel{
			{State: ProcessingStateProcessed, UpdatedAt: time.Now()},
			{State: ProcessingStateSent, UpdatedAt: time.Now()},
		},
		Recipients: []messageRecipientModel{
			newMessageRecipient("+79990001234", ProcessingStateSent, nil),
		},
	}
	require.NoError(t, repo.UpdateState(report))

	got := loadTestMessage(t, repo, message.ID)
	require.Equal(t, ProcessingStateSent, got.State)

	states := loadTestStates(t, repo, message.ID)
	require.Contains(t, stateNames(states), string(ProcessingStateProcessed))
	require.Contains(t, stateNames(states), string(ProcessingStateSent))

	recipients := loadTestRecipients(t, repo, message.ID)
	require.Equal(t, string(ProcessingStateSent), string(recipients[0].State))
}

// TestPendingReportIsStoredAsProcessed pins the compatibility mapping handled by
// the service: a Pending report from the device means "received" (Processed).
// The repository sees the mapped value, so this only asserts the reported value
// is stored unchanged here.
func TestRepositoryStoresReportedStateUnchanged(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{ID: message.ID, State: ProcessingStateProcessed}))
	require.Equal(t, ProcessingStateProcessed, loadTestMessage(t, repo, message.ID).State)
}

// TestCancelAndReportRace pins the locking guarantee: cancels and reports for
// the same message never leave it in a non-cancellation state once a cancel
// succeeded, even when they run concurrently.
func TestCancelAndReportRace(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)

	for i := range 25 {
		extID := fmt.Sprintf("msg-%d", i)
		message := insertTestMessage(t, repo, testDeviceID, extID)

		var wg sync.WaitGroup
		wg.Go(func() {
			_ = repo.CancelMessage(testUserID, extID)
		})
		wg.Go(func() {
			_ = repo.UpdateState(&messageModel{
				ID:    message.ID,
				State: ProcessingStateProcessed,
			})
		})
		wg.Wait()

		got := loadTestMessage(t, repo, message.ID)
		if got.State != ProcessingStateCancelling && got.State != ProcessingStateCancelled {
			// The report may have won the race if it committed before the cancel;
			// in that case the cancel must have been refused, which is consistent.
			require.Equal(t, ProcessingStateProcessed, got.State,
				"state %s is neither a cancellation nor the reported state", got.State)
		}
	}
}

// TestStateHistoryDoesNotGainCancellationFromReport pins that a normal report
// cannot add a cancellation entry to the history.
func TestStateHistoryDoesNotGainCancellationFromReport(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateSent,
		States: []messageStateModel{
			{State: ProcessingStateCancelled, UpdatedAt: time.Now()},
		},
	}))

	states := loadTestStates(t, repo, message.ID)
	require.NotContains(t, stateNames(states), string(ProcessingStateCancelled))
	require.Equal(t, ProcessingStateSent, loadTestMessage(t, repo, message.ID).State)
}

func stateNames(states []messageStateModel) []string {
	names := make([]string, 0, len(states))
	for _, v := range states {
		names = append(names, string(v.State))
	}

	return names
}

var _ = context.Background

// TestCancellingReportOnProcessedIsIgnored pins that a device report claiming
// Cancelling cannot cancel a message the server already processed.
func TestCancellingReportOnProcessedIsIgnored(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateProcessed,
	}))

	require.NoError(t, repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateCancelling,
	}))

	require.Equal(t, ProcessingStateProcessed, loadTestMessage(t, repo, message.ID).State)
}

// TestCancelledReportOnFailedIsRefused pins that a device cannot cancel a
// message that already failed.
func TestCancelledReportOnFailedIsRefused(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateFailed,
	}))

	err := repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateCancelled,
	})
	require.ErrorIs(t, err, ErrMessageStateLocked)

	require.Equal(t, ProcessingStateFailed, loadTestMessage(t, repo, message.ID).State)
}
