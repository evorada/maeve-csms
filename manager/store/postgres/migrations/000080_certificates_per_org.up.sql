-- A certificate belongs to the org that uploaded it or whose charge station it was issued
-- for. Orgs that have the same certificate each have a row of their own, so that no org
-- can change or delete what another one has. The rows there are belong to the legacy org.
ALTER TABLE certificates ADD COLUMN org_id UUID NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000';
ALTER TABLE certificates ALTER COLUMN org_id DROP DEFAULT;
ALTER TABLE certificates DROP CONSTRAINT certificates_pkey;
ALTER TABLE certificates ADD CONSTRAINT certificates_pkey PRIMARY KEY (certificate_hash, org_id);
