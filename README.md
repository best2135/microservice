# Go microservices: an e-commerce saga

Seven Go microservices built on the **standard library `net/http`**: an
online shop where an order travels from cart to doorstep through an
**event-driven saga**. Clients enter through one **API gateway** that serves
the REST APIs and a **GraphQL** API over all of them, with **live
subscriptions** that push each step of an order as it happens. Services talk **synchronously over gRPC** when they
need an answer now and **asynchronously through NATS JetStream** (pub/sub,
background workers) when they only announce facts. Each has its own
**PostgreSQL** database, the APIs use **JWT authentication**, and
**OpenTelemetry** traces a single order across all seven, from the click to
the parcel's delivery. The code follows the
[golang-standards/project-layout](https://github.com/golang-standards/project-layout)
and a **hexagonal (ports and adapters)** architecture.

```mermaid
flowchart LR
    you([web / mobile]) -->|"REST, GraphQL, WebSocket"| gateway
    gateway --> cart & order & others["inventory, customer, payment,<br/>shipping, notification"]
    order -.->|"events (live updates)"| gateway
    cart -->|gRPC, your JWT| order
    order -->|gRPC| inventory & customer
    order -.->|"orders.*"| inventory & payment & shipping & notification
    inventory -.->|"stock reserved / rejected"| order & payment
    payment -.->|"payment succeeded / failed / refunded"| order & inventory & shipping
    shipping -.->|"shipped / delivered"| order
    notification -->|gRPC| customer
```

| Service | Port | What it does |
|---|---|---|
| **gateway** | 8000 | The public entry point. Proxies `/v1/*` to the owning service; `/graphql` answers queries across services in one round trip and streams `orderUpdated` live. Checks tokens, rate-limits (per user, or per IP), CORS. Owns no data. |
| **order** | 8080 (gRPC 9090) | Places orders, runs the order state machine, applies **coupons**. Placing returns `202 PENDING`; the saga does the rest. |
| **inventory** | 8081 (gRPC 9091) | Catalogue and stock. Reserves per order (all lines or none), releases on cancel or payment failure, raises **low-stock alerts**. |
| **payment** | 8085 | Charges once stock is reserved, refunds cancellations. The card processor is a fake that declines above $1000. |
| **shipping** | 8086 | A **courier simulator** packs, ships (tracking number) and delivers paid orders. |
| **cart** | 8084 | A basket per customer; checkout places the order through order's gRPC API *as you* (token relay). Idle carts expire. |
| **customer** | 8083 (gRPC 9093) | Profiles and shipping addresses. No address, no order. |
| **notification** | 8082 | Hears every stream and writes to the customer at each step that matters, plus admin alerts. |

**[docs/architecture.md](docs/architecture.md)** explains the design with
diagrams: the saga and its compensations, the state machines, the outbox,
delivery guarantees, token relay, the interface catalogue, error mapping,
observability and testing.

## Quick start

```bash
make test               # unit + adapter + e2e tests with -race (no Docker: NATS runs in-process)
make test-integration   # same, plus the Postgres tests (starts the db container)
make up                 # creates signing keys, builds images, starts everything
make smoke              # a whole shopping trip, many times (ROUNDS=20 make smoke)
open http://localhost:3000/d/microservice-overview   # admin / admin
make down               # data is kept in volumes; make reset-db wipes Postgres and NATS
```

If port 8080 is already in use: `ORDER_PORT=8090 make up` and `ORDER_PORT=8090 make smoke`.

## A shopping trip

Everything goes through the gateway on `localhost:8000`.

```bash
TOKEN=$(make -s token SUB=alice)
ADMIN=$(make -s token SUB=ops ROLES=admin)
auth=(-H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json')
GW=localhost:8000

# 1. a profile with an address (orders ship there)
curl -s -X PUT $GW/v1/customers/me "${auth[@]}" -d '{"name":"Alice","email":"alice@example.com",
  "shipping_address":{"name":"Alice","line1":"1 Main St","city":"Berlin","postal_code":"10115","country":"DE"}}'

# 2. a coupon (admin) and a cart
curl -s -X POST $GW/v1/coupons -H "Authorization: Bearer $ADMIN" \
  -d '{"code":"SAVE10","percent_off":10,"expires_at":"2099-01-01T00:00:00Z","max_redemptions":100}'
curl -s -X PUT $GW/v1/cart/items/prod-keyboard "${auth[@]}" -d '{"quantity":1}'
curl -s -X PUT $GW/v1/cart/coupon "${auth[@]}" -d '{"code":"save10"}'

# 3. checkout: 202, PENDING, Location: /v1/orders/<id>
ORDER=$(curl -s -X POST $GW/v1/cart/checkout "${auth[@]}" | sed -E 's/.*"order_id":"([^"]+)".*/\1/')

# 4. watch it move, live (server-sent events; a browser would use the WebSocket)
curl -sN $GW/graphql "${auth[@]}" -H 'Accept: text/event-stream' \
  -d '{"query":"subscription { orderUpdated(id: \"'$ORDER'\") { status payment { status } shipment { status trackingNumber } } }"}'
#   PENDING → AWAITING_PAYMENT → CONFIRMED → SHIPPED → DELIVERED (3 s per courier step)

# 5. the whole story in one request, gathered from five services
curl -s $GW/graphql "${auth[@]}" -d '{"query":"{ order(id: \"'$ORDER'\") { status totalCents
  items { name product { stock } } payment { status } shipment { trackingNumber } notifications { message } } }"}'
```

Or open the GraphQL IDE at <http://localhost:8000/playground>, add the header
`{"Authorization": "Bearer <token>"}`, and explore the schema.

Ready-made requests for every endpoint: [`test/http/api.http`](test/http/api.http)
(VS Code REST Client / JetBrains HTTP client). gRPC: [`test/http/grpc.sh`](test/http/grpc.sh).

## Authentication

The REST APIs expect `Authorization: Bearer <token>`. Tokens are Ed25519-signed
JWTs. `make keys` creates the key pair in `deployments/secrets/` (gitignored),
and the services only get the public key. `make token SUB=alice [ROLES=admin]
[TTL=24h]` mints one. `cmd/tokengen` stands in for an identity provider
(Keycloak, Auth0...); point `AUTH_PUBLIC_KEY_FILE`/`AUTH_ISSUER`/`AUTH_AUDIENCE`
at a real one and nothing else changes.

## API

Through the gateway (`localhost:8000`):

| Path | |
|---|---|
| `/v1/*` | The REST APIs below, proxied unchanged to the owning service. Anything else (the services' `/readyz`, ...) isn't routed. |
| `/graphql` | GraphQL: queries and mutations over `POST`; the `orderUpdated` subscription over WebSocket (`graphql-transport-ws`, token in `connection_init`) or SSE (`Accept: text/event-stream`). Schema: [`schema.graphqls`](internal/gateway/adapter/graphql/schema.graphqls). Errors carry `extensions.code` (`UNAUTHENTICATED`, `NOT_FOUND`, `CONFLICT`, ...). |
| `/playground` | GraphQL IDE (development; `GRAPHQL_PLAYGROUND=false` turns it off) |

`429 Too Many Requests` (with `Retry-After`) past 20 requests/s per user,
or per IP for anonymous callers, in bursts of up to 40.

The services' REST APIs:

| Service | Endpoints |
|---|---|
| order | `POST /v1/orders` (202; optional `Idempotency-Key` header), `GET /v1/orders` (yours, newest first; `?limit=`), `GET /v1/orders/{id}`, `POST /v1/orders/{id}/cancel` (until shipped), `POST/GET /v1/coupons` (admin) |
| cart | `GET /v1/cart`, `PUT /v1/cart/items/{product_id}` `{quantity}` (0 removes), `PUT /v1/cart/coupon` `{code}`, `DELETE /v1/cart`, `POST /v1/cart/checkout` (202) |
| inventory | `GET /v1/products`, `GET /v1/products/{id}` (public), `POST /v1/products` (admin) |
| customer | `GET/PUT /v1/customers/me`, `GET /v1/customers/{id}` (own or admin) |
| payment | `GET /v1/payments?order_id=` |
| shipping | `GET /v1/shipments?order_id=` |
| notification | `GET /v1/notifications` (admins may add `?customer_id=`), `GET /v1/notifications/admin` (low-stock alerts) |
| all | `GET /healthz`, `GET /readyz` |

Seeded products: `prod-keyboard` ($129.99, 25), `prod-mouse` ($49.99, 50),
`prod-monitor` ($399.99, 5: three of them get declined, six are out of stock).

Errors are [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457)
`application/problem+json`. gRPC contracts: [`api/proto`](api/proto);
events: [`api/proto/events/v1`](api/proto/events/v1).

### Order statuses

`PENDING` → `AWAITING_PAYMENT` → `CONFIRMED` → `SHIPPED` → `DELIVERED`, or
`FAILED` (`failure_reason`: `out_of_stock`, `payment_declined`) or
`CANCELLED`. See the state diagram in the architecture doc.

## Project layout

```
api/proto/                    contracts: inventory, customer, order (gRPC), events/v1 (one file per stream)
pkg/pb/                       generated Go code
cmd/<service>/                main packages: config, connections, signals, lifecycle
cmd/tokengen/                 dev token issuer
internal/gateway/             the API gateway:
  core/                         read model, live order watcher, rate limiter (stdlib only)
  adapter/                      edge (auth, rate limit, CORS), proxy, graphql (gqlgen), shopclient, orderevents
internal/<service>/           order, inventory, payment, shipping, cart, customer, notification:
  core/{domain,port,service}    the hexagon's inside (stdlib only)
  adapter/...                   httpapi, grpcserver, grpcclient, eventconsumer, eventcodec,
                                repository/{memory,postgres,repotest}, and service-specific ones
  config/, app/                 env → config; composition root (reused by e2e tests)
internal/pkg/                 shared platform:
  outbox/ (+ pgoutbox/)         transactional outbox: stores, relay worker
  natsx/ (+ natstest/)          NATS publisher, consumer worker pool; embedded server for tests
  events/                       stream and subject names
  worker/                       timer-driven background jobs
  auth/ (+ authtest/)           JWT verification, middleware; gRPC interceptors live in grpcx/
  postgres/ (+ pgtest/)         instrumented pools, migrations, health; throwaway schemas for tests
  telemetry/ httpx/ grpcx/ lifecycle/ env/ id/ clock/
test/e2e/                     all seven services + the gateway + embedded NATS in one process
test/http/                    .http request collection, grpcurl script
build/package/Dockerfile      multi-stage → distroless, non-root (one image per service)
deployments/                  compose, Postgres init (db + role per service), NATS (user per service), Grafana
scripts/                      smoke test, dashboard generator
docs/                         architecture
```

## Observability

| Pillar | Where |
|---|---|
| **Traces** | Grafana → Explore → Tempo, or the dashboard's "Recent order traces". One checkout is one trace across all seven services, through gRPC, Postgres and NATS, ending with the courier's delivery. |
| **Metrics** | Dashboard "Microservice overview": business, **saga** (failures by reason, saga duration, payment provider, courier, conflicts), HTTP, gRPC, database, messaging (outbox lag, consumer backlog). |
| **Logs** | Grafana → Explore → Loki, or `make logs`. Every line in a request or message context carries `trace_id`. |

NATS state: `http://localhost:8222/jsz?consumers=true`.

## Configuration

Common to every service: `HTTP_ADDR`, `DATABASE_URL` (empty: in-memory),
`NATS_URL`/`NATS_USER`/`NATS_PASSWORD` (empty: no messaging),
`AUTH_PUBLIC_KEY_FILE` (**required**), `AUTH_ISSUER`, `AUTH_AUDIENCE`,
`OTEL_EXPORTER_OTLP_ENDPOINT`, `LOG_LEVEL`, `SHUTDOWN_TIMEOUT`,
`SERVICE_NAME`, `SERVICE_VERSION`, `ENVIRONMENT`.

| Service | Specific settings (defaults) |
|---|---|
| order | `GRPC_ADDR` (:9090), `INVENTORY_GRPC_ADDR` (localhost:9091), `CUSTOMER_GRPC_ADDR` (localhost:9093), `INVENTORY_TIMEOUT`/`CUSTOMER_TIMEOUT` (2s) |
| inventory | `GRPC_ADDR` (:9091) |
| customer | `GRPC_ADDR` (:9093) |
| payment | `FAKE_PAYMENT_DECLINE_OVER_CENTS` (100000), `FAKE_PAYMENT_FAILURE_RATE` (0; 0.1 in compose), `FAKE_PAYMENT_LATENCY` |
| shipping | `SHIPPING_STEP_DELAY` (10s; 3s in compose) |
| cart | `INVENTORY_GRPC_ADDR`, `ORDER_GRPC_ADDR` (localhost:9090), `CALL_TIMEOUT` (3s), `CART_TTL` (24h), `CART_EXPIRY_INTERVAL` (1m), `ORDERS_PUBLIC_URL` |
| notification | `CUSTOMER_GRPC_ADDR`, `CUSTOMER_TIMEOUT` |
| gateway | `ORDER_URL` ... `SHIPPING_URL` (the services' base URLs), `INVENTORY_GRPC_ADDR`, `RATE_LIMIT_RPS` (20; 0 = off), `RATE_LIMIT_BURST` (40), `CLIENT_IP_HEADER` (behind a load balancer: `X-Forwarded-For`), `CORS_ALLOWED_ORIGINS` (http://localhost:5173), `GRAPHQL_INTROSPECTION`/`GRAPHQL_PLAYGROUND` (true), `GRAPHQL_COMPLEXITY_LIMIT` (1000), `REQUEST_TIMEOUT` (30s), `LIVE_SETTLE` (500ms), `LIVE_RESYNC_INTERVAL` (5s), `LIVE_MAX_DURATION` (30m) |

## Run without Docker

`make run-<service>` runs one service locally with in-memory storage and no
messaging (it logs a warning). For the saga you need NATS and the right
`NATS_USER`/`NATS_PASSWORD` per service (see `deployments/nats/nats.conf`);
`make db-up` and `docker compose -f deployments/docker-compose.yml up -d nats`
start the infrastructure alone. Docker is the easier way to run all seven.

## Development

```bash
make tools       # buf, protoc-gen-go, protoc-gen-go-grpc
make proto       # after editing api/proto/**.proto
make graphql     # after editing the gateway's schema.graphqls
make cover       # coverage.html
make dashboard   # after editing scripts/gen-dashboard.py
make psql        # SQL shell (DB=inventory make psql, etc.)
make help        # everything else
```

## Troubleshooting

**`401` on every request.** Tokens expire after an hour (`TTL=24h make token`).
After regenerating keys (`go run ./cmd/tokengen keygen -force`), restart the
stack and mint new tokens.

**An order stuck in PENDING or AWAITING_PAYMENT.** Check the dashboard's
consumer backlog, `curl -s localhost:8222/jsz?consumers=true`, and events
waiting in an outbox: `make psql`, then
`SELECT subject, created_at FROM outbox WHERE published_at IS NULL;`.

**Logs missing from Loki while metrics and traces work.** Loki refuses writes
when the disk holding Docker's data is over 90% full ("disk usage exceeded
threshold" in `LGTM_DEBUG=true make up` output). Free some disk space; that's
the real fix. For a throwaway local stack you can instead raise the limit:
copy `/otel-lgtm/loki-config.yaml` out of the image, add

```yaml
ingester:
  wal:
    disk_full_threshold: 0.99
```

and mount it over the original in `deployments/docker-compose.yml`.
