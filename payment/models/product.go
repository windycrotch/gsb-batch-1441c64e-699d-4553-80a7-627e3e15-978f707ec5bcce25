package models

import (
	"time"
)

type Product struct {
	ID uint64 `json:"id" gorm:"primarykey;autoIncrement"`
	// ProductID carries the product-service identifier. The unique index makes
	// repeated registration converge on one row instead of creating duplicates,
	// which is what allows product_created events to be retried safely.
	ProductID     string `json:"productId" gorm:"column:product_id;uniqueIndex;not null"`
	DodoProductID string `json:"dodoProductId"`
	Price         int64  `json:"price"`
	Currency      string `json:"currency"`

	CreatedAt time.Time `json:"createdAt" gorm:"column:created_at;"`
	UpdatedAt time.Time `json:"updatedAt" gorm:"column:updated_at;"`
}
