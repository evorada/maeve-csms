// SPDX-License-Identifier: Apache-2.0

package v221_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

// The fixtures are written from the tables of the OCPI 2.2.1 Commands module and have
// every field.
func TestCommandFixturesDecodeAndEncodeAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		definition string
		out        any
	}{
		"start_session.json":      {"StartSession", &v221.StartSession{}},
		"stop_session.json":       {"StopSession", &v221.StopSession{}},
		"unlock_connector.json":   {"UnlockConnector", &v221.UnlockConnector{}},
		"reserve_now.json":        {"ReserveNow", &v221.ReserveNow{}},
		"cancel_reservation.json": {"CancelReservation", &v221.CancelReservation{}},
		"command_response.json":   {"CommandResponse", &v221.CommandResponse{}},
		"command_result.json":     {"CommandResult", &v221.CommandResult{}},
	} {
		t.Run(name, func(t *testing.T) {
			roundTrip(t, filepath.Join("commands", name), "command.schema.json", tc.definition, tc.out)
		})
	}
}

func TestTheCommandSchemaRefusesWhatOcpiDoesNotAllow(t *testing.T) {
	assert.NoError(t, schemaError(t, "command.schema.json", "CommandResponse", []byte(`{"result": "ACCEPTED", "timeout": 60}`)))
	for name, tc := range map[string]struct{ definition, doc string }{
		"an answer without a timeout":       {"CommandResponse", `{"result": "ACCEPTED"}`},
		"an answer with a single message":   {"CommandResponse", `{"result": "REJECTED", "timeout": 60, "message": {"language": "en", "text": "no"}}`},
		"a result that is one of an answer": {"CommandResult", `{"result": "UNKNOWN_SESSION"}`},
		"an answer that is one of a result": {"CommandResponse", `{"result": "TIMEOUT", "timeout": 60}`},
		"an unlock without a connector":     {"UnlockConnector", `{"response_url": "https://emsp.example.com/1", "location_id": "L", "evse_uid": "E"}`},
		"a stop without a response_url":     {"StopSession", `{"session_id": "S"}`},
	} {
		assert.Error(t, schemaError(t, "command.schema.json", tc.definition, []byte(tc.doc)), name)
	}
}
