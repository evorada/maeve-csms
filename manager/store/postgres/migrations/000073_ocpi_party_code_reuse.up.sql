-- A party code (country_code, party_id, role) is unique among the parties that are not
-- retired, no longer among all stored parties: a new party of an org may take the code of
-- a retired party of the same org. The retired row keeps its id and its connections. That
-- no other org takes a code that a party of an org has or had is checked by the sync of
-- the parties, in its transaction; a purge of the org frees its codes.
ALTER TABLE ocpi_tenant_parties DROP CONSTRAINT ocpi_tenant_parties_code_unique;
CREATE UNIQUE INDEX ocpi_tenant_parties_code_unique ON ocpi_tenant_parties (country_code, party_id, role)
    WHERE status <> 'retired';
-- the check of the sync looks at every party with the code, retired ones included
CREATE INDEX idx_ocpi_tenant_parties_code ON ocpi_tenant_parties (country_code, party_id, role, org_id);
