package tests

import (
	"context"
	"testing"

	"github.com/rasadov/EcommerceAPI/order/internal"
	"github.com/rasadov/EcommerceAPI/order/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAcceptance_OutOfOrderAndReplayedPaymentCallbacks drives the order
// repository against an in-memory database with hand-crafted, out-of-order and
// replayed payment callbacks (no broker or external service). It proves:
//   - a terminal order can never be overwritten by a late older status;
//   - replaying the same status is acknowledged as a no-op without a write;
//   - a non-terminal order still accepts a legitimate later transition.
func TestAcceptance_OutOfOrderAndReplayedPaymentCallbacks(t *testing.T) {
	db := setupTestDB(t)
	repo, err := internal.NewPostgresRepository(db)
	require.NoError(t, err)
	defer repo.Close()

	ctx := context.Background()
	order := createSampleOrder(7)
	require.NoError(t, repo.PutOrder(ctx, order))
	orderID := uint64(order.ID)

	// 1. A pending callback arrives first.
	outcome, err := repo.UpdateOrderPaymentStatus(ctx, orderID, "pending")
	require.NoError(t, err)
	assert.Equal(t, internal.PaymentStatusUpdated, outcome)

	// 2. A "failed" callback lands while the order is still non-terminal, so the
	//    legitimate transition applies and the order becomes terminal.
	outcome, err = repo.UpdateOrderPaymentStatus(ctx, orderID, "failed")
	require.NoError(t, err)
	assert.Equal(t, internal.PaymentStatusUpdated, outcome)

	// 3. Out-of-order: an older "pending" result shows up after the order already
	//    failed. Because failed is terminal, the stale status is rejected.
	outcome, err = repo.UpdateOrderPaymentStatus(ctx, orderID, "pending")
	require.NoError(t, err)
	assert.Equal(t, internal.PaymentStatusRejected, outcome)

	// 4. Replay the same terminal status: idempotent no-op, still a success.
	outcome, err = repo.UpdateOrderPaymentStatus(ctx, orderID, "failed")
	require.NoError(t, err)
	assert.Equal(t, internal.PaymentStatusNoop, outcome)

	// 5. A conflicting terminal status ("Success" from a duplicated payment
	//    attempt) must also be rejected.
	outcome, err = repo.UpdateOrderPaymentStatus(ctx, orderID, "Success")
	require.NoError(t, err)
	assert.Equal(t, internal.PaymentStatusRejected, outcome)

	var saved models.Order
	require.NoError(t, db.First(&saved, order.ID).Error)
	assert.Equal(t, "failed", saved.PaymentStatus,
		"terminal status must survive stale and replayed callbacks")
}
