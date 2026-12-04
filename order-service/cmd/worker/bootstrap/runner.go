package bootstrap

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"

	"order-service/internal/container"
	"order-service/internal/infrastructure/messaging"

	"pizza-marketplace/shared/amqp"
)

type runner struct {
	logger *slog.Logger
	app    *container.WorkerContainer
	wg     sync.WaitGroup
}

func newRunner(logger *slog.Logger, app *container.WorkerContainer) *runner {
	return &runner{logger: logger, app: app}
}

func (r *runner) start(ctx context.Context, stop context.CancelFunc) {
	r.logger.InfoContext(ctx, "starting consumer")

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer r.recoverPanic(stop)

		if err := amqp.Run(ctx, r.app.Consumer, messaging.Handler(r.app.Dispatcher)); err != nil &&
			!errors.Is(err, context.Canceled) {
			r.logger.ErrorContext(ctx, "consumer stopped unexpectedly", "error", err)
			stop()
		}
	}()

	r.logger.InfoContext(ctx, "starting outbox worker")

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer r.recoverPanic(stop)

		r.app.OutboxWorker.Start(ctx)
	}()

	r.logger.InfoContext(ctx, "starting unpaid order sweeper")

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer r.recoverPanic(stop)

		r.app.UnpaidSweeper.Start(ctx)
	}()

	r.logger.InfoContext(ctx, "starting health server", "addr", healthAddr)

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer r.recoverPanic(stop)

		if err := runHealthServer(ctx, r.app.HealthHandler); err != nil &&
			!errors.Is(err, context.Canceled) {
			r.logger.ErrorContext(ctx, "health server stopped unexpectedly", "error", err)
			stop()
		}
	}()
}

func (r *runner) done() <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(ch)
	}()
	return ch
}

func (r *runner) recoverPanic(stop context.CancelFunc) {
	if rec := recover(); rec != nil {
		r.logger.Error(
			"worker panic",
			"panic", rec,
			"stack", string(debug.Stack()),
		)
		stop()
	}
}
