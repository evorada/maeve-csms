-- The OCPI sessions, CDRs and authorizations of the multi-party OCPI role are gone.
DROP TABLE IF EXISTS ocpi_cdrs;
DROP TABLE IF EXISTS ocpi_sessions;
DROP TABLE IF EXISTS ocpi_authorizations;
ALTER TABLE ocpi_connections DROP CONSTRAINT IF EXISTS ocpi_connections_org_unique;
