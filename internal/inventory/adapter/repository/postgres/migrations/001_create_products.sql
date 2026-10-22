CREATE TABLE products (
    id          text   PRIMARY KEY,
    name        text   NOT NULL,
    price_cents bigint NOT NULL CHECK (price_cents > 0),
    -- Last line of defence: even a buggy adapter can never oversell.
    stock       int    NOT NULL CHECK (stock >= 0)
);
