-- The trace context of the request that started the shipment (payment
-- succeeded). The courier runs on a timer with no request of its own, so it
-- resumes this one: shipped and delivered join the order's trace.
ALTER TABLE shipments ADD COLUMN trace_headers jsonb NOT NULL DEFAULT '{}';
