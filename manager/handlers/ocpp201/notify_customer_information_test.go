// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
)

// A part of a report on a customer goes to the command tracker, as JSON, and nowhere
// else; the data is not traced.
func TestNotifyCustomerInformationHandler(t *testing.T) {
	tracker := &recordingTracker{}
	handler := ocpp201.NotifyCustomerInformationHandler{CommandTracker: tracker}

	tracer, exporter := testutil.GetTracer()
	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		resp, err := handler.HandleCall(ctx, "cs001", &types.NotifyCustomerInformationRequestJson{
			RequestId:   55,
			SeqNo:       0,
			GeneratedAt: "2026-02-16T18:20:00Z",
			Data:        "Customer profile fragment",
			Tbc:         true,
		})
		require.NoError(t, err)
		assert.Equal(t, &types.NotifyCustomerInformationResponseJson{}, resp)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"notify_customer_information.request_id":   55,
		"notify_customer_information.seq_no":       0,
		"notify_customer_information.tbc":          true,
		"notify_customer_information.generated_at": "2026-02-16T18:20:00Z",
		"notify_customer_information.data_length":  25,
	})
	assert.Equal(t, []string{`report NotifyCustomerInformation cs001 {"data":"Customer profile fragment","tbc":true,` +
		`"seqNo":0,"generatedAt":"2026-02-16T18:20:00Z","requestId":55}`}, tracker.told)
}

// Without a tracker, or with one that panics, the part is dropped and the station gets
// its answer all the same.
func TestNotifyCustomerInformationHandlerAnswersWhateverTheTracker(t *testing.T) {
	req := &types.NotifyCustomerInformationRequestJson{RequestId: 8, GeneratedAt: "2026-02-16T18:21:00Z", Data: "fragment-0"}
	for name, handler := range map[string]ocpp201.NotifyCustomerInformationHandler{
		"no tracker":       {},
		"tracker panicked": {CommandTracker: &recordingTracker{panics: true}},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := handler.HandleCall(context.Background(), "cs001", req)
			require.NoError(t, err)
			assert.Equal(t, &types.NotifyCustomerInformationResponseJson{}, resp)
		})
	}
}
