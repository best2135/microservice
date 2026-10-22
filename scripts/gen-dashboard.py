#!/usr/bin/env python3
"""Generates deployments/grafana/dashboards/services.json.

Usage: python3 scripts/gen-dashboard.py > deployments/grafana/dashboards/services.json
"""
import json, sys
P = {"type": "prometheus", "uid": "prometheus"}
L = {"type": "loki", "uid": "loki"}
T = {"type": "tempo", "uid": "tempo"}
panels, y, pid = [], 0, 0

def nid():
    global pid; pid += 1; return pid

def row(title):
    global y
    panels.append({"type": "row", "title": title, "id": nid(), "collapsed": False, "gridPos": {"h": 1, "w": 24, "x": 0, "y": y}}); y += 1

def add(kind, title, targets, x, w, h, unit="short", ds=P, desc="", extra=None):
    p = {"type": kind, "title": title, "id": nid(), "datasource": ds, "description": desc,
         "gridPos": {"h": h, "w": w, "x": x, "y": y},
         "targets": [dict(t, refId=chr(65 + i), datasource=ds) for i, t in enumerate(targets)],
         "fieldConfig": {"defaults": {"unit": unit}, "overrides": []}, "options": {}}
    if kind == "timeseries":
        p["fieldConfig"]["defaults"]["custom"] = {"lineWidth": 2, "fillOpacity": 10, "showPoints": "never"}
        p["options"] = {"legend": {"displayMode": "table", "placement": "right" if w >= 12 else "bottom", "calcs": ["lastNotNull", "max"]}, "tooltip": {"mode": "multi"}}
    if kind == "stat":
        p["options"] = {"reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "value", "graphMode": "area"}
    if kind == "stat":
        p["fieldConfig"]["defaults"]["color"] = {"mode": "fixed", "fixedColor": "blue"}
    if extra:
        for k, v in extra.items():
            if k == "defaults": p["fieldConfig"]["defaults"].update(v)
            else: p[k] = v
    panels.append(p)

def q(expr, legend=""):
    return {"expr": expr, "legendFormat": legend}

R = "$__rate_interval"

row("Business — orders (custom metrics from the observability decorator)")
add("stat", "Orders placed / min", [q(f"sum(rate(orders_placed_total[{R}])) * 60")], 0, 6, 5, "short")
add("stat", "Saga failure ratio", [q(f"sum(rate(orders_transitions_total{{status=\"FAILED\"}}[{R}])) / sum(rate(orders_placed_total[{R}]))")], 6, 6, 5, "percentunit",
    desc="Placed orders that ended FAILED (out of stock, payment declined).",
    extra={"defaults": {"color": {"mode": "thresholds"}, "thresholds": {"mode": "absolute", "steps": [
        {"color": "green", "value": None}, {"color": "orange", "value": 0.05}, {"color": "red", "value": 0.2}]}}})
add("stat", "Average order value", [q(f"sum(rate(orders_value_sum[{R}])) / sum(rate(orders_value_count[{R}])) / 100")], 12, 6, 5, "currencyUSD")
add("stat", "p95 time to confirm", [q(f"histogram_quantile(0.95, sum by (le) (rate(orders_saga_duration_seconds_bucket{{outcome=\"confirmed\"}}[{R}])))")], 18, 6, 5, "s",
    desc="Placed → CONFIRMED: stock reserved and card charged, across three services and the broker.")
y += 5
add("timeseries", "Placements: accepted vs rejected", [q(f"sum(rate(orders_placed_total[{R}]))", "accepted (saga starts)"),
                                                       q(f"sum by (reason) (rate(orders_rejected_total[{R}]))", "rejected: {{reason}}")], 0, 12, 8, "reqps",
    desc="Rejected = refused synchronously (bad input, unknown product, no address, coupon). Accepted orders can still fail later in the saga.")
add("timeseries", "Order status changes / s", [q(f"sum by (status) (rate(orders_transitions_total[{R}]))", "{{status}}")], 12, 12, 8, "reqps",
    desc="Every move of the state machine, from saga events and cancellations.")
y += 8

row("Saga — inventory ➜ payment ➜ shipping (choreography)")
add("timeseries", "Failures by reason", [q(f"sum by (reason) (rate(orders_transitions_total{{status=\"FAILED\"}}[{R}]))", "{{reason}}")], 0, 6, 8, "reqps")
add("timeseries", "Saga duration p95", [q(f"histogram_quantile(0.95, sum by (le, outcome) (rate(orders_saga_duration_seconds_bucket[{R}])))", "{{outcome}}")], 6, 6, 8, "s",
    desc="Placed → CONFIRMED or FAILED.")
add("timeseries", "Payment provider calls", [q(f"sum by (op, outcome) (rate(payments_provider_calls_total[{R}]))", "{{op}} {{outcome}}")], 12, 6, 8, "ops",
    desc="declined = a business outcome; error = transient failure, retried by the consumer.")
add("timeseries", "Courier & conflicts", [q(f"sum(rate(shipments_courier_moved_total[{R}]))", "parcels moved / s"),
                                         q(f"sum(rate(orders_saga_conflicts_total[{R}])) or vector(0)", "saga conflicts / s")], 18, 6, 8, "ops",
    desc="A conflict is an event that contradicts the order (e.g. shipped after cancel): needs a human.")
y += 8

row("Gateway — the public entry point (REST proxy, GraphQL, live subscriptions)")
GW = 'service_name="gateway"'
add("timeseries", "Requests by route & status", [q(f"sum by (http_route, http_response_status_code) (rate(http_server_request_duration_seconds_count{{{GW}}}[{R}]))", "{{http_route}} {{http_response_status_code}}")], 0, 6, 8, "reqps",
    desc="/v1/... routes are proxied to the owning service; /graphql is the GraphQL API (WebSocket and SSE included).")
add("timeseries", "GraphQL responses", [q(f"sum by (operation, outcome) (rate(gateway_graphql_operations_total[{R}]))", "{{operation}} {{outcome}}")], 6, 6, 8, "ops",
    desc="One per query or mutation, and one per event a subscription pushes. error = at least one field failed (see extensions.code).")
add("timeseries", "Live subscriptions & rate limiting", [q("sum(gateway_subscriptions_active) or vector(0)", "live subscriptions"),
                                                        q(f"sum by (caller) (rate(gateway_ratelimited_total[{R}])) or vector(0)", "429s / s: {{caller}}")], 12, 6, 8, "short",
    desc="Subscriptions are per replica. 429s by caller: user = over the per-user limit, anonymous = over the per-IP limit.")
add("timeseries", "p95 upstream latency (gateway → services)", [q(f"histogram_quantile(0.95, sum by (le, server_address) (rate(http_client_request_duration_seconds_bucket{{{GW}}}[{R}])))", "{{server_address}}")], 18, 6, 8, "s",
    desc="The gateway's own calls to each service: proxied requests and GraphQL resolvers.")
y += 8

row("HTTP — RED (otelhttp, labelled by ServeMux route)")
add("timeseries", "Request rate by route", [q(f"sum by (service_name, http_route) (rate(http_server_request_duration_seconds_count[{R}]))", "{{service_name}} {{http_route}}")], 0, 8, 8, "reqps")
add("timeseries", "Responses by status code", [q(f"sum by (service_name, http_response_status_code) (rate(http_server_request_duration_seconds_count[{R}]))", "{{service_name}} {{http_response_status_code}}")], 8, 8, 8, "reqps")
add("timeseries", "p95 latency by route", [q(f"histogram_quantile(0.95, sum by (le, service_name, http_route) (rate(http_server_request_duration_seconds_bucket[{R}])))", "{{service_name}} {{http_route}}")], 16, 8, 8, "s")
y += 8

row("gRPC — service to service (otelgrpc)")
add("timeseries", "Server calls by method & code", [q(f"sum by (service_name, rpc_method, rpc_response_status_code) (rate(rpc_server_call_duration_seconds_count{{rpc_service!~\"grpc.health.*\"}}[{R}]))", "{{service_name}} {{rpc_method}} {{rpc_response_status_code}}")], 0, 8, 8, "reqps")
add("timeseries", "p95 server latency", [q(f"histogram_quantile(0.95, sum by (le, service_name, rpc_method) (rate(rpc_server_call_duration_seconds_bucket{{rpc_service!~\"grpc.health.*\"}}[{R}])))", "{{service_name}} {{rpc_method}}")], 8, 8, 8, "s")
add("timeseries", "p95 client latency (callers)", [q(f"histogram_quantile(0.95, sum by (le, service_name, rpc_method) (rate(rpc_client_call_duration_seconds_bucket{{rpc_service!~\"grpc.health.*\"}}[{R}])))", "{{service_name}} → {{rpc_method}}")], 16, 8, 8, "s",
    desc="Client minus server latency ≈ network + serialisation + retries.")
y += 8

row("Database — Postgres (otelsql)")
OPS = 'db_operation_name=~"sql.conn.(query|exec)|sql.tx.(commit|rollback)"'
add("timeseries", "Database operations / s", [q(f"sum by (service_name, db_operation_name) (rate(db_client_operation_duration_seconds_count{{{OPS}}}[{R}]))", "{{service_name}} {{db_operation_name}}")], 0, 8, 8, "ops",
    desc="Rollbacks on inventory are normal: a reservation that runs out of stock rolls back its transaction.")
add("timeseries", "p95 database latency", [q(f"histogram_quantile(0.95, sum by (le, service_name, db_operation_name) (rate(db_client_operation_duration_seconds_bucket{{{OPS}}}[{R}])))", "{{service_name}} {{db_operation_name}}")], 8, 8, 8, "s")
add("timeseries", "Connection pool", [q('sum by (service_name, status) (db_sql_connection_open)', "{{service_name}} {{status}}"),
                                       q(f"sum by (service_name) (rate(db_sql_connection_wait_total[{R}]))", "{{service_name}} waits/s")], 16, 8, 8, "short",
    desc="Steady waits/s means requests queue for a connection: raise SetMaxOpenConns or find slow queries.")
y += 8

row("Messaging — outbox ➜ NATS JetStream ➜ consumers")
add("timeseries", "Events published / s", [q(f"sum by (messaging_destination_name) (rate(outbox_published_total[{R}]))", "{{messaging_destination_name}}")], 0, 6, 8, "ops",
    desc="Outbox rows the order relay handed to NATS.")
add("timeseries", "Outbox lag p95", [q(f"histogram_quantile(0.95, sum by (le) (rate(outbox_lag_seconds_bucket[{R}])))", "p95")], 6, 6, 8, "s",
    desc="Commit to broker acknowledgement. ~poll interval normally; grows while NATS is down (events wait safely).")
add("timeseries", "Consumer backlog", [q('sum by (messaging_consumer_group_name, state) (messaging_consumer_backlog)', "{{messaging_consumer_group_name}} {{state}}")], 12, 6, 8, "short",
    desc="pending = in the stream, not yet delivered; unacked = being processed or awaiting retry.")
add("timeseries", "Consumer outcomes / s", [q(f"sum by (service_name, outcome) (rate(messaging_process_duration_seconds_count[{R}]))", "{{service_name}} {{outcome}}")], 18, 6, 8, "ops",
    desc="ack = done; retry = will be redelivered with backoff; term / dead_letter = dropped (check the logs).")
y += 8

row("Logs & traces")
add("logs", "Service logs (click a trace_id to open the trace)", [{"expr": '{service_name=~"gateway|order|inventory|payment|shipping|cart|customer|notification"}', "queryType": "range"}], 0, 14, 12, ds=L,
    extra={"options": {"showTime": True, "wrapLogMessage": True, "enableLogDetails": True, "sortOrder": "Descending"}})
add("table", "Recent order traces", [{"query": '{resource.service.name=~"gateway|order|cart" && kind=server && name=~"POST.*"}', "queryType": "traceql", "limit": 20, "tableType": "traces"}], 14, 10, 12, ds=T)

json.dump({
    "uid": "microservice-overview", "title": "Microservice overview", "tags": ["microservice", "go"],
    "timezone": "browser", "schemaVersion": 39, "refresh": "10s",
    "time": {"from": "now-30m", "to": "now"}, "panels": panels,
}, sys.stdout, indent=2)
