<div align="center">
  <img src="docs/images/logo.svg" alt="Go Microservices Saga logo" width="112" height="112">
  <h1>Go Microservices Saga</h1>

  <p>
    <img src="https://img.shields.io/badge/Go-stdlib%20net%2Fhttp-00ADD8?logo=go&logoColor=white" alt="Go">
    <img src="https://img.shields.io/badge/RPC-gRPC%20%2B%20Buf-244C5A" alt="gRPC + Buf">
    <img src="https://img.shields.io/badge/Messaging-NATS%20JetStream-27AAE1" alt="NATS JetStream">
    <img src="https://img.shields.io/badge/DB-PostgreSQL-336791?logo=postgresql&logoColor=white" alt="PostgreSQL">
    <img src="https://img.shields.io/badge/Auth-Ed25519%20JWT-4B5563" alt="Ed25519 JWT">
    <img src="https://img.shields.io/badge/Observability-OpenTelemetry%20%2B%20LGTM-6D28D9" alt="OpenTelemetry + LGTM">
  </p>

  <p>
    <a href="#run-it-locally">Run locally</a> ·
    <a href="#services-and-api">Services &amp; API</a> ·
    <a href="#observability">Observability</a> ·
    <a href="#check-a-change">Checks</a> ·
    <a href="#documentation">Docs</a>
  </p>
</div>

Seven Go microservices built on the standard library `net/http` implementing an event-driven e-commerce saga from cart
checkout to parcel delivery. Services communicate synchronously over gRPC when an immediate answer is required and
asynchronously through NATS JetStream with a transactional outbox for domain events.

Each service owns its own PostgreSQL database, validates Ed25519-signed JWTs, returns RFC 9457 `application/problem+json`
errors, and propagates OpenTelemetry traces across HTTP, gRPC, PostgreSQL, and NATS. The codebase follows
[golang-standards/project-layout](https://github.com/golang-standards/project-layout) and hexagonal (ports and adapters)
boundaries.

```mermaid
flowchart LR
    you([you]) --> cart & order
    cart -->|gRPC, your JWT| order
    order -->|gRPC| inventory & customer
    order -.->|"orders.*"| inventory & payment & shipping & notification
    inventory -.->|"stock reserved / rejected"| order & payment
    payment -.->|"payment succeeded / failed / refunded"| order & inventory & shipping
    shipping -.->|"shipped / delivered"| order
    notification -->|gRPC| customer
```

## Run it locally

You need Go and Docker with Compose.

1. Generate Ed25519 signing keys, build images, and start all seven services alongside PostgreSQL, NATS JetStream, and Grafana LGTM:

   ```bash
   make up                 # use ORDER_PORT=8090 make up if port 8080 is busy
   ```

2. Run the end-to-end shopping smoke test and open the Grafana dashboard (`admin` / `admin`):

   ```bash
   make smoke              # or ROUNDS=20 make smoke
   open http://localhost:3000/d/microservice-overview
   ```

3. Walk through a manual checkout (tokens come from `cmd/tokengen`, standing in for an external IdP):

   ```bash
   TOKEN=$(make -s token SUB=alice)
   ADMIN=$(make -s token SUB=ops ROLES=admin)
   auth=(-H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json')

   # 1. Create a profile with a shipping address
   curl -s -X PUT localhost:8083/v1/customers/me "${auth[@]}" \
     -d '{"name":"Alice","email":"alice@example.com","shipping_address":{"name":"Alice","line1":"1 Main St","city":"Berlin","postal_code":"10115","country":"DE"}}'

   # 2. Create a coupon (admin) and populate a cart
   curl -s -X POST localhost:8080/v1/coupons -H "Authorization: Bearer $ADMIN" \
     -d '{"code":"SAVE10","percent_off":10,"expires_at":"2099-01-01T00:00:00Z","max_redemptions":100}'
   curl -s -X PUT localhost:8084/v1/cart/items/prod-keyboard "${auth[@]}" -d '{"quantity":1}'
   curl -s -X PUT localhost:8084/v1/cart/coupon "${auth[@]}" -d '{"code":"save10"}'

   # 3. Checkout (202 PENDING -> AWAITING_PAYMENT -> CONFIRMED -> SHIPPED -> DELIVERED)
   ORDER=$(curl -s -X POST localhost:8084/v1/cart/checkout "${auth[@]}" | sed -E 's/.*"order_id":"([^"]+)".*/\1/')
   watch -n1 "curl -s localhost:8080/v1/orders/$ORDER -H 'Authorization: Bearer $TOKEN'"
   ```

4. Stop the stack (or wipe volumes with `make reset-db`):

   ```bash
   make down
   ```

To run one service locally without Docker (in-memory repository, no messaging), run `make run-<service>`.

## Services and API

| Service | Ports | Role & endpoints |
|---|---|---|
| **order** | `8080` (gRPC `9090`) | Order state machine (`PENDING` → `AWAITING_PAYMENT` → `CONFIRMED` → `SHIPPED` → `DELIVERED`, or `FAILED` / `CANCELLED`), coupons. `POST /v1/orders` (202, optional `Idempotency-Key`), `GET /v1/orders/{id}`, `POST /v1/orders/{id}/cancel`, `POST/GET /v1/coupons`. |
| **inventory** | `8081` (gRPC `9091`) | Catalogue and stock reservations (all lines or none), compensation releases, low-stock alerts. `GET /v1/products`, `GET /v1/products/{id}`, `POST /v1/products`. |
| **payment** | `8085` | Charges once stock is reserved and refunds cancellations (fake processor declines above $1000). `GET /v1/payments?order_id=`. |
| **shipping** | `8086` | Courier simulator that packs, ships (with tracking number), and delivers paid orders. `GET /v1/shipments?order_id=`. |
| **cart** | `8084` | Per-customer basket with expiry; checkout relays the caller's JWT over gRPC to `order`. `GET/DELETE /v1/cart`, `PUT /v1/cart/items/{product_id}`, `PUT /v1/cart/coupon`, `POST /v1/cart/checkout`. |
| **customer** | `8083` (gRPC `9093`) | Customer profiles and shipping addresses. `GET/PUT /v1/customers/me`, `GET /v1/customers/{id}`. |
| **notification** | `8082` | Consumes every stream to record customer updates and admin low-stock alerts. `GET /v1/notifications`, `GET /v1/notifications/admin`. |

Every service exposes `GET /healthz` and `GET /readyz`. Seeded products are `prod-keyboard` ($129.99, qty 25),
`prod-mouse` ($49.99, qty 50), and `prod-monitor` ($399.99, qty 5). Ready-made HTTP and gRPC requests live in
[`test/http/api.http`](test/http/api.http) and [`test/http/grpc.sh`](test/http/grpc.sh).

## Observability

| Pillar | Where |
|---|---|
| **Traces** | Grafana → Explore → Tempo (or "Recent order traces" on the dashboard): one trace spans all seven services across HTTP, gRPC, PostgreSQL, and NATS. |
| **Metrics** | Grafana dashboard "Microservice overview": business KPIs, saga durations/failures by reason, HTTP/gRPC latency, DB pools, outbox lag, and consumer backlog. |
| **Logs** | Grafana → Explore → Loki, or `make logs`. Every request and message log line includes `trace_id`. |

Inspect NATS JetStream consumers directly at `http://localhost:8222/jsz?consumers=true`.

## Project layout

```text
api/proto/                    gRPC contracts (inventory, customer, order) and events/v1 streams
pkg/pb/                       generated Go protobuf code
cmd/<service>/                service entrypoints; cmd/tokengen/ dev JWT issuer
internal/<service>/           hexagonal core/{domain,port,service}, adapters, config, composition root
internal/pkg/                 outbox, natsx, events, worker, auth, postgres, telemetry, httpx, grpcx
test/e2e/                     in-process 7-service + embedded NATS end-to-end suite
deployments/                  Docker Compose, Postgres per-service roles, NATS ACLs, Grafana provisioning
```

## Check a change

```bash
make test               # unit + adapter + e2e tests with -race (embedded NATS, no Docker needed)
make test-integration   # same plus PostgreSQL repository tests (starts db container)
make proto              # regenerate protobufs after editing api/proto/**.proto (requires make tools)
make cover              # generate coverage.html
```

## Documentation

- [docs/architecture.md](docs/architecture.md): saga choreography and compensations, state machines, transactional outbox, delivery guarantees, token relay, interface catalogue, and observability
- [api/proto/](api/proto/): gRPC service definitions and JetStream event schemas
- [test/http/api.http](test/http/api.http) and [test/http/grpc.sh](test/http/grpc.sh): ready-made REST and gRPC request scripts
