#!/usr/bin/env bash
# Smoke-test a running stack and generate some telemetry.
#   ORDER_URL=http://localhost:8080 scripts/smoke.sh [rounds]
# Needs Go (to mint tokens with cmd/tokengen) and the keys from `make keys`.
set -euo pipefail

ORDER_URL=${ORDER_URL:-http://localhost:8080}
INVENTORY_URL=${INVENTORY_URL:-http://localhost:8081}
NOTIFICATION_URL=${NOTIFICATION_URL:-http://localhost:8082}
CUSTOMER_URL=${CUSTOMER_URL:-http://localhost:8083}
PAYMENT_URL=${PAYMENT_URL:-http://localhost:8085}
SHIPPING_URL=${SHIPPING_URL:-http://localhost:8086}
CART_URL=${CART_URL:-http://localhost:8084}
GATEWAY_URL=${GATEWAY_URL:-http://localhost:8000}
ROUNDS=${1:-1}

token() { go run ./cmd/tokengen token -sub "$1" ${2:+-roles "$2"}; }
SMOKE=$(token smoke)
OTHER=$(token someone-else)
ADMIN=$(token ops admin)

pass=0 fail=0
expect() { # expect <want-status> <description> <curl args...>
  local want=$1 desc=$2; shift 2
  local got
  got=$(curl -s -o /tmp/smoke.$$ -w '%{http_code}' "$@" || true)
  if [[ $got == "$want" ]]; then
    pass=$((pass + 1)); printf '  ok   %-50s %s\n' "$desc" "$got"
  else
    fail=$((fail + 1)); printf '  FAIL %-50s got %s want %s: %s\n' "$desc" "$got" "$want" "$(cat /tmp/smoke.$$)"
  fi
}
# eventually <description> <command...>: retry for up to 20s (async effects).
eventually() {
  local desc=$1; shift
  for _ in $(seq 100); do
    if "$@" >/dev/null 2>&1; then
      pass=$((pass + 1)); printf '  ok   %-50s\n' "$desc"; return
    fi
    sleep 0.2
  done
  fail=$((fail + 1)); printf '  FAIL %-50s (timed out)\n' "$desc"
}
as() { local tok=$1; shift; curl -s -H "Authorization: Bearer $tok" -H 'Content-Type: application/json' "$@"; }
id_of() { sed -E 's/.*"id":"([^"]+)".*/\1/'; }
order() { as "$SMOKE" -X POST "$ORDER_URL/v1/orders" -d "$1" | id_of; }
stock_is() { curl -s "$INVENTORY_URL/v1/products/$1" | grep -q "\"stock\":$2[,}]"; }
status_is() { as "$SMOKE" "$ORDER_URL/v1/orders/$1" | grep -q "\"status\":\"$2\""; }
payment_is() { as "$SMOKE" "$PAYMENT_URL/v1/payments?order_id=$1" | grep -q "\"status\":\"$2\""; }
shipment_is() { as "$SMOKE" "$SHIPPING_URL/v1/shipments?order_id=$1" | grep -q "\"status\":\"$2\""; }
notified() { as "$SMOKE" "$NOTIFICATION_URL/v1/notifications" | grep -q "\"order_id\":\"$1\",\"kind\":\"$2\""; }
# gql <token> <json body>: a GraphQL request through the gateway.
gql() { as "$1" -X POST "$GATEWAY_URL/graphql" -d "$2"; }
gql_status_is() { gql "$SMOKE" '{"query":"query($id:ID!){order(id:$id){status}}","variables":{"id":"'"$1"'"}}' | grep -q "\"status\":\"$2\""; }

# Containers report "started" before the services finish migrating.
for _ in $(seq 60); do
  curl -sf -o /dev/null "$ORDER_URL/readyz" && curl -sf -o /dev/null "$NOTIFICATION_URL/readyz" &&
    curl -sf -o /dev/null "$GATEWAY_URL/readyz" && break
  sleep 0.5
done

# Orders ship to the customer's profile address, so the smoke users need one.
profile() {
  as "$1" -X PUT "$CUSTOMER_URL/v1/customers/me" -o /dev/null -d "{\"name\":\"$2\",\"email\":\"$2@example.com\",
    \"shipping_address\":{\"name\":\"$2\",\"line1\":\"1 Main St\",\"city\":\"Berlin\",\"postal_code\":\"10115\",\"country\":\"DE\"}}"
}
profile "$SMOKE" smoke
profile "$OTHER" someone-else

for ((i = 1; i <= ROUNDS; i++)); do
  echo "round $i"
  # --- basics
  expect 200 "order readiness (db, inventory, customer)" "$ORDER_URL/readyz"
  expect 200 "notification readiness"             "$NOTIFICATION_URL/readyz"
  expect 200 "customer profile"                   -H "Authorization: Bearer $SMOKE" "$CUSTOMER_URL/v1/customers/me"
  expect 403 "someone else's profile"             -H "Authorization: Bearer $OTHER" "$CUSTOMER_URL/v1/customers/smoke"
  expect 200 "list products (public)"             "$INVENTORY_URL/v1/products"
  expect 403 "create product needs admin"         -X POST "$INVENTORY_URL/v1/products" -H "Authorization: Bearer $SMOKE" \
    -d '{"name":"Nope","price_cents":1,"stock":1}'
  pid=$(as "$ADMIN" -X POST "$INVENTORY_URL/v1/products" -d '{"name":"Smoke Widget","price_cents":1999,"stock":3}' | id_of)
  # Each round buys from its own stock, so any number of rounds can run
  # without selling out the seeded products.
  gid=$(as "$ADMIN" -X POST "$INVENTORY_URL/v1/products" -d '{"name":"Smoke Gadget","price_cents":2499,"stock":20,"low_stock_threshold":0}' | id_of)
  expect 200 "get created product"                "$INVENTORY_URL/v1/products/$pid"
  expect 401 "order without token"                -X POST "$ORDER_URL/v1/orders" -d '{"items":[]}'
  expect 400 "invalid body"                       -X POST "$ORDER_URL/v1/orders" -H "Authorization: Bearer $SMOKE" -d '{"items":[]}'
  expect 422 "unknown product"                    -X POST "$ORDER_URL/v1/orders" -H "Authorization: Bearer $SMOKE" \
    -d '{"items":[{"product_id":"nope","quantity":1}]}'

  # --- saga: confirmed, then cancelled before it ships (compensations)
  oid=$(order "{\"items\":[{\"product_id\":\"$pid\",\"quantity\":2},{\"product_id\":\"$gid\",\"quantity\":1}]}")
  expect 200 "get own order"                      -H "Authorization: Bearer $SMOKE" "$ORDER_URL/v1/orders/$oid"
  expect 404 "someone else's order looks missing" -H "Authorization: Bearer $OTHER" "$ORDER_URL/v1/orders/$oid"
  eventually "confirmed (reserved + paid)"        status_is "$oid" CONFIRMED
  expect 200 "cancel before it ships"             -X POST -H "Authorization: Bearer $SMOKE" "$ORDER_URL/v1/orders/$oid/cancel"
  expect 409 "cancel twice"                       -X POST -H "Authorization: Bearer $SMOKE" "$ORDER_URL/v1/orders/$oid/cancel"
  eventually "stock released (inventory)"         stock_is "$pid" 3
  eventually "payment refunded (payment)"         payment_is "$oid" REFUNDED
  eventually "shipment stopped (shipping)"        shipment_is "$oid" CANCELLED

  # --- saga failures
  over=$(order "{\"items\":[{\"product_id\":\"$pid\",\"quantity\":4}]}")
  eventually "oversell fails (out of stock)"      status_is "$over" FAILED
  big=$(order '{"items":[{"product_id":"prod-monitor","quantity":3}]}')
  eventually "over \$1000: payment declined"      status_is "$big" FAILED
  eventually "declined order's stock comes back"  stock_is prod-monitor 5

  # --- coupons
  code="SMOKE$i$RANDOM"
  expect 201 "admin creates a single-use coupon"  -X POST "$ORDER_URL/v1/coupons" -H "Authorization: Bearer $ADMIN" \
    -d "{\"code\":\"$code\",\"percent_off\":10,\"expires_at\":\"2099-01-01T00:00:00Z\",\"max_redemptions\":1}"
  expect 202 "order with the coupon"              -X POST "$ORDER_URL/v1/orders" -H "Authorization: Bearer $SMOKE" \
    -d "{\"items\":[{\"product_id\":\"$gid\",\"quantity\":1}],\"coupon_code\":\"$code\"}"
  expect 409 "coupon used up"                     -X POST "$ORDER_URL/v1/orders" -H "Authorization: Bearer $SMOKE" \
    -d "{\"items\":[{\"product_id\":\"$gid\",\"quantity\":1}],\"coupon_code\":\"$code\"}"

  # --- all the way to the customer's door
  ship=$(order "{\"items\":[{\"product_id\":\"$gid\",\"quantity\":1}]}")
  eventually "shipped (courier)"                  status_is "$ship" SHIPPED
  eventually "delivered (courier)"                status_is "$ship" DELIVERED
  expect 409 "can't cancel a delivered order"     -X POST -H "Authorization: Bearer $SMOKE" "$ORDER_URL/v1/orders/$ship/cancel"

  # --- the cart: basket, then checkout through order's gRPC API (token relay)
  expect 200 "add to cart"                        -X PUT "$CART_URL/v1/cart/items/$gid" -H "Authorization: Bearer $SMOKE" -d '{"quantity":2}'
  expect 422 "unknown product can't go in the cart" -X PUT "$CART_URL/v1/cart/items/nope" -H "Authorization: Bearer $SMOKE" -d '{"quantity":1}'
  cid=$(as "$SMOKE" -X POST "$CART_URL/v1/cart/checkout" | sed -E 's/.*"order_id":"([^"]+)".*/\1/')
  eventually "checked-out order confirmed"        status_is "$cid" CONFIRMED
  expect 400 "cart is empty after checkout"       -X POST -H "Authorization: Bearer $SMOKE" "$CART_URL/v1/cart/checkout"

  # --- the gateway: the same shop through the one public entry point
  expect 200 "gateway: REST proxied (catalogue)"   "$GATEWAY_URL/v1/products"
  expect 401 "gateway: forged token stops at the edge" -H "Authorization: Bearer forged" "$GATEWAY_URL/v1/products"
  expect 404 "gateway: internal paths aren't routed" "$GATEWAY_URL/v1/internal"
  expect 200 "gateway: GraphQL query"             -X POST "$GATEWAY_URL/graphql" -H 'Content-Type: application/json' \
    -d '{"query":"{ products { id name stock lowStock } }"}'
  gql "$SMOKE" '{"query":"mutation { setCartItem(productId: \"'"$gid"'\", quantity: 1) { subtotalCents } }"}' >/dev/null
  gco=$(gql "$SMOKE" '{"query":"mutation Checkout { checkout { id status } }"}' | sed -E 's/.*"id":"([^"]+)".*/\1/')
  eventually "gateway: GraphQL checkout confirmed"  gql_status_is "$gco" CONFIRMED
  # Live: an SSE subscription pushes each status until the courier delivers.
  live=/tmp/smoke-live.$$
  curl -sN --max-time 60 -H "Authorization: Bearer $SMOKE" -H 'Accept: text/event-stream' -H 'Content-Type: application/json' \
    -X POST "$GATEWAY_URL/graphql" -d '{"query":"subscription { orderUpdated(id: \"'"$gco"'\") { status } }"}' >"$live" &
  live_pid=$!
  eventually "gateway: subscription pushed DELIVERED live" grep -q '"DELIVERED"' "$live"
  kill "$live_pid" 2>/dev/null || true
  wait "$live_pid" 2>/dev/null || true
  hidden=$(gql "$OTHER" '{"query":"query($id:ID!){order(id:$id){id}}","variables":{"id":"'"$gco"'"}}')
  if [[ $hidden == *'"order":null'* ]]; then pass=$((pass + 1)); printf '  ok   %-50s\n' "gateway: someone else's order is null"
  else fail=$((fail + 1)); printf '  FAIL %-50s %s\n' "gateway: someone else's order is null" "$hidden"; fi
  # A burst well past the limit (40) from one caller gets 429s.
  PROBE=$(token "ratelimit-probe-$i")
  limited=$(for _ in $(seq 60); do curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $PROBE" "$GATEWAY_URL/v1/products" & done | grep -c 429 || true)
  wait
  if (( limited > 0 )); then pass=$((pass + 1)); printf '  ok   %-50s %s\n' "gateway: rate limit (429s in a burst of 60)" "$limited"
  else fail=$((fail + 1)); printf '  FAIL %-50s\n' "gateway: rate limit (no 429 in a burst of 60)"; fi

  # --- notifications: every step that matters to the customer
  eventually "notified: confirmed"                notified "$oid" order_confirmed
  eventually "notified: cancelled"                notified "$oid" order_cancelled
  eventually "notified: refund issued"            notified "$oid" refund_issued
  eventually "notified: shipped"                  notified "$ship" order_shipped
  eventually "notified: delivered"                notified "$ship" order_delivered
  eventually "notified: payment declined"         notified "$big" order_failed
  expect 403 "admin alerts are for admins"        -H "Authorization: Bearer $SMOKE" "$NOTIFICATION_URL/v1/notifications/admin"
  expect 200 "admins read alerts"                 -H "Authorization: Bearer $ADMIN" "$NOTIFICATION_URL/v1/notifications/admin"
done

rm -f /tmp/smoke.$$ /tmp/smoke-live.$$
echo "passed=$pass failed=$fail"
[[ $fail == 0 ]]
