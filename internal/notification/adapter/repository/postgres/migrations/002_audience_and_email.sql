-- Notifications now go to customers (with the email used) or to the admins.
ALTER TABLE notifications
    ADD COLUMN audience text NOT NULL DEFAULT 'customer' CHECK (audience IN ('customer', 'admins')),
    ADD COLUMN email    text NOT NULL DEFAULT '';

CREATE INDEX notifications_audience_idx ON notifications (audience, created_at DESC);
