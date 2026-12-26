-- What is deleted goes for good, as before 000075 (the connectors of an EVSE go with it).
DELETE FROM asset_evses WHERE deleted_at IS NOT NULL;
DELETE FROM asset_locations WHERE deleted_at IS NOT NULL;
DROP INDEX IF EXISTS idx_asset_locations_party;
DROP INDEX IF EXISTS asset_evses_evse_id_unique;
CREATE UNIQUE INDEX IF NOT EXISTS asset_evses_evse_id_unique ON asset_evses(evse_id) WHERE evse_id IS NOT NULL;
ALTER TABLE asset_evses DROP COLUMN IF EXISTS deleted_at;
ALTER TABLE asset_locations DROP COLUMN IF EXISTS deleted_at;
