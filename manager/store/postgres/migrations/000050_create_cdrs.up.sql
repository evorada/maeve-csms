-- Charge detail records. A CDR is what an ended transaction is charged: when and where it
-- took place, for which token, with which tariff version, its charging periods, its totals
-- and its costs. It is written once and never changed: a correction is a credit CDR
-- (financial_type CREDIT, which refers to the CDR that it takes back) and a new debit CDR
-- with the next revision.
--
-- The location, the token and the tariff version are kept as they were when the CDR was
-- made (location, token, tariff), so that the CDR reads the same after they change.
-- rating_input is what the price was worked out from, for rating the session again.
-- unpriced marks a CDR whose costs of zero are not a price: the transaction had no tariff,
-- or could not be rated (remark says why).
CREATE TABLE IF NOT EXISTS cdrs (
    id                          UUID PRIMARY KEY,
    org_id                      UUID NOT NULL,
    party_ref                   TEXT,
    country_code                CHAR(2),
    party_id                    VARCHAR(3),
    ocpi_id                     VARCHAR(39) NOT NULL,
    station_key                 VARCHAR(80) NOT NULL,
    transaction_id              VARCHAR(36) NOT NULL,
    revision                    INT NOT NULL DEFAULT 0 CHECK (revision >= 0),
    financial_type              TEXT NOT NULL CHECK (financial_type IN ('DEBIT', 'CREDIT')),
    credit_reference_id         UUID REFERENCES cdrs(id),
    start_date_time             TIMESTAMPTZ NOT NULL,
    end_date_time               TIMESTAMPTZ NOT NULL,
    auth_method                 TEXT NOT NULL,
    authorization_reference     TEXT,
    token                       JSONB NOT NULL,
    token_uid                   TEXT NOT NULL,
    contract_id                 TEXT,
    emsp_country_code           CHAR(2),
    emsp_party_id               VARCHAR(3),
    location                    JSONB,
    location_id                 UUID,
    evse_uid                    UUID,
    connector_uid               UUID,
    meter_id                    TEXT,
    meter_start_wh              BIGINT,
    meter_stop_wh               BIGINT,
    currency                    CHAR(3) NOT NULL,
    tariff_id                   UUID,
    tariff_version              INT,
    tariff_source               TEXT,
    tariff                      JSONB,
    charging_periods            JSONB NOT NULL,
    price_breakdown             JSONB NOT NULL,
    rating_input                JSONB NOT NULL,
    total_energy_wh             BIGINT NOT NULL,
    total_time_s                BIGINT NOT NULL,
    total_charging_s            BIGINT NOT NULL,
    total_parking_s             BIGINT NOT NULL,
    total_cost_excl_vat         NUMERIC(14,4) NOT NULL,
    total_cost_incl_vat         NUMERIC(14,4) NOT NULL,
    total_fixed_cost_excl_vat   NUMERIC(14,4) NOT NULL,
    total_fixed_cost_incl_vat   NUMERIC(14,4) NOT NULL,
    total_energy_cost_excl_vat  NUMERIC(14,4) NOT NULL,
    total_energy_cost_incl_vat  NUMERIC(14,4) NOT NULL,
    total_time_cost_excl_vat    NUMERIC(14,4) NOT NULL,
    total_time_cost_incl_vat    NUMERIC(14,4) NOT NULL,
    total_parking_cost_excl_vat NUMERIC(14,4) NOT NULL,
    total_parking_cost_incl_vat NUMERIC(14,4) NOT NULL,
    unpriced                    BOOLEAN NOT NULL DEFAULT false,
    remark                      TEXT,
    correction                  JSONB,
    created_at                  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT cdrs_ocpi_id_unique UNIQUE (ocpi_id),
    -- one debit and one credit CDR of a transaction per revision; the index of this
    -- constraint also finds the CDRs of a transaction
    CONSTRAINT cdrs_tx_revision_unique UNIQUE (station_key, transaction_id, revision, financial_type),
    -- a credit CDR says which CDR it takes back, and only a credit CDR does
    CONSTRAINT cdrs_credit_reference_check CHECK ((financial_type = 'CREDIT') = (credit_reference_id IS NOT NULL))
);
-- a CDR is taken back once
CREATE UNIQUE INDEX IF NOT EXISTS cdrs_one_credit_per_debit ON cdrs(credit_reference_id) WHERE credit_reference_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_cdrs_org_start ON cdrs(org_id, start_date_time, id);
CREATE INDEX IF NOT EXISTS idx_cdrs_party_start ON cdrs(party_ref, start_date_time);
CREATE INDEX IF NOT EXISTS idx_cdrs_emsp_start ON cdrs(emsp_country_code, emsp_party_id, start_date_time);

-- No update of a CDR, whoever tries. The rows can still be deleted: that is for the purge
-- of a tenant.
CREATE OR REPLACE FUNCTION cdrs_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'cdrs rows are immutable';
END
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS cdrs_no_update ON cdrs;
CREATE TRIGGER cdrs_no_update BEFORE UPDATE ON cdrs
    FOR EACH ROW EXECUTE FUNCTION cdrs_immutable();
