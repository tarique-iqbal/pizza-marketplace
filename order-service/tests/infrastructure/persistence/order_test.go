package persistence_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"order-service/internal/domain/order"
	"order-service/internal/domain/readmodel"
	"order-service/internal/infrastructure/persistence"
	apperr "order-service/internal/shared/errors"
	"order-service/tests/infrastructure/db/fixtures"
	"order-service/tests/testutil"
)

func setupOrderRepo(t *testing.T) (order.OrderRepository, []readmodel.Restaurant, []order.Order) {
	db := testutil.DB(t)
	db.TruncateTables(t, testutil.TableRestaurant)

	restaurants := fixtures.LoadRestaurantFixtures(t, db.DB)
	orders := fixtures.LoadOrderFixtures(t, db.DB, restaurants)

	return persistence.NewOrderRepository(db.DB), restaurants, orders
}

func TestOrderRepository_Create(t *testing.T) {
	repo, restaurants, _ := setupOrderRepo(t)

	id := testutil.MustNewID()
	newOrder := order.NewOrder(
		id, testutil.MustNewID(), restaurants[0].ID,
		order.FulfillmentPickup, "new.customer@example.com", nil,
		nil, nil, nil,
		[]order.OrderItem{},
		decimal.NewFromFloat(10.00), decimal.Zero, decimal.NewFromFloat(10.00),
		"EUR", false,
	)

	require.NoError(t, repo.Create(context.Background(), newOrder))

	found, err := repo.FindByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "new.customer@example.com", found.ContactEmail)
}

func TestOrderRepository_FindByID_NotFound(t *testing.T) {
	repo, _, _ := setupOrderRepo(t)

	_, err := repo.FindByID(context.Background(), testutil.MustNewID())

	assert.ErrorIs(t, err, apperr.ErrNotFound)
}

func TestOrderRepository_FindByID_PreloadsItems(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)

	found, err := repo.FindByID(context.Background(), orders[0].ID)

	require.NoError(t, err)
	require.Len(t, found.Items, 1)
	assert.Equal(t, "Margherita", found.Items[0].PizzaName)
}

func TestOrderRepository_FindByIDAndCustomer(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)

	found, err := repo.FindByIDAndCustomer(context.Background(), orders[0].ID, orders[0].CustomerID)
	require.NoError(t, err)
	assert.Equal(t, orders[0].ID, found.ID)

	_, err = repo.FindByIDAndCustomer(context.Background(), orders[0].ID, testutil.MustNewID())
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a different customer must not resolve this order")
}

func TestOrderRepository_FindByIDAndRestaurantOwner(t *testing.T) {
	repo, restaurants, orders := setupOrderRepo(t)

	found, err := repo.FindByIDAndRestaurantOwner(context.Background(), orders[0].ID, restaurants[0].OwnerID)
	require.NoError(t, err)
	assert.Equal(t, orders[0].ID, found.ID)

	_, err = repo.FindByIDAndRestaurantOwner(context.Background(), orders[0].ID, restaurants[1].OwnerID)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a different restaurant's owner must not resolve this order")
}

func TestOrderRepository_ListByCustomer(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)

	found, err := repo.ListByCustomer(context.Background(), orders[0].CustomerID, nil, 10)

	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, orders[0].ID, found[0].ID)
}

func TestOrderRepository_ListByRestaurant(t *testing.T) {
	repo, restaurants, orders := setupOrderRepo(t)

	found, err := repo.ListByRestaurant(
		context.Background(), restaurants[0].ID, restaurants[0].OwnerID, nil, 10,
	)

	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, orders[0].ID, found[0].ID)
}

func TestOrderRepository_ListByRestaurant_WrongOwner_ReturnsEmpty(t *testing.T) {
	repo, restaurants, _ := setupOrderRepo(t)

	found, err := repo.ListByRestaurant(
		context.Background(), restaurants[0].ID, restaurants[1].OwnerID, nil, 10,
	)

	require.NoError(t, err)
	assert.Empty(t, found, "a different restaurant's owner must not see this restaurant's orders")
}

func TestOrderRepository_ListByCustomer_KeysetPagination(t *testing.T) {
	repo, restaurants, _ := setupOrderRepo(t)

	customerID := testutil.MustNewID()
	var placed []order.Order
	for i := 0; i < 5; i++ {
		o := order.NewOrder(
			testutil.MustNewID(), customerID, restaurants[0].ID,
			order.FulfillmentPickup, "paging.customer@example.com", nil,
			nil, nil, nil,
			[]order.OrderItem{},
			decimal.NewFromFloat(10.00), decimal.Zero, decimal.NewFromFloat(10.00),
			"EUR", false,
		)
		require.NoError(t, repo.Create(context.Background(), o))
		placed = append(placed, *o)
	}

	page1, err := repo.ListByCustomer(context.Background(), customerID, nil, 2)
	require.NoError(t, err)
	require.Len(t, page1, 2)

	last := page1[len(page1)-1]
	page2, err := repo.ListByCustomer(context.Background(), customerID, &order.PageCursor{
		PlacedAt: last.PlacedAt, ID: last.ID,
	}, 2)
	require.NoError(t, err)
	require.Len(t, page2, 2)

	seen := map[uuid.UUID]bool{}
	for _, o := range append(page1, page2...) {
		assert.False(t, seen[o.ID], "keyset pages must not repeat a row")
		seen[o.ID] = true
	}

	page3, err := repo.ListByCustomer(context.Background(), customerID, &order.PageCursor{
		PlacedAt: page2[len(page2)-1].PlacedAt, ID: page2[len(page2)-1].ID,
	}, 2)
	require.NoError(t, err)
	require.Len(t, page3, 1, "5 orders paged 2 at a time leaves exactly 1 on the last page")
	assert.False(t, seen[page3[0].ID])
}

func TestOrderRepository_Update(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)
	target := orders[0]

	require.NoError(t, target.Confirm())
	require.NoError(t, repo.Update(context.Background(), &target))

	found, err := repo.FindByID(context.Background(), target.ID)
	require.NoError(t, err)
	assert.Equal(t, order.StatusConfirmed, found.Status)
	require.NotNil(t, found.ConfirmedAt)
}

func TestOrderRepository_Transition(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)
	target := orders[0]
	from := target.Status

	require.NoError(t, target.Confirm())
	require.NoError(t, repo.Transition(context.Background(), &target, from))

	found, err := repo.FindByID(context.Background(), target.ID)
	require.NoError(t, err)
	assert.Equal(t, order.StatusConfirmed, found.Status)
	require.NotNil(t, found.ConfirmedAt)
}

func TestOrderRepository_Transition_StaleFrom_ReturnsStatusChanged(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)
	db := testutil.DB(t)
	require.NoError(t, db.DB.Model(&order.Order{}).
		Where("id = ?", orders[0].ID).
		Update("status", order.StatusCancelled).Error)
	stale := orders[0]
	from := stale.Status

	require.NoError(t, stale.Confirm())
	err := repo.Transition(context.Background(), &stale, from)

	assert.ErrorIs(t, err, order.ErrStatusChanged)
	found, err := repo.FindByID(context.Background(), stale.ID)
	require.NoError(t, err)
	assert.Equal(t, order.StatusCancelled, found.Status, "a stale writer must not overwrite the status")
	assert.Nil(t, found.ConfirmedAt)
}

func TestOrderRepository_Transition_KeepsColumnsItDoesNotOwn(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)
	require.NoError(t, repo.SetPaymentID(context.Background(), orders[0].ID, "pay_123"))
	stale := orders[0]
	from := stale.Status
	stale.ContactEmail = "stale@example.com"

	require.NoError(t, stale.Confirm())
	require.NoError(t, repo.Transition(context.Background(), &stale, from))

	found, err := repo.FindByID(context.Background(), stale.ID)
	require.NoError(t, err)
	assert.Equal(t, order.StatusConfirmed, found.Status)
	require.NotNil(t, found.PaymentID, "a status change must not clear a payment ID it never read")
	assert.Equal(t, "pay_123", *found.PaymentID)
	assert.Equal(t, orders[0].ContactEmail, found.ContactEmail)
}

func TestOrderRepository_SetPaymentID_Pending(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)

	require.NoError(t, repo.SetPaymentID(context.Background(), orders[0].ID, "pay_123"))

	found, err := repo.FindByID(context.Background(), orders[0].ID)
	require.NoError(t, err)
	require.NotNil(t, found.PaymentID)
	assert.Equal(t, "pay_123", *found.PaymentID)
	assert.Equal(t, order.StatusPending, found.Status)
}

func TestOrderRepository_SetPaymentID_NotPending_ReturnsStatusChanged(t *testing.T) {
	repo, _, orders := setupOrderRepo(t)
	db := testutil.DB(t)
	require.NoError(t, db.DB.Model(&order.Order{}).
		Where("id = ?", orders[0].ID).
		Update("status", order.StatusCancelled).Error)

	err := repo.SetPaymentID(context.Background(), orders[0].ID, "pay_123")

	assert.ErrorIs(t, err, order.ErrStatusChanged)
	found, err := repo.FindByID(context.Background(), orders[0].ID)
	require.NoError(t, err)
	assert.Nil(t, found.PaymentID, "a cancelled order must not get a payment attached")
	assert.Equal(t, order.StatusCancelled, found.Status)
}

func TestOrderRepository_CancelUnpaid(t *testing.T) {
	repo, restaurants, orders := setupOrderRepo(t)
	db := testutil.DB(t)
	old := time.Now().UTC().Add(-20 * time.Minute)
	cutoff := time.Now().UTC().Add(-10 * time.Minute)

	newOrder := func(status order.OrderStatus, paymentID *string, placedAt time.Time) uuid.UUID {
		o := order.NewOrder(
			testutil.MustNewID(), testutil.MustNewID(), restaurants[0].ID,
			order.FulfillmentPickup, "sweep.customer@example.com", nil,
			nil, nil, nil,
			[]order.OrderItem{},
			decimal.NewFromFloat(10.00), decimal.Zero, decimal.NewFromFloat(10.00),
			"EUR", false,
		)
		require.NoError(t, repo.Create(context.Background(), o))
		require.NoError(t, db.DB.Model(&order.Order{}).Where("id = ?", o.ID).Updates(map[string]any{
			"status": status, "payment_id": paymentID, "placed_at": placedAt,
		}).Error)

		return o.ID
	}

	paymentID := "pay_old"
	unpaidOld := newOrder(order.StatusPending, nil, old)
	paidOld := newOrder(order.StatusPending, &paymentID, old)
	confirmedOld := newOrder(order.StatusConfirmed, nil, old)

	cancelled, err := repo.CancelUnpaid(context.Background(), cutoff)

	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{unpaidOld}, cancelled)

	found, err := repo.FindByID(context.Background(), unpaidOld)
	require.NoError(t, err)
	assert.Equal(t, order.StatusCancelled, found.Status)
	assert.NotNil(t, found.CancelledAt)

	for _, id := range []uuid.UUID{paidOld, confirmedOld, orders[0].ID} {
		found, err := repo.FindByID(context.Background(), id)
		require.NoError(t, err)
		assert.NotEqual(t, order.StatusCancelled, found.Status, "only old pending orders without a payment")
	}
}
