# Observability

How the platform can be watched from the outside: what it records, how those records travel and are stored,
how they connect to each other, and how the system behaves when the observability stack itself is missing.
This is the overview; each signal has its own reference:

- [observability/traces.md](observability/traces.md): spans, propagation across HTTP, gRPC, the outbox and
  RabbitMQ, the instrumentation helpers.
- [observability/metrics.md](observability/metrics.md): metric sources, names and labels, dashboards, business
  metrics, PromQL.
- [observability/logs.md](observability/logs.md): `logobs`, log fields, Loki, correlation with traces.
- [observability/alerts.md](observability/alerts.md): Grafana alert rules and what to check when one fires.

## What it answers

| Question | Signal | Where |
|---|---|---|
| Is an API failing or slow, and on which route? | HTTP server metrics, Traefik metrics | Service RED and Traefik Overview dashboards, [alerts](observability/alerts.md#api-5xx-share) |
| Why did this request fail? | the request's trace, its log lines by `trace_id` | Grafana Explore → Tempo / Loki |
| Did an event reach its consumers, and how long did the outbox hold it? | producer and consumer spans in the request's trace | Tempo |
| Is a consumer failing or behind? | span metrics per event, queue depth and consumers, DLQ contents | Service RED workers row, RabbitMQ Overview, [alerts](observability/alerts.md#messages-in-a-dlq) |
| Is a database reachable and how busy is it? | `pg_*` from postgres-exporter, GORM pool metrics | Postgres Overview, [alerts](observability/alerts.md#database-unreachable) |
| How many orders were placed, confirmed, cancelled and completed, and how long did they take? | business counters and the completion histogram | Business Overview |
| Are payments failing, and why? | `payments_failed_total` by reason | Business Overview, [alerts](observability/alerts.md#payment-failure-share) |

## Signals at a glance

| Signal | Produced by | Transport | Stored in | Kept for |
|---|---|---|---|---|
| Traces | Traefik, every `<svc>-api` and `<svc>-worker` | OTLP → Collector | Tempo | 24 hours |
| Metrics, pushed | Traefik, every `<svc>-api` and `<svc>-worker`, Tempo's metrics-generator | OTLP → Collector → remote write; Tempo remote write | Prometheus | 15 days |
| Metrics, scraped | RabbitMQ, postgres-exporter, Prometheus itself | Prometheus scrape, every 15 s | Prometheus | 15 days |
| Logs | every `<svc>-api` and `<svc>-worker` through `logobs` | stdout, and OTLP → Collector | Loki | until the volume is removed |
| Alerts | Grafana rules over Prometheus | evaluated every minute | Grafana | n/a |

Traefik sends traces and metrics but no logs. Every service also writes its log lines to stdout, whether or
not the observability stack runs.

## Architecture

```mermaid
flowchart LR
  subgraph APP["App stack — compose.yaml"]
    TRAEFIK["Traefik"]
    API["6 × &lt;svc&gt;-api"]
    WORKER["7 × &lt;svc&gt;-worker"]
    RMQ(["RabbitMQ\n:15692 metrics"])
    PG[("5 × Postgres")]
  end

  subgraph OBS["Observability stack — compose.observability.yaml"]
    COL["OTel Collector\n:4317 gRPC, :4318 HTTP"]
    TEMPO[("Tempo")]
    PROM[("Prometheus")]
    LOKI[("Loki")]
    PGX["postgres-exporter"]
    GRAF["Grafana\ndashboards, alerts"]
  end

  TRAEFIK -->|"traces, metrics\nOTLP/HTTP"| COL
  API -->|"traces, metrics, logs\nOTLP/gRPC"| COL
  WORKER -->|"traces, metrics, logs\nOTLP/gRPC"| COL
  COL -->|traces| TEMPO
  COL -->|"metrics, remote write"| PROM
  COL -->|"logs, OTLP/HTTP"| LOKI
  TEMPO -->|"span metrics, remote write"| PROM
  PROM -->|scrape| RMQ
  PROM -->|scrape| PGX
  PGX -->|"probe, one per database"| PG
  GRAF --> TEMPO
  GRAF --> PROM
  GRAF --> LOKI
```

The 6 APIs are identity, restaurant, order, payment, customer and search; the 7 workers are those services'
own workers (search's included) plus notification-worker. The observability stack is a separate Compose
project joined to the app stack's `backend` and `internal` networks, so it can be started, stopped or wiped
without touching the app. Ports: Grafana `3000`, Prometheus `9090`, Loki `3100`, Tempo `3200`, Collector
`4317`/`4318`.

```bash
docker compose up -d                                   # app stack (creates the shared networks)
docker compose -f compose.observability.yaml up -d     # Collector, Tempo, Prometheus, Loki, Grafana, exporter
```

## Design decisions

- **OpenTelemetry end to end, one Collector in front of every backend.** Services only know
  `OTEL_EXPORTER_OTLP_ENDPOINT`; which backend stores what is the Collector's configuration
  (`observability/otel-collector-config.yaml`). Swapping Tempo, Prometheus or Loki for a hosted backend
  changes that file, not the services.
- **One setup call per binary.** `shared/telemetry.Init` installs the global tracer, meter and logger
  providers and the W3C propagator, with a distinct service name per binary (`<svc>-api`, `<svc>-worker`).
  Instrumentation comes from `shared/telemetry/...` subpackages (Gin, GORM, gRPC, Elasticsearch, AMQP), so
  each service imports only what it uses. `shared/telemetry` and `shared/logobs` are part of the narrow
  infrastructure-only exception to "no shared Go code between services".
- **A request is one trace, including the events it raises.** Trace context travels in HTTP and gRPC headers,
  is stored on each outbox row (`outbox_events.trace_context`) in the same transaction as the business write,
  and is carried in AMQP headers to the consumer. The outbox delay shows up as a gap inside the trace, not as
  a break. See [Propagation](observability/traces.md#propagation).
- **A callback from outside starts its own trace, linked to its cause.** The Mollie webhook is a new request
  that can arrive late or more than once, so it gets its own trace with a span link to the checkout that
  created the payment, rather than being forced under it. See [The Mollie
  webhook](observability/traces.md#the-mollie-webhook-a-span-link-not-a-parent).
- **Logs and traces share one key.** Every log line written with a context carries `trace_id` and `span_id`;
  Grafana links a span to its logs and a log line to its trace. See [Correlation with
  traces](observability/logs.md#correlation-with-traces).
- **Low cardinality by rule.** Metric labels and span names use route templates, fixed routing keys,
  fulfillment types and failure reasons, never an order, user or restaurant ID. Loki indexes only
  `service_name`; everything else is structured metadata.
- **Business metrics count committed facts.** Counters are recorded in the application layer after the state
  change commits, so a redelivered event, a webhook retry or a lost concurrent status change counts nothing.
  See [Business metrics](observability/metrics.md#business-metrics).
- **Background polling is not traced.** The outbox poll and order-worker's unpaid-order sweeper run their
  queries under `telemetry.WithoutTracing`, so polling itself produces no traces. The work they trigger is
  traced (an outbox row's publish joins the trace that wrote it); the sweeper's cancellations are visible only
  in its log lines and `orders_cancelled_total{source="no_payment"}`.
- **Alerts measure symptoms, and no traffic isn't a fault.** Rules watch error shares, latency, queues, DLQs,
  payment failures and database reachability; traffic-based rules treat no data as OK, the database rule
  treats it as a fault. See [alerts.md](observability/alerts.md#setup).

## Following one order

What the platform records as one order moves through it:

1. **Checkout** (`POST /orders`): one trace from Traefik's root span through order-api's server span, its
   queries, the gRPC `CreatePayment` client span and payment-api's server span, which stores the trace context
   on the new payment row. `orders_placed_total` increments once the order commits.
2. **Payment outcome**: Mollie calls `POST /webhooks/mollie`. That request is a new trace linked to the
   checkout. payment-api marks the payment and writes `payment.succeeded`/`payment.failed` to its outbox;
   `payments_succeeded_total` or `payments_failed_total{reason}` increments.
3. **Confirmation**: payment-worker publishes the event (producer span), order-worker consumes it (consumer
   span), confirms the order and writes `order.confirmed` to its own outbox; `orders_confirmed_total`
   increments. order-worker publishes it, and notification-worker's consumer span, which sends the email,
   joins the same webhook trace.
4. **Kitchen**: the owner's `ready` and `complete` calls are separate requests with their own traces.
   `orders_completed_total` and the placed-to-completed histogram record the completion.
5. **No payment at all**: if checkout committed the order but never attached a payment, order-worker's sweeper
   cancels it after 10 minutes. No trace; a warning log line per order and
   `orders_cancelled_total{source="no_payment"}`.

A failed payment ends at step 3 instead: order-worker cancels the order and records
`orders_cancelled_total{source="payment_failed"}`.

## Behaviour when observability is missing or degraded

- **Backends down.** If the Collector, Tempo, Prometheus or Loki is stopped, the SDK logs export errors and
  drops what it can't send; services keep serving. Stdout logs are unaffected.
- **Setup errors stop the binary.** All 13 binaries exit at startup if `telemetry.Init` returns an error,
  which happens on configuration errors such as a missing service name, not on an unreachable Collector.
- **Delay.** Pushed metrics are exported every 60 seconds, so dashboards lag by up to a minute and every
  `rate()` on them uses at least a `[5m]` window. See [Freshness](observability/metrics.md#freshness).
- **Data lost on dev restarts.** air kills the dev processes instead of signalling them, so their last
  buffered spans, metrics and logs aren't flushed; the prod image flushes on SIGTERM.
- **Alerts with nothing to evaluate.** If Prometheus or the Collector stops, most rules see no data and treat
  it as OK; only the database rule turns that into a firing alert.
- **Stopped profiles look like faults.** In dev, a database or worker whose Compose profile isn't started
  shows as unreachable or as a queue without consumers. See [In dev](observability/alerts.md#in-dev).

## Health probes

Separate from telemetry: every API and worker serves `GET /healthz/liveness` and `GET /healthz/readiness` for
the container runtime. Readiness checks only what that process holds a live connection to: its database,
Elasticsearch for search, a worker's RabbitMQ connections. The probes aren't routed through Traefik; the API
probes are traced, and the HTTP dashboard panels and alerts exclude them. See
[worker-lifecycle.md](worker-lifecycle.md#why-this-exists-health-probes).

## Known gaps

The main ones, each described in its own doc:

- **Alerts aren't delivered anywhere:** no contact point is configured.
  ([alerts.md](observability/alerts.md#known-gaps))
- **Mollie API calls aren't traced:** the gateway's plain `http.Client` emits no client spans.
  ([traces.md](observability/traces.md#known-behaviour-and-gaps))
- **Exemplars are configured but not stored**, so metrics can't jump to a trace.
  ([metrics.md](observability/metrics.md#known-gaps))
- **No log redaction**, and GORM's own logger bypasses `logobs`. ([logs.md](observability/logs.md#known-gaps))
- **The observability stack doesn't monitor itself:** no metrics or alerts for the Collector, Tempo, Loki or
  Prometheus. ([metrics.md](observability/metrics.md#known-gaps))
