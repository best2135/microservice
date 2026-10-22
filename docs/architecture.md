# Architecture

This document explains **how the code is shaped and why**: the services and
how they talk, the hexagonal architecture, the API gateway, every interface
(port), the order saga and its compensations, delivery guarantees, authentication, error
translation, observability and testing.

The diagrams are [Mermaid](https://mermaid.js.org); GitHub, GitLab and most
editors render them.

---

## 1. The system

```mermaid
flowchart LR
    client([web / mobile / bots])
    gateway[gateway :8000<br/>REST proxy, GraphQL, live updates]

    subgraph sync [synchronous: REST + JWT, gRPC]
        cart[cart :8084]
        order[order :8080 / gRPC :9090]
        customer[customer :8083 / gRPC :9093]
        inventory[inventory :8081 / gRPC :9091]
        payment[payment :8085]
        shipping[shipping :8086]
        notification[notification :8082]
    end

    subgraph nats [NATS JetStream: one stream per producer]
        ORDERS[(ORDERS)]
        INVENTORY[(INVENTORY)]
        PAYMENTS[(PAYMENTS)]
        SHIPMENTS[(SHIPMENTS)]
        CARTS[(CARTS)]
    end

    client -->|"REST, GraphQL, WebSocket / SSE"| gateway
    gateway -->|"REST, as the caller"| cart & order & customer & inventory & payment & shipping & notification
    gateway -->|gRPC GetProducts, batched| inventory
    cart -->|gRPC PlaceOrder, relays the user's JWT| order
    cart -->|gRPC GetProducts| inventory
    order -->|gRPC GetProducts| inventory
    order -->|gRPC GetCustomer| customer
    notification -->|gRPC GetCustomer| customer

    order --> ORDERS
    inventory --> INVENTORY
    payment --> PAYMENTS
    shipping --> SHIPMENTS
    cart --> CARTS

    ORDERS -.-> inventory & payment & shipping & notification
    INVENTORY -.-> order & payment & notification
    PAYMENTS -.-> order & inventory & shipping & notification
    SHIPMENTS -.-> order & notification
    CARTS -.-> notification
    ORDERS & INVENTORY & PAYMENTS & SHIPMENTS -.->|plain subscription, live updates| gateway
```

Solid arrows are calls (the caller waits); dotted arrows are events (nobody
waits). Clients only ever talk to the gateway (§3); locally the services'
own ports are published too, for poking at one directly. Every service also has its own Postgres database, and everything
sends logs, metrics and traces to Grafana over OTLP.

| Service | Owns | Synchronous inbound | Publishes | Consumes |
|---|---|---|---|---|
| `order` | orders, coupons | REST (public); gRPC `PlaceOrder` (cart) | `orders.placed/confirmed/failed/cancelled` | stock reserved/rejected, payment succeeded/failed, shipped/delivered |
| `inventory` | products, stock, reservations | REST (catalogue); gRPC `GetProduct(s)` | `inventory.stock_reserved/stock_rejected/low_stock` | `orders.placed/cancelled`, `payments.failed` |
| `payment` | payments | REST (read) | `payments.succeeded/failed/refunded` | `orders.placed/cancelled`, `inventory.stock_reserved` |
| `shipping` | shipments | REST (tracking) | `shipments.shipped/delivered` | `orders.placed/cancelled/failed`, `payments.succeeded` |
| `cart` | carts | REST | `carts.expired` | — |
| `customer` | profiles, addresses | REST; gRPC `GetCustomer` | — | — |
| `notification` | sent messages | REST (read) | — | everything a customer (or admin) should hear about |
| `gateway` | nothing | REST, GraphQL, WebSocket, SSE (the only public entry point) | — | order, stock, payment and shipment events (plain subscription, no durable state) |

Two styles of communication, each where it fits:

- **Synchronous** when the caller needs the answer now. Placing an order
  needs prices and an address immediately, so order calls inventory and
  customer over gRPC and waits.
- **Asynchronous** when the caller only needs to announce a fact. "Order X
  was placed" needs no reply. Whoever cares reacts in their own time, and
  the producer doesn't even know who listens: notification and shipping were
  added without changing a line of order.

Each service owns its data. Nobody reads another service's tables; they ask
over gRPC or learn through events. Postgres enforces it (each role may only
connect to its own database, `deployments/postgres/init.sql`) and NATS
enforces it for messages (each service may publish only to its own stream,
`deployments/nats/nats.conf`).

---

## 2. Hexagonal architecture (ports and adapters)

The idea: **business logic sits in the middle and knows nothing about the
outside world.** HTTP, gRPC, NATS, databases and clocks are all "outside".
The core defines *interfaces* (ports) for what it needs. *Adapters*
implement those interfaces, or call into them.

```mermaid
flowchart LR
    subgraph driving [driving adapters: call the core]
        http[HTTP handler]
        grpcs[gRPC server]
        cons[NATS consumer]
        timer[timer worker]
    end
    subgraph core [core: domain + ports + services]
        direction TB
        svc[use cases]
        dom[domain: entities, state machines, rules]
        svc --> dom
    end
    subgraph driven [driven adapters: called by the core]
        repo[(repository + outbox)]
        client[gRPC clients]
        prov[payment provider, sender, clock]
    end
    http & grpcs & cons & timer --> svc
    svc --> repo & client & prov
```

A NATS consumer and a timer (shipping's courier, cart expiry) are just more
**driving adapters**: `inventory.ReserveForOrder` doesn't know whether a
REST call, a gRPC call or a NATS message invoked it. Publishing is a
**driven** concern hidden in the repository: the core says "save this and
these events"; the outbox gets them to NATS. No core imports NATS.

**The dependency rule:** imports always point *inward*. It's checked
mechanically:

```bash
go list -deps ./internal/{order,inventory,payment,shipping,cart,customer,notification}/core/... \
  | grep -E 'grpc|net/http|opentelemetry|nats|database/sql'   # → no output
```

### Package map (every service has this shape)

```
internal/<service>/
├── core/
│   ├── domain/      entities, state machines, rules, sentinel errors (stdlib only)
│   ├── port/        interfaces: driving (the service) + driven (repo, clients, clock)
│   └── service/     use cases, written against the ports
├── adapter/
│   ├── httpapi/          driving: REST, domain error → HTTP status
│   ├── grpcserver/       driving: gRPC, domain error → gRPC code
│   ├── eventconsumer/    driving: NATS message → use case, error → ack/retry/drop
│   ├── grpcclient/       driven: other services, gRPC code → domain error
│   ├── eventcodec/       domain event → protobuf outbox message
│   └── repository/
│       ├── memory/       driven: maps + outbox.Memory
│       ├── postgres/     driven: database/sql + pgoutbox + embedded migrations
│       └── repotest/     the contract both repositories must pass
├── config/          env → typed config
└── app/             composition root: wires adapters to the core; returns the
                     HTTP handler, gRPC server and background workers
cmd/<service>/main.go   process concerns only: config, connections, signals, lifecycle
```

`app` is separate from `cmd` so `test/e2e` can build **the exact production
wiring** of all seven services and run it in one process.

---

## 3. The API gateway

One public door. The gateway **owns no data and makes no business
decisions**; it does three jobs for clients (the web app, the Android app,
the ghost-shopper bots) and the edge chores every public API needs.

```mermaid
flowchart LR
    c([client]) --> cors[CORS] --> dl[deadline] --> lim[body limit] --> guard{"Guard:<br/>token valid?<br/>under the rate limit?"}
    guard -->|"401 / 429"| c
    guard -->|"/v1/*"| proxy[reverse proxy] --> owner[the owning service]
    guard -->|/graphql| gql[gqlgen resolvers] --> shop["shopclient: the services' REST APIs<br/>as the caller; products via gRPC, batched"]
    guard -->|"/graphql (WebSocket, SSE)"| sub[orderUpdated] --> watcher[Watcher] --> shop
    nats[(NATS events)] -.-> hub[live.Hub] -.-> watcher
```

| Job | How |
|---|---|
| **Route** | `/v1/orders` → order, `/v1/products` → inventory, … (`domain.Routes`). Nothing else is reachable: no service's `/readyz`, no internal endpoint. |
| **Compose** | One GraphQL query instead of five REST calls: an order page needs order, payment, shipping, notification and inventory. |
| **Push** | `orderUpdated` streams an order as the saga moves it, over WebSocket or server-sent events. No polling clients. |

**The edge (`adapter/edge`), in order:**

- **CORS** first, so browser preflights (which carry no token) are answered
  before anything can reject them. Only `CORS_ALLOWED_ORIGINS` get CORS
  headers. The same list gates WebSocket origins, against cross-site
  WebSocket hijacking.
- **Deadline**: a per-request read/write deadline. The `http.Server` itself
  has *no* `ReadTimeout`/`WriteTimeout`, because those also apply to
  hijacked WebSocket connections and SSE streams and would kill every live
  subscription after a few seconds. Streams get their deadlines cleared
  instead.
- **Body limit**: the same 1 MiB the services accept.
- **Guard**: a valid token puts the user in the context; no token passes
  anonymously (the catalogue is public, the services answer 401 for the
  rest); an invalid token is refused here with 401. The **rate limit**
  (token bucket, `core/ratelimit`) is keyed by user, or by client IP when
  anonymous, and bad tokens count against the IP first, so a flood of junk
  tokens is throttled like anything else.

**Why check tokens at the gateway when every service checks them too?**
Defence in depth. Junk stops at the edge and never costs a service anything,
and the rate limit needs to know who is calling. But the services stay
authoritative: the proxy forwards `Authorization` untouched and each service
verifies it again, so a bug in the gateway, or a request that bypasses it
inside the network, still meets a lock.

### REST: a reverse proxy

`httputil.ReverseProxy`, one per route, with the headers a gateway owns:

- `X-Forwarded-For` is set from the TCP peer. `Rewrite` (unlike the old
  `Director`) drops any the client sent, so it can't be spoofed.
- `X-Request-ID` and `traceparent` are carried on, so one trace runs from
  the client through the gateway into the service.
- An absolute `Location` pointing at an internal host
  (`http://order:8080/v1/orders/42`) is rewritten to a path the client can
  follow through the gateway.
- An unreachable service is a `502` with `Retry-After`, as problem JSON.

### GraphQL: one round trip instead of five

Schema-first with gqlgen: [`schema.graphqls`](../internal/gateway/adapter/graphql/schema.graphqls)
is the contract for the web and Android apps; `make graphql` regenerates the
executor. The GraphQL types are bound straight to the core's read model
(`core/domain`), even the enums, so resolvers return domain values.

```graphql
query OrderPage($id: ID!) {
  order(id: $id) {                         # order service
    status totalCents
    items { name product { stock } }       # inventory (gRPC, batched)
    payment { status }                     # payment service
    shipment { status trackingNumber }     # shipping service
    notifications { message }              # notification service
  }
}
```

- **Resolvers call the public REST APIs as the caller.** The gateway can't
  see or do anything the user couldn't, so authorization stays where the
  data is: someone else's order is `null` because the *order service* says
  404, not because the gateway knows the rule.
- **The N+1 problem and DataLoader.** 20 orders × 3 items asking for
  `product` would be 60 calls. gqlgen resolves those fields concurrently, so
  a per-response loader collects the IDs for 2 ms and makes **one**
  `GetProducts` call. Notifications are fetched once per response too.
  Loaders live for one response, so they double as a cache that can't go
  stale.
- **Null vs error.** "Not there (yet)" is `null`: a payment the payment
  service hasn't seen, an order that isn't yours. Failures are errors with
  `extensions.code` (`UNAUTHENTICATED`, `FORBIDDEN`, `NOT_FOUND`,
  `BAD_USER_INPUT`, `CONFLICT`, `UNAVAILABLE`), carrying the service's own
  message ("coupon used up"). Anything unexpected becomes `INTERNAL`
  "internal error"; the details are logged, never sent.
- **Limits.** A complexity limit refuses queries that would fan out too far.
  Introspection and the `/playground` IDE are switchable by environment.
- **Evolving the schema.** Add fields; never remove or rename one that
  shipped, deprecate it. A phone may run a months-old app.

### Live updates: `orderUpdated`

```mermaid
sequenceDiagram
    autonumber
    participant C as client
    participant W as gateway: Watcher
    participant H as live.Hub
    participant N as NATS
    participant S as services
    C->>W: subscribe orderUpdated(o1)<br/>(WebSocket: token in connection_init)
    W->>H: Subscribe(o1)
    W->>S: read order, payment, shipment as the caller
    W-->>C: next: PENDING
    S->>N: inventory.stock_reserved {order o1}
    N->>H: Notify(o1)
    H->>W: signal
    W->>S: read again
    W-->>C: next: AWAITING_PAYMENT
    S->>N: shipments.shipped {order o1}
    N->>H: Notify(o1)
    W->>S: read: order still CONFIRMED (order service hasn't applied it yet)
    Note over W: settle: read once more 500 ms after an event
    W->>S: read: SHIPPED
    W-->>C: next: SHIPPED
```

- **Events say "look again", not "here's the new state".** The watcher
  re-reads as the user, so ownership and the shape of the answer stay the
  services' business, and an event's payload never has to match what the
  client sees.
- **Subscribe, then read.** A change between the two still produces a
  signal; in the other order it could be lost.
- **The settle read.** An event can arrive before the service it concerns
  has applied it. Some transitions (AWAITING_PAYMENT, SHIPPED, DELIVERED)
  have no order event of their own; the order service applies another
  service's event. A second read 500 ms after an event catches up. Only
  changes the client can see (status, payment, shipment) are pushed.
- **Signals coalesce.** Each watcher's channel holds one pending signal and
  `Notify` never blocks, so a burst of events for a slow client is one
  re-read, not a backlog.
- **Polling as a safety net.** A live order is also re-read every 5 s, so a
  missed event (NATS down, or not configured) only delays an update.
  Finished orders aren't polled; their late changes (a refund after a
  cancel) still arrive by event.
- **Plain NATS subscriptions, not JetStream consumers.** Messages published
  to a stream's subjects also reach ordinary subscribers. The gateway wants
  "something just happened", not a durable backlog to replay after a
  restart, so it keeps no consumer state, every replica hears every event,
  and its NATS user may only subscribe.
- **Ending.** When the client unsubscribes or disconnects, after 30
  minutes, or when the token expires (the re-read gets 401). On shutdown the
  server's base context is cancelled, because `http.Server.Shutdown`
  neither waits for nor closes hijacked WebSocket connections; clients
  reconnect to another replica.

---

## 4. The order saga

An order touches four services' data (order, inventory, payment, shipping),
and there is no transaction spanning four databases. A **saga** replaces it:
a sequence of local transactions, one per service, each triggered by an
event, each with a **compensation** that undoes it if a later step fails.

This saga is **choreographed**: there is no central coordinator. Each
service listens for the events that concern it and publishes its own.

### Happy path

```mermaid
sequenceDiagram
    autonumber
    actor C as customer
    participant O as order
    participant I as inventory
    participant P as payment
    participant S as shipping
    participant N as notification

    C->>O: POST /v1/orders (or cart checkout)
    O-->>C: 202 PENDING
    O--)I: orders.placed
    O--)P: orders.placed (amount: payment intent)
    O--)S: orders.placed (address: pending shipment)
    I->>I: reserve all lines (one transaction)
    I--)O: inventory.stock_reserved
    I--)P: inventory.stock_reserved
    Note over O: AWAITING_PAYMENT
    P->>P: charge card (idempotent per order)
    P--)O: payments.succeeded
    P--)S: payments.succeeded
    Note over O: CONFIRMED
    O--)N: orders.confirmed
    S->>S: courier: pack → ship → deliver
    S--)O: shipments.shipped, later shipments.delivered
    S--)N: shipments.shipped / delivered
    Note over O: SHIPPED → DELIVERED
```

Each arrow into a service is a NATS delivery handled by a background worker.
The customer's request returns at step 2; everything else happens in the
background.

### Failures and compensations

```mermaid
sequenceDiagram
    participant O as order
    participant I as inventory
    participant P as payment
    participant S as shipping

    rect rgba(200, 80, 80, 0.12)
    Note over O,S: out of stock: nothing was taken, nothing to undo
    O--)I: orders.placed
    I--)O: inventory.stock_rejected
    Note over O: FAILED (out_of_stock)
    O--)S: orders.failed → shipment cancelled
    end

    rect rgba(200, 140, 60, 0.12)
    Note over O,S: card declined: undo the reservation
    I--)P: inventory.stock_reserved
    P--)I: payments.failed → stock released (compensation)
    P--)O: payments.failed
    Note over O: FAILED (payment_declined), coupon given back
    end

    rect rgba(80, 120, 200, 0.12)
    Note over O,S: customer cancels: everyone undoes their part
    O--)I: orders.cancelled → stock released
    O--)P: orders.cancelled → refund (payments.refunded)
    O--)S: orders.cancelled → shipment stopped (if not yet shipped)
    end
```

### The order state machine

```mermaid
stateDiagram-v2
    [*] --> PENDING: placed
    PENDING --> AWAITING_PAYMENT: stock reserved
    PENDING --> FAILED: stock rejected
    AWAITING_PAYMENT --> CONFIRMED: payment succeeded
    AWAITING_PAYMENT --> FAILED: payment failed
    CONFIRMED --> SHIPPED: shipped
    SHIPPED --> DELIVERED: delivered
    PENDING --> CANCELLED: cancel
    AWAITING_PAYMENT --> CANCELLED: cancel
    CONFIRMED --> CANCELLED: cancel
    DELIVERED --> [*]
    FAILED --> [*]
    CANCELLED --> [*]
```

`domain.Order.Apply` implements it with three rules, and
`TestApply_EveryStatusAndEvent` pins down all 42 status × event combinations:

1. **Only forward.** A progress event moves the order to its target status
   only if that's further along. Events arrive late or twice
   (at-least-once, unordered), so a backwards or repeated move is **Stale**:
   ignored, not an error. Skipping ahead is fine: "payment succeeded" implies
   the stock was reserved, even if that event hasn't arrived yet.
2. **Failures only before confirmation.**
3. **Terminal is terminal.** A parcel moving for a cancelled order is a
   **Conflict**: logged at ERROR and counted (`orders.saga.conflicts`),
   because a human must look (see the race in §11).

Concurrent handlers for one order (e.g. `stock_reserved` and
`payments.succeeded` on different workers) are serialised by **optimistic
locking**: orders carry a `version`, saves are
`UPDATE … WHERE version = $loaded`, and a conflict reloads and retries.

### Each participant's own state machine

Every participant keeps **one record per order** with its own small state
machine. That record does three jobs at once:

```mermaid
stateDiagram-v2
    direction LR
    state "inventory: reservation" as inv {
        [*] --> RESERVED: placed (fits)
        [*] --> REJECTED: placed (doesn't fit)
        [*] --> CANCELLED_inv: cancel first (tombstone)
        RESERVED --> RELEASED: cancelled / payment failed
    }
    state "payment" as pay {
        [*] --> AWAITING_STOCK: placed
        [*] --> CANCELLED_pay: cancel first (tombstone)
        AWAITING_STOCK --> CHARGED: stock reserved
        AWAITING_STOCK --> DECLINED: stock reserved, card says no
        AWAITING_STOCK --> CANCELLED_pay: cancelled
        CHARGED --> REFUNDED: cancelled
    }
```

```mermaid
stateDiagram-v2
    direction LR
    state "shipping: shipment" as ship {
        [*] --> AWAITING_PAYMENT: placed
        [*] --> CANCELLED: cancel first (tombstone)
        AWAITING_PAYMENT --> PACKING: payment succeeded
        PACKING --> SHIPPED: courier
        SHIPPED --> DELIVERED: courier
        AWAITING_PAYMENT --> CANCELLED: cancelled / failed
        PACKING --> CANCELLED: cancelled
    }
```

1. **Idempotency.** Whatever happened to an order happened once: a
   redelivered `orders.placed` finds the reservation and does nothing.
2. **Context.** Payment learns the amount and shipping the address from
   `orders.placed` and keep them, so neither ever calls order.
3. **Out-of-order delivery.** Events on different streams aren't ordered
   relative to each other. Two cases:

```mermaid
sequenceDiagram
    participant O as order
    participant I as inventory
    participant P as payment

    Note over O,I: the cancel overtakes the order it cancels
    O--)I: orders.cancelled (arrives first)
    I->>I: no reservation yet → write CANCELLED tombstone
    O--)I: orders.placed (arrives late)
    I->>I: tombstone found → reserve nothing

    Note over I,P: a step overtakes its prerequisite
    I--)P: inventory.stock_reserved (arrives first)
    P->>P: no intent yet → error, NAK with backoff
    O--)P: orders.placed → intent recorded
    I--)P: stock_reserved (redelivered) → charge
```

Without the tombstone, the late `orders.placed` would reserve stock nobody
would ever give back. `TestCancelBeforeReservation` cancels 20 orders
immediately after placing them and checks every unit comes back.

### The cancel-during-charge race

The card is charged **outside** any database transaction (never hold locks
across a network call). If the order is cancelled while the charge is on the
wire, the cancel handler sees `AWAITING_STOCK` and marks it `CANCELLED`
(nothing to refund yet); then the charge returns, its save conflicts, it sees
`CANCELLED`, and **refunds immediately**. The money is never kept.
`TestCancelDuringCharge_Refunds` reproduces it with a provider that cancels
the order from inside `Charge`.

---

## 5. Events: the outbox, delivery guarantees, workers

### The transactional outbox

A service that changes its database **and** publishes an event can't do both
atomically: the broker isn't part of the transaction.

| Approach | Failure | Result |
|---|---|---|
| commit, then publish | crash or broker down after commit | change saved, event lost: the saga stalls forever |
| publish, then commit | commit fails after publish | event announces something that didn't happen |
| **outbox** | any crash | change and event are saved together, or neither is; the relay retries until the broker accepts |

```mermaid
sequenceDiagram
    participant H as handler
    participant DB as Postgres
    participant R as outbox relay (worker)
    participant N as NATS

    H->>DB: BEGIN
    H->>DB: UPDATE orders …
    H->>DB: INSERT INTO outbox (event, traceparent)
    H->>DB: COMMIT
    loop every 200 ms
        R->>DB: SELECT … FROM outbox WHERE published_at IS NULL<br/>FOR UPDATE SKIP LOCKED
        R->>N: publish (Nats-Msg-Id = event ID)
        N-->>R: ack (stored)
        R->>DB: UPDATE outbox SET published_at = now()
    end
```

`internal/pkg/outbox` (relay + `Memory` store) and
`internal/pkg/outbox/pgoutbox` (the shared table, `Append(tx, …)`, `Store`)
are used by every producer: order, inventory, payment, shipping and cart.
`SKIP LOCKED` lets several replicas relay without publishing a row twice.

### Delivery is at-least-once, so consumers are idempotent

A message can arrive twice when a relay crashes after publishing but before
marking the row, or when a consumer crashes after the work but before the
ack. Repeats are harmless at every layer:

| Layer | Duplicate defence |
|---|---|
| Event IDs | deterministic per fact: `order.placed:<order id>`, so the same fact always has the same ID |
| Outbox | `UNIQUE (id)`: recording an event twice is a no-op |
| JetStream | `Nats-Msg-Id` = event ID: the stream drops repeats within its 2-minute window |
| inventory, payment, shipping | the per-order record (above): the second delivery finds it and stops |
| notification | the notification's ID **is** the event ID: check → send → record (at-least-once email, never lost) |
| order | the state machine: a repeat is Stale |

### Consumers and worker pools

`natsx.Consumer` runs a **durable pull consumer** with a pool of goroutines:

- **Same durable = shared work.** All replicas of inventory use durable
  `inventory`, so each message goes to one of them. Scale out by adding
  replicas.
- **Different durable = own copy.** inventory, payment, shipping and
  notification each get every `orders.placed`. That's pub/sub.
- **Retries with backoff:** 1s, 2s, 5s, 10s, 30s… up to 10 attempts.
- **Poison messages:** errors wrapping `natsx.ErrPermanent` (undecodable,
  invalid) are dropped at once and logged at ERROR; so is the last attempt
  (counted as `outcome=dead_letter`).
- **Back-pressure:** at most `2 × workers` buffered, `4 × workers` unacked.
- **Graceful shutdown:** stops fetching, lets in-flight handlers finish.

### Scheduled workers

`internal/pkg/worker.Periodic` runs a function on a timer as a
`lifecycle.Server`, next to the HTTP and gRPC servers:

- **shipping's courier** claims due parcels with `FOR UPDATE SKIP LOCKED`
  (the standard Postgres job-queue idiom) and moves each one step. Any number
  of couriers can run; none moves a parcel twice
  (`concurrent claims don't overlap`).
- **cart expiry** deletes carts idle for longer than `CART_TTL`, publishing
  `carts.expired` (notification sends a reminder).

---

## 6. Interface catalogue

Ports are listed per service; implementations in parentheses are test
doubles.

| Service | Port | Kind | Implementations | Why |
|---|---|---|---|---|
| order | `OrderService` | driving | `service.Service`, `observability.Service` (decorator) | HTTP, gRPC and the saga consumer drive one core; telemetry is a decorator around it |
| order | `OrderRepository` | driven | memory, postgres, (`conflictingRepo`) | `Create` redeems the coupon atomically; `Update` is optimistic-locked; both write the outbox in the same transaction |
| order | `CouponRepository` | driven | memory, postgres | same transaction as orders, so redemption and order commit together |
| order | `InventoryClient`, `CustomerClient` | driven | gRPC clients, (fakes) | the core says "price these", "where does this ship"; clients translate gRPC codes to domain errors |
| inventory | `InventoryService` | driving | `service.Service` | REST, gRPC and two consumers on one core |
| inventory | `ProductRepository.UpdateForOrder` | driven | memory, postgres | a unit of work: lock the order's reservation and its products, let pure domain code (`domain.Reserve`, `domain.Release`) decide, save everything with its events |
| payment | `PaymentProvider` | driven | `provider.Fake`, `provider.Instrumented` (decorator) | Stripe/Adyen stand-in; idempotent per order ID; the decorator adds spans and metrics on the **driven** side |
| payment | `PaymentRepository` | driven | memory, postgres | per-order payment record, optimistic-locked |
| shipping | `ShipmentRepository.ClaimDue` | driven | memory, postgres | the courier's job queue (`SKIP LOCKED`) |
| shipping | `TrackingNumbers` | driven | `tracking.Random`, (`seqTracking`) | deterministic tests |
| cart | `Catalog`, `Orders` | driven | gRPC clients, (fakes) | prices for display; checkout through order with the relayed token |
| cart | `CartRepository` | driven | memory, postgres | optimistic-locked (two tabs can't clobber each other) |
| customer | `CustomerService`, `CustomerRepository` | both | service, memory, postgres | `Lookup` for trusted internal callers, `Get` with an actor for the REST API |
| notification | `Recipients`, `Sender` | driven | customer gRPC client, `logsender` | who to tell and how; an SES/SMTP adapter would replace the log sender |
| gateway | `Shop` | driven | `shopclient.Client`, (`fakeShop`) | everything the gateway asks of the services, as the caller; translates HTTP statuses and gRPC codes into domain errors that keep the service's own message |
| gateway | `Changes` | driven | `live.Hub` (fed by `orderevents`) | "order X may have changed": the Watcher doesn't know NATS exists, and its tests drive it by hand |
| gateway | `edge.Limiter` | driven | `ratelimit.Limiter` | the token bucket is pure Go with an injected clock; the edge only maps it to 429 + `Retry-After` |
| all | `Clock`, `IDGenerator` | driven | `clock.System`, `id.Generator`, (fixed) | deterministic tests; `IDFor` derives stable IDs for idempotency keys |

### Shared platform (`internal/pkg`)

| Abstraction | Purpose |
|---|---|
| `outbox.Store` / `Publisher` / `Preparer`, `outbox.Relay` | the outbox pattern, broker-agnostic; `pgoutbox` and `outbox.Memory` are the two stores |
| `natsx.Publisher`, `natsx.Consumer`, `natsx.Handler` | traced publishing; durable consumers with worker pools, retries, dead letters, backlog metric |
| `events` | stream and subject names, `StreamConfig` |
| `worker.Periodic` | timer-driven background jobs as `lifecycle.Server`s |
| `auth.Authenticator`, `auth.Require`, `grpcx.AuthUnaryInterceptor`, `grpcx.TokenRelay` | JWT verification for REST and gRPC, and forwarding the caller's token |
| `lifecycle.Server` | HTTP servers, gRPC servers, relays, consumers and timers behind one interface; `lifecycle.Run` starts them all and shuts all down gracefully |
| `httpx.Checker` | readiness: databases, gRPC dependencies |
| `postgres.Open/Migrate/Checker`, `pgtest` | instrumented pools, multi-set migrations, a throwaway schema per test |
| `telemetry`, `httpx`, `grpcx` | OTel setup, middleware, interceptors |

### Swapping storage: one port, two adapters

Every repository has an in-memory and a Postgres adapter, and each service's
`repotest` package is a contract suite that **both** must pass. An interface
only checks method signatures; the contract checks behaviour. Some contracts
the Postgres adapters had to earn:

| Contract | How Postgres meets it |
|---|---|
| 150 orders for 100 units: exactly 100 reserved | `SELECT … FOR UPDATE` row locks |
| orders for `{a,b}` and `{b,a}` at once don't deadlock | rows locked in ID order |
| 20 deliveries of one `orders.placed` reserve once | `pg_advisory_xact_lock` on the order ID + the reservation row |
| 20 customers racing for a single-use coupon: exactly one wins | `UPDATE coupons SET redemptions = redemptions + 1 WHERE redemptions < max` |
| a stale writer can't overwrite a newer save | `UPDATE … WHERE version = $n` |
| a change and its events commit together | `pgoutbox.Append(tx, …)` in the same transaction |
| sorting matches Go | `COLLATE "C"` |
| timestamps read back exactly | `clock.System` truncates to µs |

Remove the `ORDER BY id` from the reservation lock and the deadlock test
fails with `ERROR: deadlock detected (SQLSTATE 40P01)`.

---

## 7. Authentication

**Authentication** (who are you?) happens at the edge, in the driving
adapter. **Authorization** (may you do this?) is a business rule, decided in
the core (`order.VisibleTo(actor)`, `payment.VisibleTo`, coupon admin checks).

- **Ed25519 JWTs.** Services hold only the public key; a compromised service
  can't mint tokens. `cmd/tokengen` stands in for an identity provider.
- **Hardened verification:** only `alg: EdDSA` (defeats `alg: none` and HMAC
  key confusion, both tested), issuer, audience, expiry, 30 s leeway.
- **No off switch:** a service without a public key refuses to start.
- **The customer is the token.** Orders, carts, payments and shipments
  belong to the token's subject; nobody can act for someone else, and other
  people's orders return 404, exactly like missing ones.

### Token relay

When cart checks out, it calls order **as the shopper**, not as "the cart
service":

```mermaid
sequenceDiagram
    actor A as alice
    participant C as cart
    participant O as order (gRPC)

    A->>C: POST /v1/cart/checkout<br/>Authorization: Bearer <alice's JWT>
    C->>C: auth.Require: verify, keep the raw token in ctx
    C->>O: PlaceOrder<br/>metadata authorization: Bearer <alice's JWT><br/>(grpcx.TokenRelay)
    O->>O: grpcx.AuthUnaryInterceptor: verify the same token
    O->>O: CreateOrder(customer = alice)
    O-->>C: order PENDING
    C-->>A: 202, Location: /v1/orders/{id}
```

Order checks the end user exactly as its REST API would, and cart can't act
for anyone who didn't call it. Health checks and reflection are exempt
(orchestrators have no user token).

### Idempotent placing

`POST /v1/orders` accepts an `Idempotency-Key` header, and `PlaceOrder` has
an `idempotency_key`. The order ID is derived from customer + key
(`id.FromKey`), so a retry finds the order already placed and returns it.
Nothing is charged twice: the duplicate `INSERT` fails and its transaction
(coupon redemption included) rolls back. Cart's key is the cart's creation
time and version, so a double-clicked checkout places one order but the next
cart places a new one. (An earlier version used the version alone: the smoke
test caught a second cart getting the first cart's order back.)

| Endpoint | Rule |
|---|---|
| `POST /v1/orders`, `/v1/cart/*` | any valid token; the customer is the subject |
| `GET /v1/orders/{id}`, cancel, `/v1/payments`, `/v1/shipments` | the order's customer, or role `admin` (others get 404) |
| `GET /v1/products` | public |
| `POST /v1/products`, `/v1/coupons`, `/v1/notifications/admin` | role `admin` |
| `/v1/customers/me` | own profile; `/v1/customers/{id}` own or admin |
| `/healthz`, `/readyz`, gRPC health | public |

---

## 8. Error translation at each boundary

Errors are **sentinel values in each domain**, wrapped with context and
matched with `errors.Is`. Each adapter owns exactly one mapping function, so
translation happens once per boundary:

```mermaid
flowchart LR
    d1[inventory domain error] -->|grpcserver.toStatus| g[gRPC code]
    g -->|grpcclient.fromStatus| d2[order domain error]
    d2 -->|httpapi.writeError| h[HTTP status + problem+json]
    d2 -->|grpcserver.toStatus| g2[gRPC code]
    g2 -->|cart grpcclient.orderError| d3[cart domain error]
    d3 -->|cart httpapi| h2[HTTP status]
```

| Situation | order REST | order gRPC (cart sees) | cart REST |
|---|---|---|---|
| bad input | 400 | `INVALID_ARGUMENT` | 400 |
| unknown product | 422 | `NOT_FOUND` | 422 |
| no shipping address, unusable coupon | 422 | `FAILED_PRECONDITION` | 422 |
| coupon used up | 409 | `RESOURCE_EXHAUSTED` | 409 |
| cancel after shipping | 409 | — | — |
| a dependency down | 503 + `Retry-After` | `UNAVAILABLE` | 503 + `Retry-After` |
| anything else | 500, generic | `INTERNAL`, generic | 500, generic |

Consumers translate errors into **message outcomes**: `nil` → ack;
`ErrPermanent` → drop and log; anything else → retry with backoff. A
prerequisite that hasn't arrived yet (`ErrIntentUnknown`,
`ErrUnknownOrder`) is deliberately a *retryable* error.

HTTP errors are RFC 9457 `application/problem+json`. Internal details are
logged, never sent.

---

## 9. Observability

All three signals go out over OTLP to the Collector in `grafana/otel-lgtm`.

### Traces: one trace from click to doorstep

Trace context crosses every hop: HTTP → gRPC (otelgrpc) → **database**
(otelsql) → **outbox** (the request's `traceparent` is stored in the row) →
**NATS** (the relay resumes it, publishes with it in the headers) →
**consumers** (child spans) → **their** outbox → … Even shipping's courier,
which runs on a timer, resumes the context it stored when the shipment was
activated. A real trace from the Docker stack, filtered to the hops:

```
     0.0ms  cart          POST /v1/cart/checkout
     0.8ms  cart          order.v1.OrderService/PlaceOrder
     1.0ms  order         order.v1.OrderService/PlaceOrder
   104.8ms  order         publish orders.placed
   313.1ms  inventory     publish inventory.stock_reserved
   314.0ms  payment       payment_provider.charge
   429.0ms  payment       publish payments.succeeded
   511.8ms  order         publish orders.confirmed
  4054.2ms  shipping      publish shipments.shipped      ← courier, 3 s later
  7877.0ms  shipping      publish shipments.delivered
```

Through the gateway, the trace starts one hop earlier: the client's request,
then a `graphql.mutation Checkout` span, then the calls above.

That's 111 spans from 7 services, including every SQL statement and consumer
step. `TestSagaIsOneTrace`, `TestCheckoutIsOneTrace` and `TestDelivered`
assert it.

### Metrics

| Metric | Labels | What it tells you |
|---|---|---|
| `http.server.request.duration`, `rpc.*.call.duration` | route / method, status | RED for every API |
| `db.client.operation.duration`, `db.sql.connection.*` | operation | query latency, pool pressure |
| `orders.placed`, `orders.rejected{reason}` | | placements accepted vs refused synchronously |
| `orders.transitions{status, reason}` | | every state-machine move; FAILED carries the reason |
| `orders.saga.duration{outcome}` | confirmed / failed | how long the saga takes end to end |
| `orders.saga.conflicts{event}` | | contradictions that need a human |
| `payments.provider.calls{op, outcome}`, `payments.provider.duration` | ok / declined / error | the card processor, from the driven-side decorator |
| `shipments.courier.moved` | | courier throughput |
| `outbox.published`, `outbox.lag` | subject | commit → broker latency; grows during a broker outage |
| `messaging.process.duration{outcome}`, `messaging.consumer.backlog{state}` | ack / retry / term / dead_letter | consumer health; a growing backlog means a stuck or slow service |
| `gateway.graphql.operations{operation, outcome}` | query / mutation / subscription | GraphQL traffic and its error rate (operation *names* go on spans: clients choose them, so as labels they'd be unbounded) |
| `gateway.subscriptions.active` | | live `orderUpdated` subscriptions |
| `gateway.ratelimited{caller}` | user / anonymous | who's hitting the rate limit |

Labels stay **low-cardinality**: no IDs, raw paths or error strings.

The dashboard (`scripts/gen-dashboard.py`) has rows for business, **saga**
(failures by reason, saga duration, provider outcomes, courier and
conflicts), HTTP, gRPC, database, messaging, and logs + traces.

### Logs

`log/slog` JSON to stdout and OTLP (Loki). Every line logged in a request or
message context carries `trace_id`/`span_id`, so a log line links to its
trace and back. Retries log at WARN, drops and conflicts at ERROR.

### Health

`/healthz` never checks dependencies (no restart storms). `/readyz` checks
the database and synchronous dependencies (order: inventory and customer).
**NATS is deliberately not a readiness dependency**: the outbox and the
streams absorb broker outages, and taking the APIs offline would only make
it worse (`TestOutboxBuffersWhileNATSDown`).

---

## 10. Testing strategy

| Layer | Technique | What it proves |
|---|---|---|
| Domain | table tests, pure functions | every state × event of the order machine; reservation, payment and shipment rules; coupon maths |
| Use cases | fakes for every driven port | orchestration, idempotency, ownership, retry on conflict, the cancel-during-charge race |
| Repositories | one **contract suite** per service, run against memory **and** Postgres, `-race` | no overselling, no deadlocks, coupon limits under contention, optimistic locking, `SKIP LOCKED` claims, outbox atomicity |
| Messaging | embedded NATS server (`natstest`) | trace propagation, de-duplication, retries, permanent errors, max deliveries, worker parallelism, shared durables, shutdown |
| Consumers | stub services | decoding every event, error → ack/retry/drop |
| Auth | real keys | forged, expired, foreign, `alg: none`, HMAC-confusion tokens; 401/403; gRPC token relay |
| HTTP / gRPC adapters | `httptest`, bufconn | contracts, status mapping, no leaks |
| Gateway | fake `Shop`, real WebSocket and SSE clients, `httptest` upstreams | batching (one product call per response), null vs error codes, no internal error leaks, complexity limit, subscriptions over both transports, refused tokens, the proxy's header and `Location` handling, rate limits per user and per IP |
| End-to-end | **all seven services and the gateway** in one process: real TCP gRPC, embedded NATS, real tokens, memory and Postgres variants | the full saga to DELIVERED, out of stock, declines with compensation, cancels at every stage, tombstones, coupons, cart checkout and expiry, notifications, low-stock alerts, NATS outage mid-saga, restarts, one trace end to end; through the gateway: a GraphQL checkout followed live over a WebSocket to DELIVERED, SSE, REST pass-through, edge 401s and 429s |
| Smoke | `scripts/smoke.sh` against Docker | all of the above, deployed |

`go test -race ./...` needs no Docker (NATS runs in-process; Postgres tests
skip themselves). `make test-integration` adds the Postgres variants.

---

## 11. Known trade-offs

- **Choreography's cost is visibility.** No single place lists the saga's
  steps; you read it off the event flow (or this document). An orchestrator
  makes the flow explicit at the price of coupling. The one-trace-per-order
  view is what keeps choreography debuggable.
- **The ship-after-cancel race.** A cancel can arrive just after the courier
  shipped. Shipping won't un-ship; order records a Conflict. A real shop
  would trigger a return.
- **Polling relays and couriers.** Up to 200 ms per hop for the outbox.
  `LISTEN/NOTIFY` or CDC would remove the polling.
- **At-least-once email.** A crash between sending and recording sends
  twice. Exactly-once to an external system needs its idempotency key.
- **Dead letters are logged, not stored.** A DLQ stream would allow replay.
- **Most gRPC is unauthenticated.** Only order's `PlaceOrder` checks a
  (relayed) user token; inventory and customer lookups trust the network.
  mTLS would close that.
- **The rate limit is per gateway replica.** With N replicas a client gets
  up to N× the rate. A shared limit needs a shared store (Redis) on the hot
  path; usually not worth it until abuse says otherwise.
- **The gateway is in every request's path.** It's stateless, so it scales
  by adding replicas behind the load balancer; a live subscription lives on
  one replica and reconnects to another if that one goes away.
- **GraphQL gives up HTTP caching.** Everything is a `POST /graphql`, so
  CDNs and browser caches can't help. Persisted queries over `GET` would
  bring it back.
- **Dev credentials** in `nats.conf`, `init.sql`, compose and `make keys`.
  Production: a secret manager, key rotation, short token lifetimes.
- **Migrations at startup**, one Postgres and one NATS server: fine for one
  team, split later without code changes.
