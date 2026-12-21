-- The device model of the OCPP 2.0.1 charge stations is lost. The parts of the reports
-- that the up migration removed from the settings of the charge stations
-- (ocpp201.notify_report.*) cannot be brought back.
DROP TABLE IF EXISTS device_model_report_requests;
DROP TABLE IF EXISTS device_model_variables;
