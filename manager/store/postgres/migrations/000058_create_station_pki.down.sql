-- The station PKI records are lost: the issuing CAs, the trust anchors of the tenants
-- (their intermediates with the references of their keys, and the CA certificates that
-- they uploaded) and the register of the issued charge station certificates with its
-- revocations. The keys themselves are not in the database and stay where they are.
-- Nothing else is touched.
DROP TABLE IF EXISTS issued_station_certificates;
DROP TABLE IF EXISTS tenant_trust_anchors;
DROP TABLE IF EXISTS platform_issuing_cas;
