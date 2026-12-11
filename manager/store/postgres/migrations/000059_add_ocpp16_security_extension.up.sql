-- Whether an OCPP 1.6 charge station speaks the certificate messages of the OCPP 1.6
-- security extension (SignCertificate, CertificateSigned, InstallCertificate,
-- ExtendedTriggerMessage): true, false, or NULL when that is not known. The stations
-- that are already there are not known: they keep the Plug & Charge DataTransfer
-- messages until they are seen to speak the native ones, or the API says so.
ALTER TABLE charge_stations ADD COLUMN IF NOT EXISTS ocpp16_security_extension BOOLEAN;
