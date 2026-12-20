// SPDX-License-Identifier: Apache-2.0

package schemas_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/santhosh-tekuri/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
)

func TestValidateRequest(t *testing.T) {
	req := &ocpp201.BootNotificationRequestJson{
		ChargingStation: ocpp201.ChargingStationType{
			Model:      "SuperTest",
			VendorName: "TW",
		},
		Reason: ocpp201.BootReasonEnumTypePowerUp,
	}
	data, err := json.Marshal(req)
	require.NoError(t, err)

	err = schemas.Validate(data, schemas.OcppSchemas, "ocpp201/BootNotificationRequest.json")
	assert.NoError(t, err)
	var valError *jsonschema.ValidationError
	if errors.As(err, &valError) {
		t.Log(valError.Message)
	}
}

func TestValidateInvalidRequest(t *testing.T) {
	req := &ocpp201.BootNotificationRequestJson{
		ChargingStation: ocpp201.ChargingStationType{
			Model:      "SuperTest",
			VendorName: "TW",
		},
	}
	data, err := json.Marshal(req)
	require.NoError(t, err)

	err = schemas.Validate(data, schemas.OcppSchemas, "ocpp201/BootNotificationRequest.json")
	var valError *jsonschema.ValidationError
	assert.ErrorAs(t, err, &valError)
}

func TestValidateWithMissingSchemaIsNotAValidationError(t *testing.T) {
	err := schemas.Validate([]byte("{}"), schemas.OcppSchemas, "ocpp201/DoesNotExist.json")
	require.Error(t, err)
	var valError *jsonschema.ValidationError
	assert.False(t, errors.As(err, &valError), "a missing schema must not be reported as a validation error")
}

func TestCompile(t *testing.T) {
	schema, err := schemas.Compile(schemas.OcppSchemas, "ocpp201/HeartbeatRequest.json")
	require.NoError(t, err)
	assert.NotNil(t, schema)

	_, err = schemas.Compile(schemas.OcppSchemas, "ocpp201/DoesNotExist.json")
	assert.Error(t, err)
}

// The validator divides binary floating point numbers, for which 1.3 is no multiple of
// 0.1: such a value is a multiple in decimal, and what comes after it is still checked.
func TestValidateTakesDecimalMultiples(t *testing.T) {
	profile := func(limit, minChargingRate, extra string) json.RawMessage {
		return json.RawMessage(`{"connectorId":1,"csChargingProfiles":{"chargingProfileId":1,"stackLevel":0,` +
			`"chargingProfilePurpose":"TxProfile","chargingProfileKind":"Absolute","chargingSchedule":{"chargingRateUnit":"A",` +
			`"minChargingRate":` + minChargingRate + `,"chargingSchedulePeriod":[{"startPeriod":0,"limit":16},{"startPeriod":60,"limit":` + limit + `}` +
			extra + `]}}}`)
	}

	for _, valid := range []json.RawMessage{
		profile("1.3", "2.1", ""),
		profile("10.4", "0.1", ""),
		profile("1.3e1", "16", `,{"startPeriod":120,"limit":9.9}`),
	} {
		assert.NoError(t, schemas.Validate(valid, schemas.OcppSchemas, "ocpp16/SetChargingProfile.json"), string(valid))
	}

	for name, invalid := range map[string]json.RawMessage{
		"two decimals":                       profile("10.04", "1", ""),
		"two decimals after a false failure": profile("1.3", "2.15", ""),
		"another failure after it":           profile("1.3", "2.1", `,{"startPeriod":"late","limit":1}`),
	} {
		err := schemas.Validate(invalid, schemas.OcppSchemas, "ocpp16/SetChargingProfile.json")
		var validationErr *jsonschema.ValidationError
		assert.True(t, errors.As(err, &validationErr), "%s: %v", name, err)
	}

	// the answers of the charge stations too
	assert.NoError(t, schemas.Validate(json.RawMessage(`{"status":"Accepted","connectorId":1,"chargingSchedule":`+
		`{"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":10.4}]}}`),
		schemas.OcppSchemas, "ocpp16/GetCompositeScheduleResponse.json"))
}
