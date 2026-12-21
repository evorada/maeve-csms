-- The device model of the OCPP 2.0.1 charge stations: one row for each attribute (Actual,
-- Target, MinSet, MaxSet) of each variable of each component that a charge station
-- reported (NotifyReport) or answered about (GetVariables, SetVariables). The
-- characteristics of the variable (data type, unit, limits, list of values, monitoring)
-- are repeated on each of its attributes. The widths are the limits of OCPP 2.0.1.
--
-- A key is the charge station, the component (name, instance, EVSE, connector), the
-- variable (name, instance) and the attribute type: a missing instance, EVSE or connector
-- is NULL, and two NULLs are the same key (NULLS NOT DISTINCT, PostgreSQL 15 or later).
--
-- org_id is the org of the charge station when the row was last written; the rows of an
-- org go with DeleteDeviceModelForOrg, and with the purge of its tenant. A WriteOnly
-- attribute, such as the password of the charge station, never has a value here.
CREATE TABLE IF NOT EXISTS device_model_variables (
    id                  BIGSERIAL PRIMARY KEY,
    org_id              UUID          NOT NULL,
    station_key         VARCHAR(80)   NOT NULL,
    component_name      VARCHAR(50)   NOT NULL,
    component_instance  VARCHAR(50),
    evse_id             INTEGER,
    connector_id        INTEGER,
    variable_name       VARCHAR(50)   NOT NULL,
    variable_instance   VARCHAR(50),
    attribute_type      VARCHAR(8)    NOT NULL DEFAULT 'Actual',
    value               VARCHAR(2500),
    mutability          VARCHAR(10),
    persistent          BOOLEAN,
    constant            BOOLEAN,
    data_type           VARCHAR(16),
    unit                VARCHAR(16),
    min_limit           DOUBLE PRECISION,
    max_limit           DOUBLE PRECISION,
    values_list         VARCHAR(1000),
    supports_monitoring BOOLEAN,
    source              VARCHAR(8)    NOT NULL,
    report_request_id   INTEGER,
    value_status        VARCHAR(32),
    updated_at          TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
    CONSTRAINT device_model_variables_key UNIQUE NULLS NOT DISTINCT
        (station_key, component_name, component_instance, evse_id, connector_id,
         variable_name, variable_instance, attribute_type),
    CONSTRAINT device_model_variables_attribute_type_check
        CHECK (attribute_type IN ('Actual', 'Target', 'MinSet', 'MaxSet')),
    CONSTRAINT device_model_variables_source_check CHECK (source IN ('report', 'get', 'set')),
    CONSTRAINT device_model_variables_write_only_check CHECK (mutability IS DISTINCT FROM 'WriteOnly' OR value IS NULL)
);

-- the variables of a charge station by component and variable (ListDeviceModelVariables,
-- GetDeviceModelVariable), and the rows of an org, for its purge
CREATE INDEX IF NOT EXISTS idx_device_model_variables_lookup
    ON device_model_variables (station_key, component_name, variable_name);
CREATE INDEX IF NOT EXISTS idx_device_model_variables_org ON device_model_variables (org_id);

-- The reports of its device model that a charge station was asked for (GetBaseReport,
-- GetReport), or sent without being asked: Requested until the charge station answers,
-- then the status of its answer, Receiving while the parts of the report arrive and
-- Complete after the last part. frames counts the parts that were stored.
CREATE TABLE IF NOT EXISTS device_model_report_requests (
    org_id       UUID        NOT NULL,
    station_key  VARCHAR(80) NOT NULL,
    request_id   INTEGER     NOT NULL,
    kind         VARCHAR(8)  NOT NULL,
    report_base  VARCHAR(32),
    status       VARCHAR(16) NOT NULL,
    command_id   UUID,
    requested_at TIMESTAMPTZ NOT NULL,
    generated_at TIMESTAMPTZ,
    last_seq_no  INTEGER,
    frames       INTEGER     NOT NULL DEFAULT 0,
    completed_at TIMESTAMPTZ,
    PRIMARY KEY (station_key, request_id),
    CONSTRAINT device_model_report_requests_kind_check CHECK (kind IN ('base', 'custom')),
    CONSTRAINT device_model_report_requests_frames_check CHECK (frames >= 0)
);

-- the rows of an org, for its purge
CREATE INDEX IF NOT EXISTS idx_device_model_report_requests_org ON device_model_report_requests (org_id);

-- Before, the manager kept each part of a report (NotifyReport) as a setting of its charge
-- station, under the keys ocpp201.notify_report.request.<request id>.seq.<seqNo>. Nothing
-- reads them: the reports now go to the device model above. They are removed, and
-- nothing else. Settings that are not a JSON object are left alone: a migration that
-- fails on old data stops the manager from starting.
UPDATE charge_station_settings s
SET settings = s.settings - k.setting_keys, updated_at = NOW()
FROM (
    SELECT c.charge_station_id, array_agg(setting_key) AS setting_keys
    FROM charge_station_settings c,
         jsonb_object_keys(CASE WHEN jsonb_typeof(c.settings) = 'object' THEN c.settings ELSE '{}'::jsonb END) AS setting_key
    WHERE starts_with(setting_key, 'ocpp201.notify_report.')
    GROUP BY c.charge_station_id
) k
WHERE s.charge_station_id = k.charge_station_id;
