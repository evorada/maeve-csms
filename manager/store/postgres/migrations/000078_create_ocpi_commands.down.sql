-- The commands and the reservations of the eMSPs are gone; a reservation that a charge
-- station accepted stays in reservations.
DROP TABLE IF EXISTS ocpi_reservations;
DROP SEQUENCE IF EXISTS ocpi_ocpp_id_seq;
DROP TABLE IF EXISTS ocpi_commands;
