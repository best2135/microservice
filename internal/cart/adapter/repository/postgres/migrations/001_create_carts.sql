CREATE TABLE carts (
    customer_id text        PRIMARY KEY,
    coupon_code text        NOT NULL DEFAULT '',
    version     int         NOT NULL,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL
);

-- The expiry worker's query: what's been idle longest.
CREATE INDEX carts_updated_at_idx ON carts (updated_at);

CREATE TABLE cart_items (
    customer_id text NOT NULL REFERENCES carts (customer_id) ON DELETE CASCADE,
    line_no     int  NOT NULL,
    product_id  text NOT NULL,
    quantity    int  NOT NULL CHECK (quantity > 0),
    PRIMARY KEY (customer_id, line_no)
);
