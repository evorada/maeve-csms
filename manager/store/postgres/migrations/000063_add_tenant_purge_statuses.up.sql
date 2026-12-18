-- A tenant that is purged goes through two more statuses: 'purging' while its data is
-- deleted, and 'purged' when nothing but the row of the tenant is left. From 'purging'
-- on the charge stations of the tenant are refused. The row that is left keeps the org
-- id, the place in the tree, the slug and the org key, so that none of them is given to
-- another tenant and a station key of the tenant is still known as its own.
ALTER TABLE tenants DROP CONSTRAINT IF EXISTS tenants_status_check;
ALTER TABLE tenants ADD CONSTRAINT tenants_status_check
    CHECK (status IN ('active', 'suspended', 'cancelled', 'purging', 'purged'));
