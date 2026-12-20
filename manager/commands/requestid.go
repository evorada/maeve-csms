// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// RandomRequestId returns a request id for a command whose caller gave none: a
// non-negative 31-bit number, like the transaction ids that the manager gives OCPP 1.6
// charge stations.
func RandomRequestId() int {
	//#nosec G404 - a request id does not require a secure random number generator
	return int(rand.Int31())
}

// requestIdField is the field of the payload of an OCPP 2.0.1 action by which the station
// names the command later, and whether the manager gives it a value when the caller gave
// none.
type requestIdField struct {
	name string
	fill bool
}

// requestIdFields are the OCPP 2.0.1 actions whose payload has a request id. The actions
// that are not in the catalogue yet are here already: their commands get their request
// ids once they are.
var requestIdFields = map[string]requestIdField{
	"CustomerInformation":     {"requestId", true},
	"GetBaseReport":           {"requestId", true},
	"GetChargingProfiles":     {"requestId", true},
	"GetDisplayMessages":      {"requestId", true},
	"GetLog":                  {"requestId", true},
	"GetMonitoringReport":     {"requestId", true},
	"GetReport":               {"requestId", true},
	"PublishFirmware":         {"requestId", true},
	"UpdateFirmware":          {"requestId", true},
	"RequestStartTransaction": {"remoteStartId", true},
	// the id of a reservation is chosen by whoever reserves
	"ReserveNow": {"id", false},
}

// RequestIds is the Preprocessor that gives an OCPP 2.0.1 command its request id
// (store.Command.RequestId): the requestId of the actions that have one, the
// remoteStartId of a RequestStartTransaction and the id of a ReserveNow. A request id
// that the caller left out, or gave as 0, is replaced by a RandomRequestId (not the id of
// a ReserveNow, which the schema of the action requires); one that the caller gave is
// kept. It runs before the preprocessors that rewrite the payload.
type RequestIds struct{}

var _ Preprocessor = RequestIds{}

func (RequestIds) Preprocess(_ context.Context, cmd *store.Command) error {
	field, ok := requestIdFields[cmd.Action]
	if !ok || cmd.OcppVersion != string(transport.OcppVersion201) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(cmd.Payload))
	decoder.UseNumber()
	var payload map[string]any
	if err := decoder.Decode(&payload); err != nil || payload == nil {
		// a payload that is not a JSON object is refused by the check of its schema
		return nil
	}

	value, found := payload[field.name]
	id := 0
	if found {
		number, isNumber := value.(json.Number)
		if !isNumber {
			// not a number: refused by the check of the schema
			return nil
		}
		parsed, err := number.Int64()
		if err != nil {
			return nil
		}
		if parsed < math.MinInt32 || parsed > math.MaxInt32 {
			return fmt.Errorf("%w: %s %d is not a 32-bit integer", ErrInvalidPayload, field.name, parsed)
		}
		id = int(parsed)
	}
	switch {
	case field.fill && id == 0:
		id = RandomRequestId()
		payload[field.name] = id
		rewritten, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("giving the %s command its %s: %w", cmd.Action, field.name, err)
		}
		cmd.Payload = rewritten
	case !found:
		return nil
	}
	cmd.RequestId = &id
	return nil
}
