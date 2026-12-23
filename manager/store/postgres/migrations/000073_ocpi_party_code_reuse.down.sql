-- A party code is unique among all stored parties again. That fails, and changes nothing,
-- while an org has a retired party and another party with the same code: remove the
-- retired rows that are in the way by hand first.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ocpi_tenant_parties GROUP BY country_code, party_id, role HAVING count(*) > 1) THEN
        RAISE EXCEPTION 'ocpi_tenant_parties has more than one party with the same code (country_code, party_id, role); remove the retired ones that are in the way before this migration is undone';
    END IF;
END $$;
DROP INDEX IF EXISTS idx_ocpi_tenant_parties_code;
DROP INDEX IF EXISTS ocpi_tenant_parties_code_unique;
ALTER TABLE ocpi_tenant_parties ADD CONSTRAINT ocpi_tenant_parties_code_unique UNIQUE (country_code, party_id, role);
