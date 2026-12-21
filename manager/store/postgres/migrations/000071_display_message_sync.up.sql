-- What a charge station did with each display message, and whose it is.
--
-- sync_status: pending while the charge station has not answered the SetDisplayMessage
-- (command_id), accepted or rejected (sync_error: the DisplayMessageStatusEnumType of
-- the answer) once it has, clearing while it has not answered the ClearDisplayMessage
-- (command_id), reported for a message that only a report of the charge station
-- (NotifyDisplayMessages) named. source says whether the CSMS set the message ('csms') or
-- only the charge station has it ('station'). display is the component that shows the
-- message (OCPP ComponentType). reported_request_id is the request id of the last report
-- that named the message; missing_on_station says that the last report of every message of
-- the charge station did not name this message of the CSMS. The messages that are there
-- were set through the API: they are messages of the CSMS that the charge station has.
--
-- org_id is the org of the charge station: the one it had when the row was written, which
-- a transfer of the charge station changes. The rows of an org are exported and purged by
-- it. The rows that are there get the org that their charge station has now, or the
-- legacy org when it is not registered.
ALTER TABLE display_messages
    ADD COLUMN IF NOT EXISTS org_id              UUID,
    ADD COLUMN IF NOT EXISTS sync_status         VARCHAR(16) NOT NULL DEFAULT 'accepted',
    ADD COLUMN IF NOT EXISTS sync_error          VARCHAR(32),
    ADD COLUMN IF NOT EXISTS command_id          UUID,
    ADD COLUMN IF NOT EXISTS display             JSONB,
    ADD COLUMN IF NOT EXISTS source              VARCHAR(8)  NOT NULL DEFAULT 'csms',
    ADD COLUMN IF NOT EXISTS missing_on_station  BOOLEAN     NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS reported_request_id INTEGER;
ALTER TABLE display_messages DROP CONSTRAINT IF EXISTS display_messages_sync_status_check;
ALTER TABLE display_messages ADD CONSTRAINT display_messages_sync_status_check
    CHECK (sync_status IN ('pending', 'accepted', 'rejected', 'clearing', 'reported'));
ALTER TABLE display_messages DROP CONSTRAINT IF EXISTS display_messages_source_check;
ALTER TABLE display_messages ADD CONSTRAINT display_messages_source_check CHECK (source IN ('csms', 'station'));
UPDATE display_messages d
SET org_id = COALESCE((SELECT cs.org_id FROM charge_stations cs WHERE cs.charge_station_id = d.charge_station_id),
    '00000000-0000-0000-0000-000000000000'::uuid)
WHERE d.org_id IS NULL;
ALTER TABLE display_messages ALTER COLUMN org_id SET NOT NULL;
CREATE INDEX IF NOT EXISTS idx_display_messages_org ON display_messages (org_id);
