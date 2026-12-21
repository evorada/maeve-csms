-- Before, the manager kept the reports of OCPP 2.0.1 charge stations on a customer
-- (NotifyCustomerInformation) as settings of their charge station, under the keys
-- ocpp201.customer_information.<request id>.<seqNo>. The reports now go to the
-- CustomerInformation command that asked for them. The keys are personal data that no
-- command can be found for, and nothing reads them: they are removed, and nothing else.
-- Settings that are not a JSON object are left alone: a migration that fails on old data
-- stops the manager from starting.
UPDATE charge_station_settings s
SET settings = s.settings - k.setting_keys, updated_at = NOW()
FROM (
    SELECT c.charge_station_id, array_agg(setting_key) AS setting_keys
    FROM charge_station_settings c,
         jsonb_object_keys(CASE WHEN jsonb_typeof(c.settings) = 'object' THEN c.settings ELSE '{}'::jsonb END) AS setting_key
    WHERE starts_with(setting_key, 'ocpp201.customer_information.')
    GROUP BY c.charge_station_id
) k
WHERE s.charge_station_id = k.charge_station_id;
