-- A worker claims the first due pushes of each connection. The index over all connections
-- goes: with it the planner reads the whole queue of a peer that does not answer to find
-- the pushes of another one.
CREATE INDEX IF NOT EXISTS idx_ocpi_push_queue_next
    ON ocpi_push_queue (connection_id, next_attempt_at, id) WHERE status IN ('pending', 'in_flight');
DROP INDEX IF EXISTS idx_ocpi_push_queue_due;
