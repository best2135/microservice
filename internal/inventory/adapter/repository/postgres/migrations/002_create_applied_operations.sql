-- Idempotency keys for UpdateManyOnce. The key is inserted in the same
-- transaction as the stock change, so "stock released" and "this event was
-- handled" are recorded together or not at all.
CREATE TABLE applied_operations (
    key        text        PRIMARY KEY,
    applied_at timestamptz NOT NULL DEFAULT now()
);
