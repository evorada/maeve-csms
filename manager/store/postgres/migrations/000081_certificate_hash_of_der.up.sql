-- The hash of a certificate was the hex encoded SHA-256 hash of its PEM text. The API and
-- the gateway look it up by the base64url encoded (without padding) SHA-256 hash of the
-- DER bytes of its first PEM block, so no certificate was ever found.
DO $$
DECLARE
    c RECORD;
BEGIN
    FOR c IN
        SELECT certificate_hash, org_id,
               substring(certificate_data FROM '-----BEGIN CERTIFICATE-----(.*?)-----END CERTIFICATE-----') AS body
        FROM certificates
    LOOP
        BEGIN
            UPDATE certificates
            SET certificate_hash = rtrim(translate(encode(sha256(decode(c.body, 'base64')), 'base64'), '+/', '-_'), '=')
            WHERE certificate_hash = c.certificate_hash AND org_id = c.org_id AND c.body IS NOT NULL;
        EXCEPTION
            WHEN unique_violation THEN
                -- the org has the same certificate already, from a PEM text with other whitespace
                DELETE FROM certificates WHERE certificate_hash = c.certificate_hash AND org_id = c.org_id;
            WHEN data_exception THEN
                -- not a certificate: nothing can look it up, it stays as it is
                NULL;
        END;
    END LOOP;
END
$$;
