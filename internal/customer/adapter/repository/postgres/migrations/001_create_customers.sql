CREATE TABLE customers (
    id         text        PRIMARY KEY, -- the identity provider's subject
    name       text        NOT NULL,
    email      text        NOT NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    -- One default shipping address; all NULL until the customer adds one.
    ship_name        text,
    ship_line1       text,
    ship_line2       text,
    ship_city        text,
    ship_postal_code text,
    ship_country     text,
    CHECK ((ship_line1 IS NULL) = (ship_country IS NULL))
);
