package internal

import (
	"context"
	"errors"

	psync "github.com/rasadov/EcommerceAPI/payment/sync"
	"gorm.io/gorm"
)

// ProductSyncAdapter exposes the retry-safe product operations required by the
// event-sync processor. Every method is safe to invoke more than once for the
// same event because local state is checked before calling the external
// provider and local writes are upserts.
type ProductSyncAdapter struct {
	service Service
	repo    Repository
}

// NewProductSyncAdapter wires the payment service and repository into the
// processor's ProductSyncService port.
func NewProductSyncAdapter(service Service, repo Repository) *ProductSyncAdapter {
	return &ProductSyncAdapter{service: service, repo: repo}
}

var _ psync.ProductSyncService = (*ProductSyncAdapter)(nil)

// RegisterProduct is a no-op when the product has already been synchronised,
// which is what makes a redelivered product_created event converge on a single
// provider object and a single local row.
func (a *ProductSyncAdapter) RegisterProduct(ctx context.Context, name string, priceCents int64, productID string) error {
	existing, err := a.repo.GetProductByProductID(ctx, productID)
	if err == nil && existing != nil {
		// A previous attempt already created the provider object and the local
		// record; re-calling the provider would be a duplicate.
		return nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	// customerId is intentionally empty for catalog products.
	return a.service.RegisterProduct(ctx, name, priceCents, "", productID)
}

func (a *ProductSyncAdapter) UpdateProduct(ctx context.Context, productID, name string, priceCents int64) error {
	if _, err := a.repo.GetProductByProductID(ctx, productID); err != nil {
		// If the create event was never processed, an update cannot be applied;
		// returning an error keeps the message unacknowledged so it retries and
		// can be investigated rather than silently diverging.
		return err
	}
	return a.service.UpdateProduct(ctx, productID, name, priceCents)
}

// DeleteProduct routes through the service, which archives the provider object
// and removes the local row. A missing local row is tolerated because a
// redelivered delete must remain idempotent.
func (a *ProductSyncAdapter) DeleteProduct(ctx context.Context, productID string) error {
	if _, err := a.repo.GetProductByProductID(ctx, productID); errors.Is(err, gorm.ErrRecordNotFound) {
		// Local row already gone; treat the redelivered delete as success rather
		// than failing the message forever.
		return nil
	} else if err != nil {
		return err
	}
	return a.service.DeleteProduct(ctx, productID)
}
