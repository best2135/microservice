CREATE TABLE notifications (
    id          text        PRIMARY KEY, -- the event ID: one notification per event
    customer_id text        NOT NULL,
    order_id    text        NOT NULL,
    kind        text        NOT NULL,
    message     text        NOT NULL,
    created_at  timestamptz NOT NULL
);

CREATE INDEX notifications_customer_idx ON notifications (customer_id, created_at DESC);
