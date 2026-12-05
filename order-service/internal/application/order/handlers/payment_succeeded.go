package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	orderapp "order-service/internal/application/order"
	"order-service/internal/domain/order"
	"order-service/internal/domain/outbox"
	"order-service/internal/domain/readmodel"
	"order-service/internal/shared/event"

	"pizza-marketplace/shared/logobs"
)

type paymentEventPayload struct {
	SubjectType string    `json:"subject_type"`
	SubjectID   uuid.UUID `json:"subject_id"`
}

type PaymentSucceededHandler struct {
	db             *gorm.DB
	orderRepo      order.OrderRepository
	outboxRepo     outbox.OutboxRepository
	restaurantRepo readmodel.RestaurantRepository
}

func NewPaymentSucceededHandler(
	db *gorm.DB,
	orderRepo order.OrderRepository,
	outboxRepo outbox.OutboxRepository,
	restaurantRepo readmodel.RestaurantRepository,
) *PaymentSucceededHandler {
	return &PaymentSucceededHandler{
		db:             db,
		orderRepo:      orderRepo,
		outboxRepo:     outboxRepo,
		restaurantRepo: restaurantRepo,
	}
}

func (h *PaymentSucceededHandler) Handle(ctx context.Context, evt readmodel.EventPayload) error {
	var payload paymentEventPayload
	if err := json.Unmarshal(evt.Data, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal %s payload: %w", evt.Name, err)
	}
	if payload.SubjectType != "order" {
		return nil
	}

	var confirmed *order.Order
	err := h.db.Transaction(func(tx *gorm.DB) error {
		orderRepo := h.orderRepo.WithTx(tx)

		ord, err := orderRepo.FindByID(ctx, payload.SubjectID)
		if err != nil {
			return fmt.Errorf("failed to find order: %w", err)
		}

		from := ord.Status
		if err := ord.Confirm(); err != nil {
			if errors.Is(err, order.ErrInvalidStatusTransition) {
				logSucceededNoOp(ctx, ord.ID, ord.Status)
				return nil
			}

			return fmt.Errorf("failed to confirm order: %w", err)
		}

		if err := orderRepo.Transition(ctx, ord, from); err != nil {
			if !errors.Is(err, order.ErrStatusChanged) {
				return fmt.Errorf("failed to update order: %w", err)
			}

			current, err := orderRepo.FindByID(ctx, ord.ID)
			if err != nil {
				return fmt.Errorf("failed to find order: %w", err)
			}

			logSucceededNoOp(ctx, ord.ID, current.Status)
			return nil
		}

		restaurant, err := h.restaurantRepo.FindByID(ctx, ord.RestaurantID)
		if err != nil {
			return fmt.Errorf("failed to find restaurant: %w", err)
		}

		items := make([]orderapp.OrderItemPayload, 0, len(ord.Items))
		for _, item := range ord.Items {
			items = append(items, orderapp.OrderItemPayload{Name: item.PizzaName, Quantity: item.Quantity})
		}

		enricher := h.enrichConfirmed(ord, restaurant.Name, restaurant.OwnerEmail, items)

		if err := orderapp.DispatchEventsTx(ctx, h.outboxRepo.WithTx(tx), ord, enricher); err != nil {
			return err
		}

		confirmed = ord
		return nil
	})
	if err != nil {
		return err
	}

	if confirmed != nil {
		orderapp.RecordConfirmed(ctx, confirmed)
	}

	return nil
}

func (h *PaymentSucceededHandler) enrichConfirmed(
	ord *order.Order,
	restaurantName string,
	ownerEmail string,
	items []orderapp.OrderItemPayload,
) orderapp.Enricher {
	return func(e order.DomainEvent) (event.Event, bool) {
		confirmed, ok := e.(order.OrderConfirmed)
		if !ok {
			return nil, false
		}

		return orderapp.NewOrderConfirmedPayload(confirmed, ord, restaurantName, ownerEmail, items), true
	}
}

func logSucceededNoOp(ctx context.Context, orderID uuid.UUID, status order.OrderStatus) {
	logger := logobs.FromContext(ctx)

	if status == order.StatusCancelled {
		logger.ErrorContext(ctx, "payment succeeded for a cancelled order, needs a refund",
			"order_id", orderID,
		)
		return
	}

	logger.WarnContext(ctx, "payment.succeeded no-op, order already confirmed or terminal",
		"order_id", orderID,
		"status", status,
	)
}
