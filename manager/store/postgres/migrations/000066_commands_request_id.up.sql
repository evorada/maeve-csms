-- The request id of a command: the requestId of an OCPP 2.0.1 request that has one (a
-- GetLog, a GetReport and the like), the remoteStartId of a RequestStartTransaction and
-- the id of a ReserveNow. The notifications that a station sends about such a command
-- name it by this id. NULL for every command stored before, and for the commands of the
-- other actions.
ALTER TABLE commands ADD COLUMN IF NOT EXISTS request_id INTEGER;
CREATE INDEX IF NOT EXISTS commands_station_action_request_id_idx ON commands (station_key, action, request_id)
    WHERE request_id IS NOT NULL;
