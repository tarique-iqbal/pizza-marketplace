package commands_test

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"order-service/internal/application/order/commands"
	"order-service/internal/domain/order"
	apperr "order-service/internal/shared/errors"
	"order-service/tests/testutil"
)

func TestMarkReady_Success(t *testing.T) {
	ord := &order.Order{
		ID: testutil.MustNewID(), Status: order.StatusConfirmed,
		Subtotal: decimal.NewFromInt(10), Total: decimal.NewFromInt(10), Currency: "EUR",
	}
	repo := &testutil.MockOrderRepository{FindByIDAndRestaurantOwnerResult: ord}
	cmd := commands.NewMarkReady(repo)

	res, err := cmd.Execute(context.Background(), ord.ID, testutil.MustNewID())

	require.NoError(t, err)
	assert.Equal(t, order.StatusReady, res.Status)
	require.Len(t, repo.Transitioned, 1)
	assert.Equal(t, order.StatusReady, repo.Transitioned[0].Order.Status)
	assert.Equal(t, order.StatusConfirmed, repo.Transitioned[0].From)
}

func TestMarkReady_NotOwner_ReturnsForbidden(t *testing.T) {
	repo := &testutil.MockOrderRepository{FindByIDAndRestaurantOwnerErr: apperr.ErrNotFound}
	cmd := commands.NewMarkReady(repo)

	_, err := cmd.Execute(context.Background(), testutil.MustNewID(), testutil.MustNewID())

	require.Error(t, err)
	assert.ErrorIs(t, err, apperr.ErrForbidden)
}

func TestMarkReady_InvalidTransition_ReturnsConflict(t *testing.T) {
	ord := &order.Order{
		ID: testutil.MustNewID(), Status: order.StatusPending,
		Subtotal: decimal.NewFromInt(10), Total: decimal.NewFromInt(10), Currency: "EUR",
	}
	repo := &testutil.MockOrderRepository{FindByIDAndRestaurantOwnerResult: ord}
	cmd := commands.NewMarkReady(repo)

	_, err := cmd.Execute(context.Background(), ord.ID, testutil.MustNewID())

	require.Error(t, err)
	assert.ErrorIs(t, err, apperr.ErrConflict)
	assert.Empty(t, repo.Transitioned, "must not update on an invalid transition")
}

func TestMarkReady_ConcurrentStatusChange_ReturnsConflict(t *testing.T) {
	ord := &order.Order{
		ID: testutil.MustNewID(), Status: order.StatusConfirmed,
		Subtotal: decimal.NewFromInt(10), Total: decimal.NewFromInt(10), Currency: "EUR",
	}
	repo := &testutil.MockOrderRepository{
		FindByIDAndRestaurantOwnerResult: ord,
		TransitionErr:                    order.ErrStatusChanged,
	}
	cmd := commands.NewMarkReady(repo)

	_, err := cmd.Execute(context.Background(), ord.ID, testutil.MustNewID())

	require.Error(t, err)
	assert.ErrorIs(t, err, apperr.ErrConflict)
	assert.ErrorIs(t, err, order.ErrStatusChanged)
}
