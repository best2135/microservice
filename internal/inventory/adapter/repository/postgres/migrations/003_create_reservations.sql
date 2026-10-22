-- Stock now moves only through per-order reservations (the saga). The row is
-- also the idempotency record, which replaces applied_operations.
CREATE TABLE reservations (
    order_id   text        PRIMARY KEY,
    status     text        NOT NULL CHECK (status IN ('RESERVED', 'REJECTED', 'RELEASED', 'CANCELLED')),
    reason     text        NOT NULL DEFAULT '',
    product_id text        NOT NULL DEFAULT '',
    lines      jsonb       NOT NULL DEFAULT '[]', -- [{"product_id": "...", "quantity": 2}]
    updated_at timestamptz NOT NULL
);

DROP TABLE applied_operations;

ALTER TABLE products ADD COLUMN low_stock_threshold int NOT NULL DEFAULT 5 CHECK (low_stock_threshold >= 0);
