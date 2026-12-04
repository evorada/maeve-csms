-- The CDRs are lost. The transactions, their meter values, their tariff versions and their
-- costs stay: after a new up migration every ended transaction gets a CDR again, with a
-- new id.
DROP TRIGGER IF EXISTS cdrs_no_update ON cdrs;
DROP FUNCTION IF EXISTS cdrs_immutable();
DROP TABLE IF EXISTS cdrs;
