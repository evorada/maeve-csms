// SPDX-License-Identifier: Apache-2.0

package privacy_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/privacy"
)

func TestMaskCustomerInformation(t *testing.T) {
	tests := map[string]struct {
		payload string
		want    string
	}{
		"a fragment": {
			payload: `{"data":"Jane Doe, card 04A2B3C4D5","tbc":true,"seqNo":0,"generatedAt":"2026-02-16T18:20:00Z","requestId":55}`,
			want:    `{"data":"[masked]","tbc":true,"seqNo":0,"generatedAt":"2026-02-16T18:20:00Z","requestId":55}`,
		},
		"data that is not a string": {
			payload: `{"data":{"name":"Jane"},"seqNo":1}`,
			want:    `{"data":"[masked]","seqNo":1}`,
		},
		"no data": {payload: `{"seqNo":1}`, want: `{"seqNo":1}`},
		"data of an object within": {
			payload: `{"customData":{"data":"kept"}}`,
			want:    `{"customData":{"data":"kept"}}`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.JSONEq(t, tc.want, string(privacy.MaskCustomerInformation(json.RawMessage(tc.payload))))
		})
	}

	t.Run("what is not an object is as it was", func(t *testing.T) {
		for _, payload := range []string{`"Jane"`, `[{"data":"Jane"}]`, `not json`, ``} {
			assert.Equal(t, payload, string(privacy.MaskCustomerInformation(json.RawMessage(payload))))
		}
	})
}

func TestMaskReportedCustomerInformation(t *testing.T) {
	t.Run("the data of each customer fragment", func(t *testing.T) {
		progress := `{"state":"complete","notifications":[` +
			`{"action":"NotifyCustomerInformation","at":"2026-02-16T18:20:00Z","payload":{"data":"Jane Doe","tbc":true,"seqNo":0,"requestId":55}},` +
			`{"action":"NotifyCustomerInformation","at":"2026-02-16T18:20:01Z","payload":{"data":"jane@example.com","seqNo":1,"requestId":55}}]}`
		assert.JSONEq(t, `{"state":"complete","notifications":[`+
			`{"action":"NotifyCustomerInformation","at":"2026-02-16T18:20:00Z","payload":{"data":"[masked]","tbc":true,"seqNo":0,"requestId":55}},`+
			`{"action":"NotifyCustomerInformation","at":"2026-02-16T18:20:01Z","payload":{"data":"[masked]","seqNo":1,"requestId":55}}]}`,
			string(privacy.MaskReportedCustomerInformation(json.RawMessage(progress))))
	})

	t.Run("other notifications are as they came", func(t *testing.T) {
		for _, progress := range []string{
			`{"state":"Installed","notifications":[{"action":"FirmwareStatusNotification","at":"2026-02-16T18:20:00Z","payload":{"status":"Installed","data":"x"}}]}`,
			`{"state":"receiving","notifications":[{"action":"ReportChargingProfiles","at":"2026-02-16T18:20:00Z","payload":{"requestId":1,"tbc":true}}]}`,
			`{"state":"started","transactionId":"tx-1"}`,
			`null`,
			``,
		} {
			assert.Equal(t, progress, string(privacy.MaskReportedCustomerInformation(json.RawMessage(progress))))
		}
	})
}
