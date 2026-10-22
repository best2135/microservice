-- The order lifecycle becomes a saga: new statuses, a version for optimistic
-- locking, a failure reason, and coupons.
ALTER TABLE orders DROP CONSTRAINT orders_status_check;
ALTER TABLE orders ADD CONSTRAINT orders_status_check CHECK (status IN
    ('PENDING', 'AWAITING_PAYMENT', 'CONFIRMED', 'SHIPPED', 'DELIVERED', 'CANCELLED', 'FAILED'));

ALTER TABLE orders
    ADD COLUMN version        int    NOT NULL DEFAULT 0,
    ADD COLUMN failure_reason text   NOT NULL DEFAULT '',
    ADD COLUMN coupon_code    text,
    ADD COLUMN discount_cents bigint NOT NULL DEFAULT 0 CHECK (discount_cents >= 0);

CREATE TABLE coupons (
    code               text        PRIMARY KEY,
    percent_off        int         NOT NULL DEFAULT 0 CHECK (percent_off BETWEEN 0 AND 100),
    amount_off_cents   bigint      NOT NULL DEFAULT 0 CHECK (amount_off_cents >= 0),
    min_subtotal_cents bigint      NOT NULL DEFAULT 0 CHECK (min_subtotal_cents >= 0),
    expires_at         timestamptz NOT NULL,
    max_redemptions    int         NOT NULL CHECK (max_redemptions >= 1),
    -- The usage limit is enforced by the database, not just the code: no
    -- interleaving of concurrent orders can push it past the maximum.
    redemptions        int         NOT NULL DEFAULT 0 CHECK (redemptions BETWEEN 0 AND max_redemptions),
    created_at         timestamptz NOT NULL
);
