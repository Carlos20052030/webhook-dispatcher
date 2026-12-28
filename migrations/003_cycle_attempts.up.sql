ALTER TABLE deliveries ADD COLUMN cycle_attempts INT NOT NULL DEFAULT 0;
UPDATE deliveries SET cycle_attempts = attempts WHERE status IN ('pending', 'queued', 'in_flight');
