CREATE INDEX IF NOT EXISTS idx_ocpi_push_queue_due
    ON ocpi_push_queue (next_attempt_at, id) WHERE status IN ('pending', 'in_flight');
DROP INDEX IF EXISTS idx_ocpi_push_queue_next;
