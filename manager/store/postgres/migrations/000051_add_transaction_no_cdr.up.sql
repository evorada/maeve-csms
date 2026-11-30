-- CDRs are made for the transactions that end from now on. no_cdr marks a transaction
-- that gets none: every transaction that had already ended when this migration ran, so
-- that the first start with CDRs makes no CDR and no cdr.created event for the sessions
-- of the past.
--
-- What counts is the row as it is now, not the time of the stop: a transaction that runs
-- now, and one that the manager first hears of later, gets its CDR also when its charge
-- station reports a stop time from before this migration (it was offline). A transaction
-- that has a CDR already keeps it.
--
-- To give one of the marked transactions its CDR after all, clear its mark by hand:
--   UPDATE transactions SET no_cdr = false WHERE charge_station_id = '...' AND id = '...';
-- The job that makes the missing CDRs makes it at its next run, with its event.
--
-- The column is filled where it is NULL, so the transactions are marked once: applying
-- this file again marks no transaction that has ended since.
ALTER TABLE transactions ADD COLUMN IF NOT EXISTS no_cdr BOOLEAN;
UPDATE transactions SET no_cdr = (stop_timestamp IS NOT NULL) WHERE no_cdr IS NULL;
ALTER TABLE transactions ALTER COLUMN no_cdr SET DEFAULT false;
ALTER TABLE transactions ALTER COLUMN no_cdr SET NOT NULL;
