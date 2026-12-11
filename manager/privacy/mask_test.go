// SPDX-License-Identifier: Apache-2.0

package privacy_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/privacy"
)

func TestMaskTokenValue(t *testing.T) {
	for value, want := range map[string]string{
		"04A2B3C4D5":           "******C4D5",
		"DEADBEEF":             "****BEEF",
		"ABCDE":                "*BCDE",
		"ABCD":                 "****",
		"AB":                   "****",
		"":                     "****",
		"DE-8AA-C1A2B3C4-D":    "*************C4-D",
		"żółć-ąę-1234":         "********1234",
		"12345678901234567890": "****************7890",
	} {
		t.Run(value, func(t *testing.T) {
			assert.Equal(t, want, privacy.MaskTokenValue(value))
		})
	}
}

func TestMaskTokenFields(t *testing.T) {
	tests := map[string]struct {
		payload string
		want    string
	}{
		"1.6 Authorize": {
			payload: `{"idTag":"04A2B3C4D5"}`,
			want:    `{"idTag":"******C4D5"}`,
		},
		"1.6 Authorize answer with the parent": {
			payload: `{"idTagInfo":{"status":"Accepted","parentIdTag":"PARENT0001","expiryDate":"2027-01-01T00:00:00Z"}}`,
			want:    `{"idTagInfo":{"status":"Accepted","parentIdTag":"******0001","expiryDate":"2027-01-01T00:00:00Z"}}`,
		},
		"1.6 StartTransaction": {
			payload: `{"connectorId":1,"idTag":"04A2B3C4D5","meterStart":1200,"timestamp":"2026-12-05T10:00:00Z"}`,
			want:    `{"connectorId":1,"idTag":"******C4D5","meterStart":1200,"timestamp":"2026-12-05T10:00:00Z"}`,
		},
		"1.6 SendLocalList": {
			payload: `{"listVersion":3,"updateType":"Full","localAuthorizationList":[` +
				`{"idTag":"04A2B3C4D5","idTagInfo":{"status":"Accepted","parentIdTag":"PARENT0001"}},` +
				`{"idTag":"0499887766"}]}`,
			want: `{"listVersion":3,"updateType":"Full","localAuthorizationList":[` +
				`{"idTag":"******C4D5","idTagInfo":{"status":"Accepted","parentIdTag":"******0001"}},` +
				`{"idTag":"******7766"}]}`,
		},
		"1.6 ReserveNow": {
			payload: `{"connectorId":1,"expiryDate":"2026-12-05T12:00:00Z","idTag":"04A2B3C4D5","parentIdTag":"PARENT0001","reservationId":7}`,
			want:    `{"connectorId":1,"expiryDate":"2026-12-05T12:00:00Z","idTag":"******C4D5","parentIdTag":"******0001","reservationId":7}`,
		},
		"1.6 DataTransfer with an ISO 15118 Authorize": {
			payload: `{"vendorId":"org.openchargealliance.iso15118pnc","messageId":"Authorize",` +
				`"data":"{\"idToken\":{\"idToken\":\"DE8AAC1A2B3C4D\",\"type\":\"eMAID\"},\"certificate\":\"MIIB\"}"}`,
			want: `{"vendorId":"org.openchargealliance.iso15118pnc","messageId":"Authorize",` +
				`"data":"{\"idToken\":{\"idToken\":\"**********3C4D\",\"type\":\"eMAID\"},\"certificate\":\"MIIB\"}"}`,
		},
		"1.6 DataTransfer with data that is no JSON": {
			payload: `{"vendorId":"com.example","data":"idTag=04A2B3C4D5"}`,
			want:    `{"vendorId":"com.example","data":"idTag=04A2B3C4D5"}`,
		},
		"1.6 DataTransfer with data that only looks like JSON": {
			payload: `{"vendorId":"com.example","data":"{not json"}`,
			want:    `{"vendorId":"com.example","data":"{not json"}`,
		},
		"2.0.1 Authorize": {
			payload: `{"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"}}`,
			want:    `{"idToken":{"idToken":"******C4D5","type":"ISO14443"}}`,
		},
		"2.0.1 Authorize answer with the group": {
			payload: `{"idTokenInfo":{"status":"Accepted","groupIdToken":{"idToken":"GROUP00042","type":"Central"}}}`,
			want:    `{"idTokenInfo":{"status":"Accepted","groupIdToken":{"idToken":"******0042","type":"Central"}}}`,
		},
		"2.0.1 TransactionEvent": {
			payload: `{"eventType":"Started","seqNo":0,"timestamp":"2026-12-05T10:00:00Z","triggerReason":"Authorized",` +
				`"transactionInfo":{"transactionId":"tx-1"},"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"},"evse":{"id":1}}`,
			want: `{"eventType":"Started","seqNo":0,"timestamp":"2026-12-05T10:00:00Z","triggerReason":"Authorized",` +
				`"transactionInfo":{"transactionId":"tx-1"},"idToken":{"idToken":"******C4D5","type":"ISO14443"},"evse":{"id":1}}`,
		},
		"2.0.1 RequestStartTransaction": {
			payload: `{"remoteStartId":12,"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"},` +
				`"groupIdToken":{"idToken":"GROUP00042","type":"Central"},"evseId":1}`,
			want: `{"remoteStartId":12,"idToken":{"idToken":"******C4D5","type":"ISO14443"},` +
				`"groupIdToken":{"idToken":"******0042","type":"Central"},"evseId":1}`,
		},
		"2.0.1 ReserveNow": {
			payload: `{"id":7,"expiryDateTime":"2026-12-05T12:00:00Z","idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"}}`,
			want:    `{"id":7,"expiryDateTime":"2026-12-05T12:00:00Z","idToken":{"idToken":"******C4D5","type":"ISO14443"}}`,
		},
		"2.0.1 SendLocalList": {
			payload: `{"versionNumber":3,"updateType":"Full","localAuthorizationList":[` +
				`{"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"},` +
				`"idTokenInfo":{"status":"Accepted","groupIdToken":{"idToken":"GROUP00042","type":"Central"}}}]}`,
			want: `{"versionNumber":3,"updateType":"Full","localAuthorizationList":[` +
				`{"idToken":{"idToken":"******C4D5","type":"ISO14443"},` +
				`"idTokenInfo":{"status":"Accepted","groupIdToken":{"idToken":"******0042","type":"Central"}}}]}`,
		},
		"2.0.1 CustomerInformation": {
			payload: `{"requestId":1,"report":true,"clear":false,"customerIdentifier":"customer-0042",` +
				`"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"}}`,
			want: `{"requestId":1,"report":true,"clear":false,"customerIdentifier":"*********0042",` +
				`"idToken":{"idToken":"******C4D5","type":"ISO14443"}}`,
		},
		"an idToken object keeps its other members": {
			payload: `{"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443","customData":{"vendorId":"com.example","note":"kept"}}}`,
			want:    `{"idToken":{"idToken":"******C4D5","type":"ISO14443","customData":{"vendorId":"com.example","note":"kept"}}}`,
		},
		"2.0.1 additional identifiers of a token": {
			payload: `{"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443","additionalInfo":[{"additionalIdToken":"1-ABC-123","type":"licensePlate"}]}}`,
			want:    `{"idToken":{"idToken":"******C4D5","type":"ISO14443","additionalInfo":[{"additionalIdToken":"*****-123","type":"licensePlate"}]}}`,
		},
		"a contract certificate is kept": {
			payload: `{"idToken":{"idToken":"DE8AAC1A2B3C4D","type":"eMAID"},"certificate":"-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----"}`,
			want:    `{"idToken":{"idToken":"**********3C4D","type":"eMAID"},"certificate":"-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----"}`,
		},
		"a short identifier": {
			payload: `{"idTag":"AB"}`,
			want:    `{"idTag":"****"}`,
		},
		"a token member that is no string is kept": {
			payload: `{"idTag":12345678,"parentIdTag":null,"customerIdentifier":["a"]}`,
			want:    `{"idTag":12345678,"parentIdTag":null,"customerIdentifier":["a"]}`,
		},
		"an array at the top": {
			payload: `[{"idTag":"04A2B3C4D5"},"idTag"]`,
			want:    `[{"idTag":"******C4D5"},"idTag"]`,
		},
		"the characters of the other strings are kept": {
			payload: `{"idTag":"04A2B3C4D5","reason":"a <b> & \"c\" \\ é é \n"}`,
			want:    `{"idTag":"******C4D5","reason":"a <b> & \"c\" \\ é é \n"}`,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got := privacy.MaskTokenFields(json.RawMessage(test.payload))
			assert.Equal(t, test.want, string(got))
			assert.True(t, json.Valid(got))
		})
	}
}

func TestMaskTokenFieldsKeepsAPayloadWithoutATokenAsItIs(t *testing.T) {
	for _, payload := range []string{
		`{}`,
		`{ "currentTime" : "2026-12-05T10:00:00Z" }`,
		`{"connectorId":1,"status":"Available","errorCode":"NoError","big":12345678901234567890,"ratio":1.50}`,
		`{"_truncated":true,"bytes":200000,"sha256":"ab"}`,
		`{"vendorId":"com.example","data":"{\"a\": 1}"}`,
		`null`,
	} {
		t.Run(payload, func(t *testing.T) {
			assert.Equal(t, payload, string(privacy.MaskTokenFields(json.RawMessage(payload))))
		})
	}
}

func TestMaskTokenFieldsKeepsTheNumbersAndTheOrderOfAPayloadThatItChanges(t *testing.T) {
	payload := `{"z":12345678901234567890,"idTag":"04A2B3C4D5","a":1.50,"m":[1e3,true,false,null]}`
	want := `{"z":12345678901234567890,"idTag":"******C4D5","a":1.50,"m":[1e3,true,false,null]}`
	assert.Equal(t, want, string(privacy.MaskTokenFields(json.RawMessage(payload))))
}

func TestMaskTokenFieldsOfNoPayload(t *testing.T) {
	assert.Nil(t, privacy.MaskTokenFields(nil))
	assert.Equal(t, "", string(privacy.MaskTokenFields(json.RawMessage(""))))
	assert.Equal(t, "  ", string(privacy.MaskTokenFields(json.RawMessage("  "))))
}

func TestMaskTokenFieldsOfAPayloadThatIsNotJson(t *testing.T) {
	for _, payload := range []string{
		`{"idTag":"04A2B3C4D5"`,
		`{"idTag":"04A2B3C4D5"} trailing`,
		`idTag=04A2B3C4D5`,
		`{"idTag":"04A2B3C4D5"}{"idTag":"04A2B3C4D5"}`,
	} {
		t.Run(payload, func(t *testing.T) {
			assert.Equal(t, `{"_masked":true}`, string(privacy.MaskTokenFields(json.RawMessage(payload))))
		})
	}
}
