-- Transactional outbox: events written in the same transaction as the
-- business change, published by the relay (internal/pkg/outbox). Shared by
-- every producing service; IF NOT EXISTS keeps it safe on databases that
-- created the table before it moved here.
CREATE TABLE IF NOT EXISTS outbox (
    seq          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY, -- publish order
    id           text        NOT NULL UNIQUE,                          -- event ID, Nats-Msg-Id
    subject      text        NOT NULL,
    payload      bytea       NOT NULL,                                 -- protobuf
    headers      jsonb       NOT NULL DEFAULT '{}',                    -- traceparent etc.
    created_at   timestamptz NOT NULL,
    -- Published rows are kept for a while so a repeated event ID is still
    -- recognised and ignored; the relay deletes them after 7 days.
    published_at timestamptz
);

-- The relay's query only ever looks at unpublished rows.
CREATE INDEX IF NOT EXISTS outbox_pending_idx ON outbox (seq) WHERE published_at IS NULL;
CREATE INDEX IF NOT EXISTS outbox_published_at_idx ON outbox (published_at) WHERE published_at IS NOT NULL;
