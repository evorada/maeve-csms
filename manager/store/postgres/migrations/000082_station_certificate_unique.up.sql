-- One row for each certificate of a charge station, so that an update of one certificate
-- can leave the others. Of duplicates the newest stays.
DELETE FROM charge_station_certificates a USING charge_station_certificates b
WHERE a.id < b.id AND a.charge_station_id = b.charge_station_id AND a.certificate_id = b.certificate_id;
ALTER TABLE charge_station_certificates
    ADD CONSTRAINT charge_station_certificates_station_certificate_unique UNIQUE (charge_station_id, certificate_id);
