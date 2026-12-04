package container

import (
	"log/slog"

	orderhandlers "order-service/internal/application/order/handlers"
	"order-service/internal/application/order/sweep"
	outboxapp "order-service/internal/application/outbox"
	appreadmodel "order-service/internal/application/readmodel"
	"order-service/internal/domain/readmodel"
	"order-service/internal/infrastructure/db"
	"order-service/internal/infrastructure/messaging"
	"order-service/internal/infrastructure/persistence"
	"order-service/internal/interfaces/http/handlers"

	"pizza-marketplace/shared/amqp"
	"pizza-marketplace/shared/health"
)

type WorkerContainer struct {
	*Shared
	Dispatcher    readmodel.EventDispatcher
	Consumer      *amqp.RabbitMQConsumer
	Publisher     *amqp.RabbitMQPublisher
	OutboxWorker  *outboxapp.Worker
	UnpaidSweeper *sweep.Worker
	HealthHandler *handlers.HealthHandler
}

func NewWorkerContainer(logger *slog.Logger) (*WorkerContainer, error) {
	base, err := NewShared()
	if err != nil {
		return nil, err
	}

	restaurantRepo := persistence.NewRestaurantRepository(base.DB)
	pizzaRepo := persistence.NewPizzaRepository(base.DB)
	pizzaPriceRepo := persistence.NewPizzaPriceRepository(base.DB)
	toppingPriceRepo := persistence.NewToppingPriceRepository(base.DB)
	customerRepo := persistence.NewCustomerRepository(base.DB)
	orderRepo := persistence.NewOrderRepository(base.DB)

	upsertRestaurant := appreadmodel.NewUpsertRestaurant(
		restaurantRepo, pizzaRepo, pizzaPriceRepo, toppingPriceRepo,
	)
	updateRestaurant := appreadmodel.NewUpdateRestaurant(restaurantRepo)
	syncPizza := appreadmodel.NewSyncPizza(pizzaRepo, pizzaPriceRepo)
	syncToppingPrices := appreadmodel.NewSyncToppingPrices(toppingPriceRepo)
	upsertCustomer := appreadmodel.NewUpsertCustomer(customerRepo)
	updateCustomerPhone := appreadmodel.NewUpdateCustomerPhone(customerRepo)
	paymentSucceeded := orderhandlers.NewPaymentSucceededHandler(
		base.DB, orderRepo, base.OutboxRepo, restaurantRepo,
	)
	paymentFailed := orderhandlers.NewPaymentFailedHandler(base.DB, orderRepo)

	dispatcher := appreadmodel.NewEventDispatcher()
	dispatcher.Register("restaurant.launched", upsertRestaurant)
	dispatcher.Register("restaurant.updated", updateRestaurant)
	dispatcher.Register("restaurant.pizza_updated", syncPizza)
	dispatcher.Register("restaurant.topping_prices_updated", syncToppingPrices)
	dispatcher.Register("user.registered", upsertCustomer)
	dispatcher.Register("customer.phone_updated", updateCustomerPhone)
	dispatcher.Register("payment.succeeded", paymentSucceeded)
	dispatcher.Register("payment.failed", paymentFailed)

	consumer, err := amqp.NewRabbitMQConsumer(base.AMQPURL, messaging.ConsumerConfig())
	if err != nil {
		return nil, err
	}

	publisher, err := amqp.NewRabbitMQPublisher(base.AMQPURL, messaging.Exchange)
	if err != nil {
		return nil, err
	}

	relayer := outboxapp.NewRelay(publisher)
	outboxWorker := outboxapp.NewWorker(base.OutboxRepo, relayer, outboxapp.DefaultConfig(), logger)
	unpaidSweeper := sweep.NewWorker(orderRepo, sweep.DefaultConfig(), logger)

	readiness := health.NewReadiness(
		health.Check{Name: "postgres", Pinger: &db.Postgres{DB: base.DB}},
		health.Check{Name: "rabbitmq-publisher", Pinger: publisher},
		health.Check{Name: "rabbitmq-consumer", Pinger: consumer},
	)
	healthHandler := handlers.NewHealthHandler(readiness)

	return &WorkerContainer{
		Shared:        base,
		Dispatcher:    dispatcher,
		Consumer:      consumer,
		Publisher:     publisher,
		OutboxWorker:  outboxWorker,
		UnpaidSweeper: unpaidSweeper,
		HealthHandler: healthHandler,
	}, nil
}

func (c *WorkerContainer) Close() {
	if c.DB != nil {
		db, err := c.DB.DB()
		if err == nil {
			_ = db.Close()
		}
	}

	if c.Consumer != nil {
		c.Consumer.Close()
	}

	if c.Publisher != nil {
		c.Publisher.Close()
	}
}
