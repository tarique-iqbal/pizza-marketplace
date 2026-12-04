package sweep_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"order-service/internal/application/order/sweep"
	"order-service/tests/testutil"
)

var noPaymentSource = attribute.String("source", "no_payment")

func newWorker(repo *testutil.MockOrderRepository) *sweep.Worker {
	config := sweep.Config{Interval: time.Minute, MaxAge: 10 * time.Minute}
	return sweep.NewWorker(repo, config, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestWorker_Sweep_CancelsOrdersPastMaxAge(t *testing.T) {
	repo := &testutil.MockOrderRepository{
		CancelUnpaidResult: []uuid.UUID{testutil.MustNewID(), testutil.MustNewID()},
	}
	cancelledBefore := testutil.CounterValue(t, "orders.cancelled", noPaymentSource)
	before := time.Now().UTC()

	err := newWorker(repo).Sweep(context.Background())

	require.NoError(t, err)
	require.Len(t, repo.CancelUnpaidCalls, 1)
	assert.WithinDuration(t, before.Add(-10*time.Minute), repo.CancelUnpaidCalls[0], time.Second)
	assert.Equal(t, cancelledBefore+2, testutil.CounterValue(t, "orders.cancelled", noPaymentSource))
}

func TestWorker_Sweep_NothingToCancel(t *testing.T) {
	repo := &testutil.MockOrderRepository{}
	cancelledBefore := testutil.CounterValue(t, "orders.cancelled", noPaymentSource)

	err := newWorker(repo).Sweep(context.Background())

	require.NoError(t, err)
	assert.Equal(t, cancelledBefore, testutil.CounterValue(t, "orders.cancelled", noPaymentSource))
}

func TestWorker_Sweep_RepositoryError(t *testing.T) {
	repo := &testutil.MockOrderRepository{CancelUnpaidErr: errors.New("db down")}

	err := newWorker(repo).Sweep(context.Background())

	require.Error(t, err)
	assert.ErrorContains(t, err, "db down")
}
