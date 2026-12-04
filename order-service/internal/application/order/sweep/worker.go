package sweep

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	orderapp "order-service/internal/application/order"
	"order-service/internal/domain/order"

	"pizza-marketplace/shared/telemetry"
)

type Config struct {
	Interval time.Duration
	MaxAge   time.Duration
}

func DefaultConfig() Config {
	return Config{
		Interval: time.Minute,
		MaxAge:   10 * time.Minute,
	}
}

type Worker struct {
	repo   order.OrderRepository
	config Config
	logger *slog.Logger
}

func NewWorker(repo order.OrderRepository, config Config, logger *slog.Logger) *Worker {
	return &Worker{repo: repo, config: config, logger: logger}
}

func (w *Worker) Start(ctx context.Context) {
	ticker := time.NewTicker(w.config.Interval)
	defer ticker.Stop()

	w.logger.InfoContext(ctx, "unpaid order sweeper started",
		"interval", w.config.Interval,
		"max_age", w.config.MaxAge,
	)

	for {
		select {
		case <-ctx.Done():
			w.logger.InfoContext(ctx, "unpaid order sweeper stopped")
			return

		case <-ticker.C:
			if err := w.Sweep(ctx); err != nil && ctx.Err() == nil {
				w.logger.ErrorContext(ctx, "failed to sweep unpaid orders", "error", err)
			}
		}
	}
}

func (w *Worker) Sweep(ctx context.Context) error {
	placedBefore := time.Now().UTC().Add(-w.config.MaxAge)

	ids, err := w.repo.CancelUnpaid(telemetry.WithoutTracing(ctx), placedBefore)
	if err != nil {
		return fmt.Errorf("failed to cancel unpaid orders: %w", err)
	}

	for _, id := range ids {
		orderapp.RecordCancelled(ctx, orderapp.CancelSourceNoPayment)
		w.logger.WarnContext(ctx, "cancelled pending order without a payment", "order_id", id)
	}

	return nil
}
