-- The jobs on the data of the tenants are lost: which exports were asked for, by whom and
-- how they ended. The files that the exports made stay in the file store until their
-- retention deletes them. Nothing else is touched.
DROP TABLE IF EXISTS tenant_data_jobs;
