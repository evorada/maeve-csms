-- What was recorded about the OCPP 1.6 security extension of the charge stations is
-- lost. Nothing else is touched.
ALTER TABLE charge_stations DROP COLUMN IF EXISTS ocpp16_security_extension;
