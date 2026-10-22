-- Address snapshot taken from the customer service when the order is placed.
-- Nullable so orders placed before this migration stay valid.
ALTER TABLE orders
    ADD COLUMN ship_name        text,
    ADD COLUMN ship_line1       text,
    ADD COLUMN ship_line2       text,
    ADD COLUMN ship_city        text,
    ADD COLUMN ship_postal_code text,
    ADD COLUMN ship_country     text;
