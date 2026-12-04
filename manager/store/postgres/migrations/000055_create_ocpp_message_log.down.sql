-- The message log is lost: the table with all its partitions, and the tables of the days
-- that a prune detached and did not drop (it was interrupted between the two).
DROP TABLE IF EXISTS ocpp_message_log;

DO $$
DECLARE
    detached regclass;
BEGIN
    FOR detached IN
        SELECT c.oid::regclass FROM pg_class c
        WHERE c.relkind = 'r' AND c.relname ~ '^ocpp_message_log_p[0-9]{8}$' AND pg_table_is_visible(c.oid)
    LOOP
        EXECUTE 'DROP TABLE IF EXISTS ' || detached::text;
    END LOOP;
END $$;
