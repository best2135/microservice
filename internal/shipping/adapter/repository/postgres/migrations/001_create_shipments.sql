CREATE TABLE shipments (
    order_id         text        PRIMARY KEY,
    customer_id      text        NOT NULL DEFAULT '',
    status           text        NOT NULL CHECK (status IN ('AWAITING_PAYMENT', 'PACKING', 'SHIPPED', 'DELIVERED', 'CANCELLED')),
    ship_name        text        NOT NULL DEFAULT '',
    ship_line1       text        NOT NULL DEFAULT '',
    ship_line2       text        NOT NULL DEFAULT '',
    ship_city        text        NOT NULL DEFAULT '',
    ship_postal_code text        NOT NULL DEFAULT '',
    ship_country     text        NOT NULL DEFAULT '',
    carrier          text        NOT NULL DEFAULT '',
    tracking_number  text        NOT NULL DEFAULT '',
    next_step_at     timestamptz,           -- when the courier moves it next
    version          int         NOT NULL DEFAULT 0,
    created_at       timestamptz NOT NULL,
    updated_at       timestamptz NOT NULL
);

-- The courier's query: what's due, oldest first.
CREATE INDEX shipments_due_idx ON shipments (next_step_at) WHERE next_step_at IS NOT NULL;
