ALTER TABLE endpoints ADD COLUMN last_delivery_status TEXT
    CHECK (last_delivery_status IN ('pending','queued','in_flight','succeeded','dead'));
CREATE INDEX endpoints_last_delivery_status_idx ON endpoints (last_delivery_status);