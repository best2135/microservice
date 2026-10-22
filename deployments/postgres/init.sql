-- Runs once, when the data volume is first created.
-- Database per service: each service owns its schema and nobody else can
-- read or write it. Passwords are for local development only.
CREATE ROLE order_svc LOGIN PASSWORD 'order';
CREATE DATABASE orders OWNER order_svc;
REVOKE CONNECT ON DATABASE orders FROM PUBLIC;

CREATE ROLE inventory_svc LOGIN PASSWORD 'inventory';
CREATE DATABASE inventory OWNER inventory_svc;
REVOKE CONNECT ON DATABASE inventory FROM PUBLIC;

CREATE ROLE notification_svc LOGIN PASSWORD 'notification';
CREATE DATABASE notifications OWNER notification_svc;
REVOKE CONNECT ON DATABASE notifications FROM PUBLIC;

CREATE ROLE customer_svc LOGIN PASSWORD 'customer';
CREATE DATABASE customers OWNER customer_svc;
REVOKE CONNECT ON DATABASE customers FROM PUBLIC;

CREATE ROLE payment_svc LOGIN PASSWORD 'payment';
CREATE DATABASE payments OWNER payment_svc;
REVOKE CONNECT ON DATABASE payments FROM PUBLIC;

CREATE ROLE shipping_svc LOGIN PASSWORD 'shipping';
CREATE DATABASE shipments OWNER shipping_svc;
REVOKE CONNECT ON DATABASE shipments FROM PUBLIC;

CREATE ROLE cart_svc LOGIN PASSWORD 'cart';
CREATE DATABASE carts OWNER cart_svc;
REVOKE CONNECT ON DATABASE carts FROM PUBLIC;

-- Scratch database for `make test-integration` (each test gets its own schema).
CREATE DATABASE test;
