-- The marks are lost; the CDRs that were made stay. A new up migration marks every
-- transaction that has ended by then: also one that ended after the first upgrade and
-- still waits for its CDR, which then gets none. The same holds when 000050 is taken
-- down and applied again as well: its down file says that every ended transaction then
-- gets a CDR again, which was so before this migration.
ALTER TABLE transactions DROP COLUMN IF EXISTS no_cdr;
