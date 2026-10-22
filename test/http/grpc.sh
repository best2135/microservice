#!/usr/bin/env bash
# Call the internal gRPC APIs directly with grpcurl (uses server reflection).
#   go install github.com/fullstorydev/grpcurl/cmd/grpcurl@latest
set -euo pipefail
INVENTORY=${INVENTORY_GRPC_ADDR:-localhost:9091}
CUSTOMER=${CUSTOMER_GRPC_ADDR:-localhost:9093}
ORDER=${ORDER_GRPC_ADDR:-localhost:9090}
TOKEN=${TOKEN:-$(go run ./cmd/tokengen token -sub smoke)}

set -x
grpcurl -plaintext "$INVENTORY" list
grpcurl -plaintext -d '{"ids":["prod-keyboard","prod-mouse"]}' "$INVENTORY" inventory.v1.InventoryService/GetProducts
grpcurl -plaintext -d '{"service":"inventory.v1.InventoryService"}' "$INVENTORY" grpc.health.v1.Health/Check

grpcurl -plaintext -d '{"id":"smoke"}' "$CUSTOMER" customer.v1.CustomerService/GetCustomer

# Order's gRPC API wants the end user's token (token relay), like cart sends it.
grpcurl -plaintext -H "authorization: Bearer $TOKEN" \
  -d '{"lines":[{"product_id":"prod-mouse","quantity":1}],"idempotency_key":"grpcurl-demo"}' \
  "$ORDER" order.v1.OrderService/PlaceOrder
