package persistence

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"order-service/internal/domain/order"
	apperr "order-service/internal/shared/errors"
)

type OrderRepository struct {
	db *gorm.DB
}

func NewOrderRepository(db *gorm.DB) order.OrderRepository {
	return &OrderRepository{db: db}
}

func (r *OrderRepository) WithTx(tx *gorm.DB) order.OrderRepository {
	return &OrderRepository{db: tx}
}

func (r *OrderRepository) Create(ctx context.Context, o *order.Order) error {
	return r.db.WithContext(ctx).Create(o).Error
}

func (r *OrderRepository) Update(ctx context.Context, o *order.Order) error {
	return r.db.WithContext(ctx).Omit(clause.Associations).Save(o).Error
}

func (r *OrderRepository) Transition(ctx context.Context, o *order.Order, from order.OrderStatus) error {
	res := r.db.WithContext(ctx).Model(&order.Order{}).
		Where("id = ? AND status = ?", o.ID, from).
		Updates(map[string]any{
			"status":       o.Status,
			"confirmed_at": o.ConfirmedAt,
			"ready_at":     o.ReadyAt,
			"completed_at": o.CompletedAt,
			"cancelled_at": o.CancelledAt,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return order.ErrStatusChanged
	}

	return nil
}

func (r *OrderRepository) SetPaymentID(ctx context.Context, id uuid.UUID, paymentID string) error {
	res := r.db.WithContext(ctx).Model(&order.Order{}).
		Where("id = ? AND status = ?", id, order.StatusPending).
		Update("payment_id", paymentID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return order.ErrStatusChanged
	}

	return nil
}

func (r *OrderRepository) CancelUnpaid(ctx context.Context, placedBefore time.Time) ([]uuid.UUID, error) {
	var ids []uuid.UUID

	err := r.db.WithContext(ctx).Raw(`
		UPDATE orders SET status = ?, cancelled_at = ?
		WHERE status = ? AND payment_id IS NULL AND placed_at < ?
		RETURNING id`,
		order.StatusCancelled, time.Now().UTC(), order.StatusPending, placedBefore,
	).Scan(&ids).Error

	return ids, err
}

func (r *OrderRepository) FindByID(ctx context.Context, id uuid.UUID) (*order.Order, error) {
	var o order.Order

	err := r.db.WithContext(ctx).Preload("Items").First(&o, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperr.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return &o, nil
}

func (r *OrderRepository) FindByIDAndCustomer(
	ctx context.Context,
	id, customerID uuid.UUID,
) (*order.Order, error) {
	var o order.Order

	err := r.db.WithContext(ctx).Preload("Items").
		First(&o, "id = ? AND customer_id = ?", id, customerID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperr.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return &o, nil
}

func (r *OrderRepository) FindByIDAndRestaurantOwner(
	ctx context.Context,
	id, ownerID uuid.UUID,
) (*order.Order, error) {
	var o order.Order

	err := r.db.WithContext(ctx).Preload("Items").
		Joins("JOIN restaurants ON restaurants.id = orders.restaurant_id").
		Where("orders.id = ? AND restaurants.owner_id = ?", id, ownerID).
		First(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperr.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return &o, nil
}

func (r *OrderRepository) ListByCustomer(
	ctx context.Context,
	customerID uuid.UUID,
	after *order.PageCursor,
	limit int,
) ([]order.Order, error) {
	var orders []order.Order

	q := r.db.WithContext(ctx).Preload("Items").Where("customer_id = ?", customerID)
	if after != nil {
		q = q.Where("(placed_at, id) < (?, ?)", after.PlacedAt, after.ID)
	}

	err := q.Order("placed_at DESC, id DESC").Limit(limit).Find(&orders).Error

	return orders, err
}

func (r *OrderRepository) ListByRestaurant(
	ctx context.Context,
	restaurantID, ownerID uuid.UUID,
	after *order.PageCursor,
	limit int,
) ([]order.Order, error) {
	var orders []order.Order

	q := r.db.WithContext(ctx).Preload("Items").
		Joins("JOIN restaurants ON restaurants.id = orders.restaurant_id").
		Where("orders.restaurant_id = ? AND restaurants.owner_id = ?", restaurantID, ownerID)
	if after != nil {
		q = q.Where("(orders.placed_at, orders.id) < (?, ?)", after.PlacedAt, after.ID)
	}

	err := q.Order("orders.placed_at DESC, orders.id DESC").Limit(limit).Find(&orders).Error

	return orders, err
}
