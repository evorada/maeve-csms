-- one row is left of a certificate that several orgs have
DELETE FROM certificates c USING certificates other
WHERE c.certificate_hash = other.certificate_hash AND c.org_id > other.org_id;
ALTER TABLE certificates DROP CONSTRAINT certificates_pkey;
ALTER TABLE certificates ADD CONSTRAINT certificates_pkey PRIMARY KEY (certificate_hash);
ALTER TABLE certificates DROP COLUMN org_id;
