package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	orderapp "order-service/internal/application/order"
	"order-service/internal/domain/order"
	apperr "order-service/internal/shared/errors"
)

type Complete struct {
	orderRepo order.OrderRepository
}

func NewComplete(orderRepo order.OrderRepository) *Complete {
	return &Complete{orderRepo: orderRepo}
}

func (cmd *Complete) Execute(
	ctx context.Context,
	orderID, ownerID uuid.UUID,
) (orderapp.OrderResponse, error) {
	ord, err := cmd.orderRepo.FindByIDAndRestaurantOwner(ctx, orderID, ownerID)
	if err != nil {
		if errors.Is(err, apperr.ErrNotFound) {
			return orderapp.OrderResponse{}, apperr.ErrForbidden
		}

		return orderapp.OrderResponse{}, fmt.Errorf("failed to find order: %w", err)
	}

	from := ord.Status
	if err := ord.Complete(); err != nil {
		return orderapp.OrderResponse{}, fmt.Errorf("%w: %w", err, apperr.ErrConflict)
	}

	if err := cmd.orderRepo.Transition(ctx, ord, from); err != nil {
		if errors.Is(err, order.ErrStatusChanged) {
			return orderapp.OrderResponse{}, fmt.Errorf("%w: %w", err, apperr.ErrConflict)
		}

		return orderapp.OrderResponse{}, fmt.Errorf("failed to update order: %w", err)
	}

	orderapp.RecordCompleted(ctx, ord)

	return orderapp.ToOrderResponse(ord), nil
}
