-- OCPI has no delete of a location or an EVSE: a peer that pulls must still see a deleted
-- EVSE with the status REMOVED, and a deleted location with all its EVSEs REMOVED. A
-- delete through the asset API now sets deleted_at; the connectors of a deleted EVSE stay
-- with it. The asset API does not show what is deleted. A create with the OCPI id of a
-- deleted location (party_ref, ocpi_id) or the OCPP EVSE id of a deleted EVSE
-- (station_key, ocpp_evse_id) brings that record back with its id, so the unique keys stay
-- as they are. The eMI3 id of a deleted EVSE is free for another EVSE.
ALTER TABLE asset_locations ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;
ALTER TABLE asset_evses ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;
DROP INDEX IF EXISTS asset_evses_evse_id_unique;
CREATE UNIQUE INDEX IF NOT EXISTS asset_evses_evse_id_unique ON asset_evses(evse_id)
    WHERE evse_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_asset_locations_party ON asset_locations(org_id, party_ref);
