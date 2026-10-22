SHELL := bash
COMPOSE := docker compose -f deployments/docker-compose.yml
GOBIN   := $(shell go env GOPATH)/bin
TEST_DATABASE_URL ?= postgres://postgres:postgres@localhost:5432/test?sslmode=disable

.DEFAULT_GOAL := help

## help: list targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //' | column -t -s ':'

## tools: install buf + protoc plugins
tools:
	go install github.com/bufbuild/buf/cmd/buf@v1.74.0
	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2

## proto: lint .proto files and regenerate Go code into pkg/pb
proto:
	PATH="$(GOBIN):$$PATH" buf lint
	PATH="$(GOBIN):$$PATH" buf generate

## graphql: regenerate the gateway's GraphQL code after editing schema.graphqls
graphql:
	cd internal/gateway/adapter/graphql && go tool gqlgen generate --config gqlgen.yml

## fmt: format code
fmt:
	gofmt -w -s cmd internal pkg test

## vet: static checks
vet:
	go vet ./...

## test: unit + adapter + e2e tests with the race detector
test:
	go test -race -count=1 ./...

## test-integration: all tests, including Postgres ones (starts the db container)
test-integration: db-up
	TEST_DATABASE_URL='$(TEST_DATABASE_URL)' go test -race -count=1 ./...

## test-unit: fast tests only (skip test/e2e)
test-unit:
	go test -race -count=1 $$(go list ./... | grep -v /test/)

## cover: coverage report incl. Postgres tests (coverage.html)
cover: db-up
	TEST_DATABASE_URL='$(TEST_DATABASE_URL)' go test -race -coverprofile=coverage.out -coverpkg=./internal/... ./...
	go tool cover -func=coverage.out | tail -1
	go tool cover -html=coverage.out -o coverage.html

## build: compile all services and tools into bin/
build:
	CGO_ENABLED=0 go build -trimpath -o bin/ ./cmd/...

## db-up: start only Postgres (port 5432)
db-up:
	$(COMPOSE) up -d --wait postgres

## psql: open a SQL shell (DB=orders or DB=inventory)
psql:
	$(COMPOSE) exec postgres psql -U postgres -d $${DB:-orders}

## keys: create the token signing key pair in deployments/secrets (once)
keys:
	go run ./cmd/tokengen keygen -dir deployments/secrets

## token: print a token (SUB=alice ROLES=admin TTL=1h)
token:
	@go run ./cmd/tokengen token -sub $${SUB:-alice} -roles "$${ROLES:-}" -ttl $${TTL:-1h}

LOCAL_ENV := AUTH_PUBLIC_KEY_FILE=deployments/secrets/auth_public.pem

## run-inventory: run inventory locally (in-memory unless DATABASE_URL/NATS_URL are set)
run-inventory: keys
	$(LOCAL_ENV) go run ./cmd/inventory

## run-order: run order locally (expects inventory on port 9091)
run-order: keys
	$(LOCAL_ENV) go run ./cmd/order

## run-customer: run customer locally (HTTP 8083, gRPC 9093)
run-customer: keys
	$(LOCAL_ENV) go run ./cmd/customer

## run-payment: run payment locally (needs NATS_URL to do anything)
run-payment: keys
	$(LOCAL_ENV) go run ./cmd/payment

## run-shipping: run shipping locally (needs NATS_URL to do anything)
run-shipping: keys
	$(LOCAL_ENV) go run ./cmd/shipping

## run-cart: run cart locally (expects inventory on 9091, order on 9090)
run-cart: keys
	$(LOCAL_ENV) go run ./cmd/cart

## run-notification: run notification locally (needs NATS_URL to do anything)
run-notification: keys
	$(LOCAL_ENV) go run ./cmd/notification

## run-gateway: run the gateway locally (HTTP 8000; services on their default ports)
run-gateway: keys
	$(LOCAL_ENV) go run ./cmd/gateway

## up: build and start everything (services, Postgres, NATS, Grafana LGTM)
up: keys
	$(COMPOSE) up -d --build
	@echo "gateway http://localhost:8000  (REST /v1/*, GraphQL /graphql, IDE /playground)"
	@echo "order http://localhost:$${ORDER_PORT:-8080}  inventory :8081  notification :8082  customer :8083"
	@echo "cart :8084  payment :8085  shipping :8086"
	@echo "nats monitoring http://localhost:8222  grafana http://localhost:3000"

## down: stop the stack (data is kept)
down:
	$(COMPOSE) down

## reset-db: stop the stack and delete the database and NATS volumes
reset-db:
	$(COMPOSE) down -v

## logs: follow service logs
logs:
	$(COMPOSE) logs -f gateway order inventory notification customer cart payment shipping

## smoke: run scripts/smoke.sh against the running stack (ROUNDS=n)
smoke: keys
	ORDER_URL=http://localhost:$${ORDER_PORT:-8080} scripts/smoke.sh $${ROUNDS:-1}

## dashboard: regenerate the Grafana dashboard JSON
dashboard:
	python3 scripts/gen-dashboard.py > deployments/grafana/dashboards/services.json

.PHONY: help tools proto graphql fmt vet test test-integration test-unit cover db-up psql build keys token run-inventory run-order run-customer run-payment run-shipping run-cart run-notification run-gateway up down reset-db logs smoke dashboard
