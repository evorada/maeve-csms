-- A new kind of file: 'export', the file with the data of a tenant that the manager
-- writes itself when an export is asked for. The constraint of the kinds is replaced, as
-- migration 000060 foresaw.
ALTER TABLE files DROP CONSTRAINT IF EXISTS files_kind_check;
ALTER TABLE files ADD CONSTRAINT files_kind_check CHECK (kind IN ('firmware', 'diagnostics', 'log', 'export'));
