// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
)

// roundTrip reads a message of the schema into the type and writes it again: what is
// written is the message, and both are valid.
func roundTrip[T any](t *testing.T, schema, message string) {
	t.Helper()
	require.NoError(t, schemas.Validate(json.RawMessage(message), schemas.OcppSchemas, schema), "the message is valid")
	var typed T
	require.NoError(t, json.Unmarshal([]byte(message), &typed))
	written, err := json.Marshal(&typed)
	require.NoError(t, err)
	assert.JSONEq(t, message, string(written))
	assert.NoError(t, schemas.Validate(written, schemas.OcppSchemas, schema))
}

func TestCustomerInformationTypesRoundTripAgainstTheSchema(t *testing.T) {
	t.Run("request with every field", func(t *testing.T) {
		roundTrip[ocpp201.CustomerInformationRequestJson](t, "ocpp201/CustomerInformationRequest.json",
			`{"customData":{"vendorId":"com.example"},"requestId":55,"report":true,"clear":true,`+
				`"customerIdentifier":"customer-1","idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"},`+
				`"customerCertificate":{"hashAlgorithm":"SHA256","issuerNameHash":"aa","issuerKeyHash":"bb","serialNumber":"01"}}`)
	})
	t.Run("request with the required fields", func(t *testing.T) {
		roundTrip[ocpp201.CustomerInformationRequestJson](t, "ocpp201/CustomerInformationRequest.json",
			`{"requestId":0,"report":false,"clear":false}`)
	})
	for _, status := range []ocpp201.CustomerInformationStatusEnumType{
		ocpp201.CustomerInformationStatusEnumTypeAccepted,
		ocpp201.CustomerInformationStatusEnumTypeRejected,
		ocpp201.CustomerInformationStatusEnumTypeInvalid,
	} {
		t.Run("response "+string(status), func(t *testing.T) {
			roundTrip[ocpp201.CustomerInformationResponseJson](t, "ocpp201/CustomerInformationResponse.json",
				`{"status":"`+string(status)+`","statusInfo":{"reasonCode":"UnknownCustomer","additionalInfo":"none"}}`)
		})
	}
	t.Run("a status that the schema does not have", func(t *testing.T) {
		assert.Error(t, schemas.Validate(json.RawMessage(`{"status":"Unknown"}`), schemas.OcppSchemas,
			"ocpp201/CustomerInformationResponse.json"))
	})
}
