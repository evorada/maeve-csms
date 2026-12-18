-- The older constraint does not know the statuses of a purge. A tenant that is being
-- purged or is purged becomes a cancelled tenant: the data that was deleted does not come
-- back, and the older version of the manager does not refuse its charge stations.
UPDATE tenants SET status = 'cancelled', updated_at = NOW() WHERE status IN ('purging', 'purged');
ALTER TABLE tenants DROP CONSTRAINT IF EXISTS tenants_status_check;
ALTER TABLE tenants ADD CONSTRAINT tenants_status_check
    CHECK (status IN ('active', 'suspended', 'cancelled'));
