-- The parties, connections, push queue and location index of the multi-party OCPI role
-- are gone; the legacy OCPI tables stay.
DROP TABLE IF EXISTS ocpi_location_index;
DROP TABLE IF EXISTS ocpi_push_queue;
DROP TABLE IF EXISTS ocpi_hub_parties;
DROP TABLE IF EXISTS ocpi_connection_modules;
DROP TABLE IF EXISTS ocpi_connections;
DROP TABLE IF EXISTS ocpi_tenant_parties;
DROP FUNCTION IF EXISTS ocpi_push_rank(TEXT);
