-- The request ids of the commands are lost; the request ids in their payloads stay.
DROP INDEX IF EXISTS commands_station_action_request_id_idx;
ALTER TABLE commands DROP COLUMN IF EXISTS request_id;
