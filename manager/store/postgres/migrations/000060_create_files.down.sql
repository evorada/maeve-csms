-- The records of the files and their FTP credentials are lost. The content of the files
-- is not in the database: the objects stay in the object store, and nothing says any more
-- to which file they belong. Nothing else is touched.
DROP TABLE IF EXISTS file_credentials;
DROP TABLE IF EXISTS files;
