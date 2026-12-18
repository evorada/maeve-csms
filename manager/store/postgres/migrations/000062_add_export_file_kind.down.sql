-- The records of the export files are lost, because the older constraint does not know
-- their kind, and with them the FTP credentials that name them (there are none: an export
-- is not offered over FTP). The content of the exports is not in the database: the objects
-- stay in the object store, and nothing says any more to which file they belong.
DELETE FROM file_credentials WHERE file_id IN (SELECT id FROM files WHERE kind = 'export');
DELETE FROM files WHERE kind = 'export';
ALTER TABLE files DROP CONSTRAINT IF EXISTS files_kind_check;
ALTER TABLE files ADD CONSTRAINT files_kind_check CHECK (kind IN ('firmware', 'diagnostics', 'log'));
