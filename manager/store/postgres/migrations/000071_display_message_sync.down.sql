-- The sync status, source, command, display component, report marks and org of the
-- display messages are lost; the messages stay, also those that only a charge station
-- reported.
DROP INDEX IF EXISTS idx_display_messages_org;
ALTER TABLE display_messages DROP CONSTRAINT IF EXISTS display_messages_source_check;
ALTER TABLE display_messages DROP CONSTRAINT IF EXISTS display_messages_sync_status_check;
ALTER TABLE display_messages
    DROP COLUMN IF EXISTS org_id,
    DROP COLUMN IF EXISTS sync_status,
    DROP COLUMN IF EXISTS sync_error,
    DROP COLUMN IF EXISTS command_id,
    DROP COLUMN IF EXISTS display,
    DROP COLUMN IF EXISTS source,
    DROP COLUMN IF EXISTS missing_on_station,
    DROP COLUMN IF EXISTS reported_request_id;
