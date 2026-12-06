# order-service — technical overview

Owns the customer-facing basket (`Cart`) and the `Order` aggregate: placing an order, snapshotting what was
bought, and driving payment via a separate `payment-service` over gRPC. Like restaurant-service, it owns its
own Postgres database and runs the transactional outbox pattern; like search-service, it keeps a local
read-model fresh by consuming restaurant-service's events off RabbitMQ, rather than calling
restaurant-service synchronously.

**Current state**: cart, checkout, order tracking (customer and owner), and the full order lifecycle
(`MarkReady`/`Complete`) are all fully built, wired, and live. `Checkout` calls payment-service's
`CreatePayment` over gRPC (through a circuit-breaker decorator) and returns a real Mollie checkout URL.
The worker consumes payment-service's `payment.succeeded`/`payment.failed` events and calls
`Order.Confirm()`/`Cancel()` accordingly, publishing `order.confirmed` via its own outbox once
confirmed — closing the full checkout→payment→confirmation loop. There is no cancel endpoint: a `pending`
order ends only through its payment outcome.

## Service context

```mermaid
flowchart LR
    RS["restaurant-service"] -- "restaurant.launched, updated,\npizza_updated,\ntopping_prices_updated" --> W
    ID["identity-service"] -- "user.registered" --> W
    CSI["customer-service"] -- "customer.phone_updated" --> W
    PSE["payment-service"] -- "payment.succeeded,\npayment.failed" --> W

    subgraph OS["order-service"]
        API["cmd/api\n/cart, /orders"]
        W["cmd/worker\nconsumer + outbox relay"]
    end

    API -- "gRPC CreatePayment" --> PSG["payment-service"]
    W -- "order.confirmed" --> NS["notification-service"]
    W -- "order.address_saved" --> CSO["customer-service"]
```

## Layered architecture

```
cmd/api                              → Gin HTTP server: /cart, /cart/items[/:itemId], /orders and its
                                        tracking/lifecycle sub-routes — all live
cmd/worker                           → RabbitMQ consumer (restaurant.events + identity.events + payment.events)
                                        + outbox relay + unpaid-order sweeper, three goroutines side by
                                        side
internal/domain/order                → Order/OrderItem aggregate + state machine, DomainEvent/OrderConfirmed,
                                        OrderRepository (incl. PageCursor keyset pagination), GeocodeEntry/
                                        GeocodeRepository, Geocoder, PaymentProvider interfaces, errors
internal/domain/cart                 → Cart/CartItem aggregate, CartRepository, errors
internal/domain/readmodel            → local mirror of restaurant-service's data: Restaurant, Pizza, PizzaPrice,
                                        ToppingPrice, Customer + their repository interfaces, EventDispatcher/
                                        EventHandler/EventPayload
internal/domain/outbox               → OutboxEvent/OutboxStatus/OutboxRepository — verbatim port of
                                        restaurant-service's own outbox domain
internal/application/cart            → schema.go (request/response DTOs), commands/{AddItem,UpdateItemQuantity,
                                        RemoveItem}, queries/GetCart
internal/application/order           → schema.go (Checkout/OrderResponse DTOs), events.go
                                        (OrderConfirmedPayload), dispatch.go (DispatchEventsTx/Enricher),
                                        cursor.go (keyset pagination codec), mapper.go (ToOrderResponse),
                                        commands/{Checkout,MarkReady,Complete},
                                        queries/{GetOrder,ListMyOrders,ListRestaurantOrders},
                                        handlers/{PaymentSucceededHandler,PaymentFailedHandler}
internal/application/readmodel       → one handler per consumed event: UpsertRestaurant, UpdateRestaurant,
                                        SyncPizza, SyncToppingPrices, UpsertCustomer; EventDispatcher impl
internal/application/outbox          → Worker/Relay — verbatim port of restaurant-service's own outbox application layer
internal/infrastructure/persistence  → one file per aggregate/read-model table: cart.go, order.go, geocode.go,
                                        restaurant.go, pizza.go, pizza_price.go, topping_price.go, customer.go,
                                        outbox.go — all thin GORM wrappers, domain structs double as GORM models
internal/infrastructure/geocoder     → OpenCageGeocoder (order-service's own OpenCage client/quota, independent
                                        of restaurant-service's and search-service's) + CachingGeocoder
                                        (Postgres-backed decorator, mirrors search-service's ES-backed one)
internal/infrastructure/payment      → grpc_client.go (Client, implements PaymentProvider over gRPC:
                                        CreatePayment/CancelPayment/GetPaymentStatus) + circuit_breaker.go
                                        (CircuitBreakerProvider decorator, 3 independent sony/gobreaker/v2
                                        breakers) + pb/ (payment-service's generated client code, copied by
                                        hand)
internal/infrastructure/messaging    → bindings.go: queue, DLX, bindings and exchange for the shared
                                        shared/amqp consumer and publisher, plus a Handler adapter
shared/logobs                        → slog logger and Gin request middleware (shared module, not in this tree)
internal/interfaces/http             → middleware (Auth/RequireRole — Customer/Owner, no Admin role needed here),
                                        response.HandleError, validation.ExtractValidationErrors, handlers/
                                        (CartHandler, OrderHandler), routes/ (cart_routes.go, order_routes.go —
                                        both live)
internal/container                   → shared.go / api.go / worker.go, manual DI
internal/shared/{errors,event,money,geo} → errors sentinels, Event interface, Money (JSON trailing-zero fix),
                                        geo.HaversineKm + geo.AddressHash (both ported from search-service)
```

No `jwt@docker` Traefik label — same as search-service, auth is enforced per-route-group in Gin
(`middleware.Middleware{Auth, EnsureOwner}`) reading Traefik-injected `X-User-ID`/`X-User-Role` headers, not by
parsing a JWT itself. Cart/checkout routes require only `Auth` (any authenticated role — `customer`, `owner`,
or `admin`), not a specific role: identity-service's `Role` is a single fixed value per account, so requiring
`customer` specifically would have locked out an `owner`-role account from ever placing an order themselves.
`EnsureOwner` is kept for the still-unbuilt owner-facing order routes (`GET /orders/restaurants/:id`,
`prepare`/`ready`/`complete`).

## Domain model

```go
// internal/domain/order/order.go
type OrderStatus string
const (
    StatusPending   OrderStatus = "pending"
    StatusConfirmed OrderStatus = "confirmed"
    StatusReady     OrderStatus = "ready"
    StatusCompleted OrderStatus = "completed"
    StatusCancelled OrderStatus = "cancelled"
)

type Order struct {
    ID, CustomerID, RestaurantID uuid.UUID
    Status          OrderStatus
    Fulfillment     Fulfillment  // "delivery" | "pickup"
    ContactEmail    string       // resolved server-side from the customers read-model, never client-submitted
    ContactPhone    *string      // copied from the customer mirror at checkout; required for delivery, optional for pickup
    DeliveryAddress *Address     // JSONB snapshot, nil for pickup
    DeliveryLat, DeliveryLon *float64
    Items           []OrderItem
    Subtotal, DeliveryFee, Total decimal.Decimal
    Currency        string
    PaymentID       *string      // payment-service's own Payment.ID, set after Checkout's gRPC call
    PlacedAt        time.Time    // gorm autoCreateTime
    ConfirmedAt, ReadyAt, CompletedAt, CancelledAt *time.Time
}

func (o *Order) Confirm() error   // pending -> confirmed; raises OrderConfirmed
func (o *Order) MarkReady() error // confirmed -> ready
func (o *Order) Complete() error  // ready -> completed
func (o *Order) Cancel() error    // pending -> cancelled, called by PaymentFailedHandler; no domain event
```

**No separate `preparing` stage** — this was in the original design (`confirmed → preparing → ready`, with its
own `StartPreparing()` method and `PrepStartedAt` timestamp) and was deliberately removed: the `status` column
already records "currently being prepared," and a timestamp for exactly when that started wasn't judged worth
the extra owner-facing action. `MarkReady` now transitions directly from `confirmed`.

```go
// internal/domain/order/order_item.go — a snapshot, not a live reference
type OrderItem struct {
    ID, OrderID, PizzaID, SizeID uuid.UUID
    PizzaName       string    // snapshotted — order_items.pizza_id/size_id carry no FK, since a read-model
    SizeDiameter    int16     // pizza row can be hard-deleted on archive (SyncPizza's RemovePizza)
    ExtraToppingIDs []uuid.UUID // customer-requested extras, references topping_prices — NOT a pizza's own
                                 // baked-in default toppings, which order-service's read-model doesn't even mirror
    Quantity        int16
    UnitPrice, TotalPrice decimal.Decimal
}
```

```go
// internal/domain/cart/cart.go
type Cart struct {
    ID, CustomerID, RestaurantID uuid.UUID // one cart per customer (carts.customer_id UNIQUE), scoped to
    Items        []CartItem                // a single restaurant at a time
    CreatedAt    time.Time
    UpdatedAt    *time.Time
}
func (c *Cart) EnsureRestaurant(restaurantID uuid.UUID) error // -> ErrCartRestaurantMismatch (409) on a
                                                                 // cross-restaurant add attempt

// internal/domain/cart/cart_item.go
type CartItem struct {
    ID, CartID, PizzaID, SizeID uuid.UUID
    Quantity        int16
    ExtraToppingIDs []uuid.UUID // sorted before persistence (NewCartItem does this), so identical combos
}                                // always produce the same JSONB value for the upsert's conflict target
```

```go
// internal/domain/order/geocode.go — a permanent cache, not a TTL'd one; "geocode", not "geocode_cache"
// (this repo's tables are named for the entity, not its storage role)
type GeocodeEntry struct {
    AddressHash string    // SHA-256 hex of the normalized address (geo.AddressHash) — CHAR(64)
    Lat, Lon    float64
    CreatedAt   time.Time
}
```

All domain structs double as GORM models (explicit `gorm:` tags, `TableName()` methods) — no separate
persistence-layer DTO, matching restaurant-service's own convention. `OrderRepository`/`CartRepository` both
expose `WithTx(tx *gorm.DB) X` (mirrors restaurant-service's `RestaurantRepository.WithTx`), since `Checkout`
needs one transaction spanning both repositories.

## Local read-model (consumes restaurant-service's and identity-service's events)

Same pattern as search-service: JSON-contract-only, local mirror structs, order-service never imports
restaurant-service's or identity-service's Go types.

| Event (exchange) | Handler | Table(s) |
|---|---|---|
| `restaurant.launched` | `UpsertRestaurant` | `restaurants`, `pizzas`, `pizza_prices`, `topping_prices` |
| `restaurant.updated` | `UpdateRestaurant` | `restaurants` |
| `restaurant.pizza_updated` | `SyncPizza` | `pizzas`, `pizza_prices` |
| `restaurant.topping_prices_updated` | `SyncToppingPrices` | `topping_prices` |
| `user.registered` (`identity.events`) | `UpsertCustomer` | `customers` |

`customers.id` upsert is `ON CONFLICT DO NOTHING` (redelivery-safe only, no `updated_at` guard needed — a
`user.registered` event fires exactly once per user, ever, so there's no later event that could race it,
unlike the restaurant tables below). `restaurants`/`pizzas`/`pizza_prices`/`topping_prices` upserts are
guarded by `updated_at` (`ON CONFLICT ... WHERE excluded.updated_at > table.updated_at`), the same
out-of-order-redelivery protection search-service's own Painless-scripted guards provide.

**Boolean read-model fields carry no GORM `default:` tag**: `readmodel.Restaurant.Pickup` and
`readmodel.PizzaPrice.IsActive` are plain `bool` fields. GORM's `Create`/upsert path omits a field from the
`INSERT` entirely whenever it's the Go zero value *and* carries a `default:` tag — for a `bool`, the zero
value is `false`, which is also a legitimate business value ("no pickup," "this size is deactivated"). A tag
default would silently turn every sync of a pickup-disabled restaurant or a deactivated price into
`true`/active, so neither field has one. The migration's own `DEFAULT true` stays as a DB-level backstop.

## Geocoding — Postgres-backed, ported from search-service

Checkout needs to re-verify a delivery address is within the restaurant's radius without paying for an
OpenCage lookup on every checkout. `CachingGeocoder` (`internal/infrastructure/geocoder/caching_geocoder.go`)
mirrors search-service's own ES-backed `CachingGeocoder` shape exactly, backed by Postgres instead (order-service
has its own DB; search-service doesn't). Cache key: `geo.AddressHash` — SHA-256 hex of the normalized address
(lowercased, whitespace-collapsed `house|street|city|postalCode`), same algorithm as search-service's, ported
directly. No TTL — street coordinates don't change.

`internal/shared/geo/haversine.go` — `HaversineKm` — no Haversine/PostGIS precedent existed anywhere in this
repo before this; the only prior distance check was Elasticsearch's `arcDistance` script in search-service,
not reusable in a Postgres-only service.

order-service has its own **third** independent OpenCage client (separate API key/quota from
restaurant-service's and search-service's — this repo duplicates infrastructure per service rather than
sharing it), slimmer than restaurant-service's copy (no timezone field, matching search-service's shape).

Geocoder failures fail closed: `Checkout` returns `ErrGeocodingUnavailable` (503) rather than skipping the
radius check.

## Cart

One active cart per customer, scoped to a single restaurant. Adding an item from a different restaurant is
rejected (`409 ErrCartRestaurantMismatch`), never auto-cleared — the customer must explicitly clear the cart
first. No expiry/TTL: a cart persists until checkout consumes it or the customer clears it.

`AddOrMergeItem` is a Postgres upsert — `ON CONFLICT (cart_id, pizza_id, size_id, extra_toppings) DO UPDATE SET
quantity = cart_items.quantity + excluded.quantity`. Adding the same pizza+size+extras combo twice increments
quantity; the same pizza+size with *different* extras stays a separate line (they have different actual prices).
`extra_toppings` (renamed from an original bare `toppings` — see below) is why: two lines that are the same
pizza+size but different extras need different conflict-target values to correctly stay separate rows.

**`extra_toppings`, not `toppings`** (`cart_items`/`order_items` column, `ExtraToppingIDs` in Go, `extraToppingIds`
in the JSON API): renamed for clarity — restaurant-service has its own, unrelated "pizza's own default
toppings" concept (`pizzas.toppings`), and this column is specifically customer-requested *extras* referencing
`topping_prices`, never a pizza's own baked-in toppings (which order-service's read-model doesn't even mirror).

**`RemoveItem` deletes the cart row too when it removes the last item** — otherwise an empty-but-existing cart
row would linger, still locking the customer to its `RestaurantID` via `Cart.EnsureRestaurant` even though it
holds nothing. Implemented as one transaction: delete the item, count what's left, delete the cart if zero
remain. Makes "missing cart" and "empty cart" the same state everywhere, matching `Checkout`'s own
`ErrCartEmpty` (which treats both as one case).

`GetCart` resolves every item's current name/price/availability fresh from the read-model on every call — no
price is ever stored on a `CartItem`. If a pizza was archived or a size deactivated since being added, that
item comes back flagged `available: false` rather than silently vanishing, so the customer can see it and
remove it explicitly.

**`ClearCart` (a customer-facing `DELETE /cart`) was built, then deliberately removed** on request ("I do not
want it now") — the command, handler, and route were all pulled back out. `cart.CartRepository.Clear` itself
was **not** removed; it's a separate, still-needed piece `Checkout` uses to clear the cart after creating an
`Order`. Only the standalone customer action was deferred.

## Checkout

`Checkout` (`internal/application/order/commands/checkout.go`) is the one command in this service using
`db.Transaction`/`WithTx` — tested with real repositories + real Postgres throughout (only `Geocoder` and
`PaymentProvider`, the genuinely external dependencies, get local test fakes), matching restaurant-service's
own precedent for any command with real transactional behavior.

1. Load the customer's `Cart` — `ErrCartEmpty` (422) if missing or empty.
2. Look up the restaurant; reject if it doesn't offer the requested `Fulfillment` (`pickup=false` for pickup,
   or `delivery_type='none'` for delivery) — `ErrFulfillmentNotSupported` (409).
3. Resolve `ContactEmail` and `ContactPhone` from the `customers` read-model by the JWT-derived customer id — never
   client-submitted. A delivery order needs a phone: `422` if the customer has none saved (pickup does not).
4. Re-resolve every cart line from the read-model, snapshotting into an `OrderItem` — a pizza that's gone, a
   deactivated size, or an extra that's no longer priced all produce `ErrCartItemUnavailable` (409).
5. Reject if subtotal < the restaurant's `minimum_order` — `ErrBelowMinimumOrder` (422).
6. If delivery: geocode the address (`CachingGeocoder`) + `geo.HaversineKm` against the restaurant's
   `deliveryKm` — `ErrOutsideDeliveryRadius` (422) if too far.
7. **One transaction**: insert `Order` (status `pending`, no `payment_id` yet) + `OrderItems`, clear the cart.
8. Outside that transaction (a gRPC call shouldn't hold DB locks open): call `PaymentProvider.CreatePayment`
   with a redirect URL built from `FRONTEND_BASE_URL + "/orders/" + orderID` → `{paymentID, checkoutURL}`.
9. `SetPaymentID`: `UPDATE orders SET payment_id = ? WHERE id = ? AND status = 'pending'`, return
   `checkoutUrl` to the caller. If the unpaid-order sweeper cancelled the order while `CreatePayment` was
   running, 0 rows change: checkout best-effort cancels the new payment and returns `409`, so a cancelled
   order never gets a payment the customer could still complete.

**`PaymentProvider` is `payment.NewClient` (gRPC) wrapped in `payment.NewCircuitBreakerProvider`** —
`internal/infrastructure/payment/grpc_client.go` implements `order.PaymentProvider` by calling
payment-service's `CreatePayment`/`CancelPayment` RPCs (plaintext gRPC, internal Docker network only);
`circuit_breaker.go` decorates it with two independent `sony/gobreaker/v2` breakers (one per method, since
they return different types), tripping after 5 consecutive failures and translating a
breaker-open error to `order.ErrPaymentServiceUnavailable` (503) rather than leaking a `gobreaker`-specific
error. `APIContainer` constructs the raw client, wraps it, and passes the wrapped value into `Checkout` —
the raw client is what `APIContainer.Close()` closes.

**Confirmation closes the loop asynchronously**: order-service never learns a payment outcome synchronously —
Mollie's webhook goes to payment-service, not here. The worker's `Exchanges["payment.events"]` binding
consumes `payment.succeeded`/`payment.failed`; `PaymentSucceededHandler`/`PaymentFailedHandler`
(`internal/application/order/handlers/`) load the order by the event's `subject_id`, call `Order.Confirm()`/
`Cancel()`, and (on confirm) dispatch `order.confirmed` via `orderapp.DispatchEventsTx`. `Checkout` raises no
`order.placed`; its only event is `order.address_saved`, raised when the request has `saveAddress` set on a
delivery order. Both handlers treat `order.ErrInvalidStatusTransition` as an idempotent no-op, since Mollie
retries its webhook for up to ~26h and RabbitMQ redelivery must never double-confirm/double-cancel an order. A
concurrent duplicate that passes that check loses the status compare-and-set below instead, so it writes no
second `order.confirmed` outbox row. `payment.succeeded` for an order that is already `cancelled` logs at
`ERROR`: the customer paid for a cancelled order and needs a refund, which this system can't issue yet.

**Every status change is a compare-and-set.** `OrderRepository.Transition(ctx, o, from)` writes only `status`
and the 4 status timestamps, `WHERE id = ? AND status = from`; 0 rows returns `order.ErrStatusChanged`.
Callers take `from := ord.Status` before calling the domain method. There is no full-row order update: a stale
writer can't revert a status (e.g. `MarkReady` after `Complete`) or overwrite a column it never read, like
`payment_id`. `MarkReady`/`Complete` return `409` when they lose; the payment handlers treat a loss as a
no-op, and their transaction writes no outbox row and records no metric. `SetPaymentID` and the sweeper's
`CancelUnpaid` follow the same rule.

## Order tracking and lifecycle

```mermaid
stateDiagram-v2
    [*] --> pending: Checkout
    pending --> confirmed: payment.succeeded
    pending --> cancelled: payment.failed, or no payment after 10 min
    confirmed --> ready: MarkReady (optional)
    confirmed --> completed: Complete
    ready --> completed: Complete
    completed --> [*]
    cancelled --> [*]
```

`GetOrder`/`ListMyOrders`/`ListRestaurantOrders`/`MarkReady`/`Complete`
(`internal/application/order/{queries,commands}/`) are the **customer-or-owner** and **owner-only**
routes beyond checkout. None touch a transaction — each is a single repository call plus
(for the mutating ones) a single `Transition` — so all are tested against `tests/testutil.MockOrderRepository`
rather than real Postgres.

**Ownership is always re-verified server-side, never trusted from a path parameter or JWT claim alone.**
`GetOrder` branches on `X-User-Role`: `owner` uses `FindByIDAndRestaurantOwner`, anything else uses
`FindByIDAndCustomer`. Both return `apperr.ErrNotFound` on a miss (verified directly against this service's
own persistence code — a real divergence from restaurant-service's `(nil, nil)` convention for the
equivalent lookup), which the query/command translates to `403 Forbidden` — "doesn't exist" and "exists but
you don't own it" are deliberately indistinguishable from outside.

**List queries use keyset (cursor) pagination**, chosen over limit/offset specifically because `OFFSET`
skips/duplicates rows under concurrent inserts, which a restaurant's continuously-growing order history
guarantees over time. Both list methods seek on `(placed_at, id) DESC` via Postgres row-value comparison
(`WHERE (placed_at, id) < (?, ?)`); `internal/application/order/cursor.go` encodes/decodes the opaque
cursor and clamps `limit` (default 20, max 100); the query layer fetches `limit+1` and trims to detect a
next page without a separate `COUNT`. `ListByRestaurant` (not `ListByRestaurantOwner`, its original name)
takes both a `restaurantID` and an `ownerID` — an owner can run more than one restaurant
(`restaurants.owner_id` has no uniqueness constraint), so the owner-facing list is scoped to one
restaurant, with ownership re-checked in the same query rather than trusted from the URL.

**`Complete()` accepts both `confirmed` and `ready`** — `MarkReady` is an optional milestone, not a hard
prerequisite, since a real order can be delivered without ever passing through the intermediate "ready"
status.

**There is no cancel endpoint, for customers or owners.** A `pending` order is waiting on the customer's
payment, and a manual cancel would race it: order-service only learns a payment outcome by consuming
`payment.succeeded`/`payment.failed`, so the money could be captured after the order was cancelled, and
this system has no refund path. A customer who doesn't want the order just doesn't pay. Cancelling a
`confirmed` order would need a refund.

**A `pending` order is cancelled by `PaymentFailedHandler` or by the unpaid-order sweeper.** The sweeper
(`internal/application/order/sweep/`, an order-worker goroutine) runs every minute and cancels `pending`
orders that have no `payment_id` and were placed more than 10 minutes ago: checkout committed the order,
then `CreatePayment` failed, so the customer never got a checkout URL and no payment exists that could
expire. It is one `UPDATE ... WHERE status = 'pending' AND payment_id IS NULL AND placed_at < ? RETURNING
id`, so it can't overwrite a concurrent status change, and each cancelled order counts as
`orders.cancelled{source="no_payment"}`. Its query runs untraced (`telemetry.WithoutTracing`), like the
outbox poll. Orders that have a payment are left to payment-service's outcome events; if that event never
arrives, the order stays `pending`.

In normal operation almost every cancellation comes from `PaymentFailedHandler`: the customer abandoned the
Mollie checkout, or the payment expired or failed. The sweeper only cleans up orders that could never be paid.

## Migrations

`001_create_outbox_events` (built in from day one — order-service's outbox isn't a later retrofit like
restaurant-service's, so it has to be numbered `001`, not last) → `002_create_customers` →
`003_create_restaurants` → `004_create_pizzas` → `005_create_pizza_prices` → `006_create_topping_prices` →
`007_create_geocode` → `008_create_carts` → `009_create_cart_items` → `010_create_orders` (FK to
`restaurants`; `CHECK (total = subtotal + delivery_fee)`; partial unique index on `payment_id WHERE payment_id
IS NOT NULL`) → `011_create_order_items` (FK to `orders` `ON DELETE CASCADE`; no FK on `pizza_id`/`size_id` —
those read-model rows can be hard-deleted on archive).

## Testing

Same shape as restaurant-service: `tests/` mirrors `internal/`, integration-style against real Postgres via
`compose.test.yaml` (`pg-order-test`, `migrate-order-test`, `order-test`), `tests/testutil/db.go` +
`TruncateTables`, `tests/infrastructure/db/fixtures/*.go` for seed data. Application-layer commands/queries
that don't need real transactional behavior (`AddItem`, `UpdateItemQuantity`, `RemoveItem`, `GetCart`,
`GetOrder`, `ListMyOrders`, `ListRestaurantOrders`, `MarkReady`, `Complete`) use
`tests/testutil.Mock*Repository` fakes — `MockOrderRepository` also records each list call's cursor/limit
so the keyset pagination logic (limit+1/trim/next-cursor) is verifiable without a real database; any
command/handler using `db.Transaction`/`WithTx` (`Checkout`, `PaymentSucceededHandler`,
`PaymentFailedHandler`) uses real repositories throughout against real Postgres, with only genuinely
external dependencies (`Geocoder`, `PaymentProvider`) faked locally in their own test files — a fake can't
validate real transactional/rollback behavior. The gRPC client itself
(`tests/infrastructure/payment/grpc_client_test.go`) is tested via `google.golang.org/grpc/test/bufconn`
against a small in-memory `pb.PaymentServiceServer` stub — no network listener — and the
circuit breaker (`tests/infrastructure/payment/circuit_breaker_test.go`) against a local fake
`PaymentProvider`, no gRPC involved.

A new endpoint or handler change is also verified live — booting the real `air`-reload dev container and
`curl`-ing the happy path plus the main error paths (not-found, validation failure, missing/wrong auth) —
before being considered done. This caught a real bug once already: a mocked test suite can pass while broken
if the mock's own zero-value default happens to match the code's own wrong assumption about a dependency's
contract (see the read-model bug above for a related but distinct case — a schema/ORM interaction, not an
HTTP one).
