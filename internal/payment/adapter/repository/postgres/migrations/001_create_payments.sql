-- One row per order: the payment's own state machine (see domain.Status).
CREATE TABLE payments (
    order_id       text        PRIMARY KEY,
    customer_id    text        NOT NULL DEFAULT '',
    amount_cents   bigint      NOT NULL DEFAULT 0 CHECK (amount_cents >= 0),
    status         text        NOT NULL CHECK (status IN ('AWAITING_STOCK', 'CHARGED', 'DECLINED', 'REFUNDED', 'CANCELLED')),
    provider_ref   text        NOT NULL DEFAULT '',
    failure_reason text        NOT NULL DEFAULT '',
    version        int         NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL,
    updated_at     timestamptz NOT NULL
);
