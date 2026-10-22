-- "My orders", newest first, without scanning every customer's orders.
CREATE INDEX orders_customer_created_idx ON orders (customer_id, created_at DESC, id DESC);
