// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

var ocpp16Actions = []string{
	"CancelReservation", "CertificateSigned", "ChangeAvailability", "ChangeConfiguration", "ClearCache",
	"ClearChargingProfile", "DataTransfer", "DeleteCertificate", "ExtendedTriggerMessage", "GetCompositeSchedule",
	"GetConfiguration", "GetDiagnostics", "GetInstalledCertificateIds", "GetLocalListVersion", "GetLog",
	"InstallCertificate", "RemoteStartTransaction", "RemoteStopTransaction", "ReserveNow", "Reset",
	"SendLocalList", "SetChargingProfile", "SignedUpdateFirmware", "TriggerMessage", "UnlockConnector",
	"UpdateFirmware",
}

// ocpp201Actions are the OCPP 2.0.1 actions that the CSMS sends through the queue. Not
// yet: SetVariableMonitoring.
var ocpp201Actions = []string{
	"CancelReservation", "CertificateSigned", "ChangeAvailability", "ClearCache", "ClearChargingProfile",
	"ClearDisplayMessage", "ClearVariableMonitoring", "CostUpdated", "CustomerInformation", "DataTransfer", "DeleteCertificate",
	"GetBaseReport", "GetChargingProfiles", "GetCompositeSchedule", "GetDisplayMessages",
	"GetInstalledCertificateIds", "GetLocalListVersion", "GetLog", "GetMonitoringReport", "GetReport",
	"GetTransactionStatus", "GetVariables", "InstallCertificate", "PublishFirmware", "RequestStartTransaction",
	"RequestStopTransaction", "ReserveNow", "Reset", "SendLocalList", "SetChargingProfile", "SetDisplayMessage",
	"SetMonitoringBase", "SetMonitoringLevel", "SetNetworkProfile", "SetVariables", "TriggerMessage",
	"UnlockConnector", "UnpublishFirmware", "UpdateFirmware",
}

func TestCatalogueHasTheOcpp16Actions(t *testing.T) {
	assert.Equal(t, ocpp16Actions, commands.Actions(transport.OcppVersion16))
}

func TestCatalogueHasTheOcpp201Actions(t *testing.T) {
	assert.Equal(t, ocpp201Actions, commands.Actions(transport.OcppVersion201))
	for _, action := range ocpp201Actions {
		spec, ok := commands.Lookup(transport.OcppVersion201, action)
		require.True(t, ok, action)
		assert.Equal(t, transport.OcppVersion201, spec.Version, action)
		assert.Equal(t, action, spec.Action)
		assert.Equal(t, "ocpp201/"+action+"Request.json", spec.RequestSchema)
		assert.Equal(t, "ocpp201/"+action+"Response.json", spec.ResponseSchema)
		for _, file := range []string{spec.RequestSchema, spec.ResponseSchema} {
			_, err := schemas.Compile(schemas.OcppSchemas, file)
			assert.NoError(t, err, file)
		}
	}
}

// Only the manager sends the cost so far of a transaction and a signed certificate of
// OCPP 2.0.1: its own flows build them. Every action of OCPP 1.6 may be asked for.
func TestCatalogueInternalActions(t *testing.T) {
	var internal []string
	for _, action := range ocpp201Actions {
		spec, _ := commands.Lookup(transport.OcppVersion201, action)
		if spec.Internal {
			internal = append(internal, action)
		}
	}
	assert.Equal(t, []string{"CertificateSigned", "CostUpdated"}, internal)
	for _, action := range ocpp16Actions {
		spec, _ := commands.Lookup(transport.OcppVersion16, action)
		assert.False(t, spec.Internal, action)
	}
}

func TestCatalogueOcpp201StatusesAndDefaultTTLs(t *testing.T) {
	accepted := []string{"Accepted"}
	for action, want := range map[string]struct {
		accepted []string
		ttl      time.Duration
	}{
		"CancelReservation":       {accepted: accepted},
		"ChangeAvailability":      {accepted: []string{"Accepted", "Scheduled"}},
		"ClearVariableMonitoring": {},
		"CustomerInformation":     {accepted: accepted},
		"DataTransfer":            {accepted: accepted},
		"GetLocalListVersion":     {},
		"GetLog":                  {accepted: []string{"Accepted", "AcceptedCanceled"}, ttl: 24 * time.Hour},
		"GetTransactionStatus":    {},
		"GetVariables":            {},
		"PublishFirmware":         {accepted: accepted, ttl: 24 * time.Hour},
		"RequestStartTransaction": {accepted: accepted, ttl: 5 * time.Minute},
		"RequestStopTransaction":  {accepted: accepted},
		"ReserveNow":              {accepted: accepted},
		"Reset":                   {accepted: []string{"Accepted", "Scheduled"}, ttl: 5 * time.Minute},
		"SendLocalList":           {accepted: accepted},
		"UnlockConnector":         {accepted: []string{"Unlocked"}, ttl: 5 * time.Minute},
		"UnpublishFirmware":       {accepted: []string{"Unpublished"}},
		"UpdateFirmware":          {accepted: []string{"Accepted", "AcceptedCanceled"}, ttl: 24 * time.Hour},
	} {
		spec, ok := commands.Lookup(transport.OcppVersion201, action)
		require.True(t, ok, action)
		assert.Equal(t, want.accepted, spec.AcceptedStatuses, action)
		assert.Equal(t, want.ttl, spec.DefaultTTL, action)
	}
}

// The cost so far of a transaction expires after 2 minutes: a station that was away
// longer gets a newer one. Its response has no status.
func TestCatalogueHasTheCostUpdatedOfOcpp201(t *testing.T) {
	spec, ok := commands.Lookup(transport.OcppVersion201, "CostUpdated")
	require.True(t, ok)
	assert.Equal(t, transport.OcppVersion201, spec.Version)
	assert.Equal(t, "ocpp201/CostUpdatedRequest.json", spec.RequestSchema)
	assert.Equal(t, "ocpp201/CostUpdatedResponse.json", spec.ResponseSchema)
	assert.Empty(t, spec.AcceptedStatuses)
	assert.Equal(t, 2*time.Minute, spec.DefaultTTL)
	for _, file := range []string{spec.RequestSchema, spec.ResponseSchema} {
		_, err := schemas.Compile(schemas.OcppSchemas, file)
		assert.NoError(t, err, file)
	}
}

func TestCatalogueHasTheOcpp201ActionsOfTheOnboarding(t *testing.T) {
	for action, accepted := range map[string][]string{"SetVariables": nil, "TriggerMessage": {"Accepted"}} {
		spec, ok := commands.Lookup(transport.OcppVersion201, action)
		require.True(t, ok, action)
		assert.Equal(t, transport.OcppVersion201, spec.Version)
		assert.Equal(t, "ocpp201/"+action+"Request.json", spec.RequestSchema)
		assert.Equal(t, "ocpp201/"+action+"Response.json", spec.ResponseSchema)
		assert.Equal(t, accepted, spec.AcceptedStatuses, action)
		assert.Zero(t, spec.DefaultTTL, action)
		for _, file := range []string{spec.RequestSchema, spec.ResponseSchema} {
			_, err := schemas.Compile(schemas.OcppSchemas, file)
			assert.NoError(t, err, file)
		}
	}
}

func TestCatalogueSchemasExist(t *testing.T) {
	for _, action := range commands.Actions(transport.OcppVersion16) {
		spec, ok := commands.Lookup(transport.OcppVersion16, action)
		require.True(t, ok, action)
		assert.Equal(t, transport.OcppVersion16, spec.Version, action)
		assert.Equal(t, action, spec.Action)
		assert.Equal(t, "ocpp16/"+action+".json", spec.RequestSchema)
		assert.Equal(t, "ocpp16/"+action+"Response.json", spec.ResponseSchema)
		for _, file := range []string{spec.RequestSchema, spec.ResponseSchema} {
			_, err := schemas.Compile(schemas.OcppSchemas, file)
			assert.NoError(t, err, file)
		}
	}
}

func TestCatalogueStatusesAndDefaultTTLs(t *testing.T) {
	for action, want := range map[string]struct {
		accepted []string
		ttl      time.Duration
	}{
		"ChangeAvailability":         {accepted: []string{"Accepted", "Scheduled"}},
		"ChangeConfiguration":        {accepted: []string{"Accepted", "RebootRequired"}},
		"GetConfiguration":           {},
		"GetDiagnostics":             {ttl: 24 * time.Hour},
		"GetInstalledCertificateIds": {accepted: []string{"Accepted", "NotFound"}},
		"GetLocalListVersion":        {},
		"GetLog":                     {accepted: []string{"Accepted", "AcceptedCanceled"}, ttl: 24 * time.Hour},
		"RemoteStartTransaction":     {accepted: []string{"Accepted"}, ttl: 5 * time.Minute},
		"Reset":                      {accepted: []string{"Accepted"}, ttl: 5 * time.Minute},
		"SignedUpdateFirmware":       {accepted: []string{"Accepted", "AcceptedCanceled"}, ttl: 24 * time.Hour},
		"UnlockConnector":            {accepted: []string{"Unlocked"}, ttl: 5 * time.Minute},
		"UpdateFirmware":             {ttl: 24 * time.Hour},
		"TriggerMessage":             {accepted: []string{"Accepted"}},
	} {
		spec, ok := commands.Lookup(transport.OcppVersion16, action)
		require.True(t, ok, action)
		assert.Equal(t, want.accepted, spec.AcceptedStatuses, action)
		assert.Equal(t, want.ttl, spec.DefaultTTL, action)
	}
}

func TestLookupOfAnUnknownAction(t *testing.T) {
	for _, tc := range []struct {
		version transport.OcppVersion
		action  string
	}{
		{transport.OcppVersion16, "BootNotification"}, // sent by stations, not by the CSMS
		{transport.OcppVersion16, "Unknown"},
		{transport.OcppVersion201, "RemoteStartTransaction"}, // OCPP 1.6 only
		{transport.OcppVersion201, "SetVariableMonitoring"},  // not through the queue yet
		{"ocpp9", "Reset"},
	} {
		_, ok := commands.Lookup(tc.version, tc.action)
		assert.False(t, ok, "%s %s", tc.version, tc.action)
	}
}

func TestLookupReturnsACopy(t *testing.T) {
	spec, _ := commands.Lookup(transport.OcppVersion16, "ChangeAvailability")
	spec.AcceptedStatuses[0] = "Rejected"

	again, _ := commands.Lookup(transport.OcppVersion16, "ChangeAvailability")
	assert.Equal(t, []string{"Accepted", "Scheduled"}, again.AcceptedStatuses)
}

func TestVersionFromRuntime(t *testing.T) {
	v, ok := commands.VersionFromRuntime("1.6")
	assert.True(t, ok)
	assert.Equal(t, transport.OcppVersion16, v)

	v, ok = commands.VersionFromRuntime("2.0.1")
	assert.True(t, ok)
	assert.Equal(t, transport.OcppVersion201, v)

	for _, s := range []string{"", "ocpp1.6", "1.5", "2.0"} {
		_, ok := commands.VersionFromRuntime(s)
		assert.False(t, ok, s)
	}
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		action   string
		response string
		want     store.CommandStatus
	}{
		{"UnlockConnector", `{"status":"Unlocked"}`, store.CommandStatusAccepted},
		{"UnlockConnector", `{"status":"UnlockFailed"}`, store.CommandStatusRejected},
		{"UnlockConnector", `{"status":"NotSupported"}`, store.CommandStatusRejected},
		{"ChangeAvailability", `{"status":"Scheduled"}`, store.CommandStatusAccepted},
		{"ChangeAvailability", `{"status":"Rejected"}`, store.CommandStatusRejected},
		{"Reset", `{"status":"Accepted"}`, store.CommandStatusAccepted},
		{"Reset", `{"status":"Rejected"}`, store.CommandStatusRejected},
		{"GetConfiguration", `{"configurationKey":[]}`, store.CommandStatusAccepted},
		{"GetLocalListVersion", `{"listVersion":3}`, store.CommandStatusAccepted},
		{"UpdateFirmware", `{}`, store.CommandStatusAccepted},
		{"GetInstalledCertificateIds", `{"status":"NotFound"}`, store.CommandStatusAccepted},
		{"DeleteCertificate", `{"status":"NotFound"}`, store.CommandStatusRejected},
		{"ChangeConfiguration", `{"status":"RebootRequired"}`, store.CommandStatusAccepted},
		{"ChangeConfiguration", `{"status":"NotSupported"}`, store.CommandStatusRejected},
		// an action with statuses whose response has none is not accepted
		{"Reset", `{}`, store.CommandStatusRejected},
		{"Reset", `not json`, store.CommandStatusRejected},
	} {
		spec, ok := commands.Lookup(transport.OcppVersion16, tc.action)
		require.True(t, ok, tc.action)
		assert.Equal(t, tc.want, commands.Classify(spec, json.RawMessage(tc.response)), "%s %s", tc.action, tc.response)
	}
}
