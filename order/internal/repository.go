package internal

import (
	"context"
	"errors"
	"log"

	"github.com/rasadov/EcommerceAPI/order/models"
	"gorm.io/gorm"
)

// Outcome of applying a payment status update against the current order state.
type PaymentStatusOutcome int

const (
	// PaymentStatusUpdated: the order was in a non-terminal state and its
	// payment_status was changed to the incoming value.
	PaymentStatusUpdated PaymentStatusOutcome = iota
	// PaymentStatusNoop: the order already carried exactly this status; nothing
	// was written.
	PaymentStatusNoop
	// PaymentStatusRejected: the order is already terminal; the late or
	// replayed status was not allowed to overwrite it.
	PaymentStatusRejected
	// PaymentStatusOrderMissing: no order with the given ID exists.
	PaymentStatusOrderMissing
)

// ErrOrderNotFound is returned when an update targets a non-existent order.
var ErrOrderNotFound = errors.New("order not found")

type Repository interface {
	Close()
	PutOrder(ctx context.Context, order *models.Order) error
	GetOrdersForAccount(ctx context.Context, accountId uint64) ([]*models.Order, error)
	// UpdateOrderPaymentStatus applies the payment state machine atomically:
	// terminal orders are never overwritten and repeating the same status does
	// not perform a write.
	UpdateOrderPaymentStatus(ctx context.Context, orderId uint64, status string) (PaymentStatusOutcome, error)
}

type postgresRepository struct {
	db *gorm.DB
}

func NewPostgresRepository(db *gorm.DB) (Repository, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}

	err = sqlDB.Ping()
	if err != nil {
		return nil, err
	}

	err = db.AutoMigrate(&models.Order{}, &models.ProductsInfo{})
	if err != nil {
		return nil, err
	}

	return &postgresRepository{db}, nil
}

func (repository *postgresRepository) Close() {
	sqlDB, err := repository.db.DB()
	if err == nil {
		err = sqlDB.Close()
		if err != nil {
			log.Println("Error closing postgres repository")
			log.Println(err)
		}
	}
}

func (repository *postgresRepository) PutOrder(ctx context.Context, order *models.Order) error {
	tx := repository.db.WithContext(ctx).Begin()

	err := tx.WithContext(ctx).Create(&order).Error
	if err != nil {
		tx.Rollback()
		return err
	}

	for _, product := range order.Products {
		orderedProduct := models.ProductsInfo{
			OrderID:   order.ID,
			ProductID: product.ID,
			Quantity:  int(product.Quantity),
		}
		err = tx.Create(&orderedProduct).Error
		if err != nil {
			tx.Rollback()
			return err
		}
	}
	if err = tx.Commit().Error; err != nil {
		return err
	}

	return nil
}

func (repository *postgresRepository) GetOrdersForAccount(ctx context.Context, accountId uint64) ([]*models.Order, error) {
	var orders []*models.Order
	err := repository.db.WithContext(ctx).
		Table("orders o").
		Select("o.id, o.created_at, o.account_id, o.total_price::money::numeric::float8, op.product_id, op.quantity").
		Joins("JOIN order_products op on o.id = op.order_id").
		Where("o.account_id = ?", accountId).
		Order("o.id").
		Scan(&orders).Error

	if err != nil {
		return nil, err
	}
	return orders, nil
}

// UpdateOrderPaymentStatus enforces the payment state machine with a single
// conditional statement so concurrent callbacks cannot interleave a read and a
// write:
//
//   - payment_status = ?        -> the new value
//   - payment_status <> ?       -> skip when the same status is replayed (noop)
//   - payment_status NOT IN (...) -> skip when the order is already terminal
//
// The terminal set is expanded with COALESCE-style emptiness handling by simply
// excluding the known terminal values; an empty/NULL payment_status always
// accepts an update.
func (repository *postgresRepository) UpdateOrderPaymentStatus(
	ctx context.Context,
	orderId uint64,
	status string,
) (PaymentStatusOutcome, error) {
	terminal := terminalStatusValues()

	result := repository.db.WithContext(ctx).
		Model(&models.Order{}).
		Where("id = ?", orderId).
		Where("COALESCE(payment_status, '') <> ?", status).
		Where("COALESCE(payment_status, '') NOT IN ?", terminal).
		Update("payment_status", status)

	if result.Error != nil {
		return 0, result.Error
	}

	if result.RowsAffected > 0 {
		return PaymentStatusUpdated, nil
	}

	// No row changed: distinguish a missing order, a noop replay and a
	// rejected terminal overwrite.
	var current string
	err := repository.db.WithContext(ctx).
		Model(&models.Order{}).
		Select("payment_status").
		Where("id = ?", orderId).
		Take(&current).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return PaymentStatusOrderMissing, ErrOrderNotFound
	}
	if err != nil {
		return 0, err
	}

	if current == status {
		return PaymentStatusNoop, nil
	}
	return PaymentStatusRejected, nil
}

// terminalStatusValues returns the concrete status strings that must never be
// overwritten, sourced from the domain model so the rule lives in one place.
func terminalStatusValues() []string {
	return []string{
		string(models.PaymentPaid),
		string(models.PaymentSuccess),
		string(models.PaymentFailed),
		string(models.PaymentFailure),
		string(models.PaymentRefunded),
	}
}
