// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// chainProvider is a certificate provider that returns chain or fails with err.
type chainProvider struct {
	chain string
	err   error
}

func (p chainProvider) ProvideCertificate(context.Context, services.CertificateType, string, string) (string, error) {
	return p.chain, p.err
}

// signingRouter returns the OCPP 1.6 router of the manager as it is built with a command
// queue: the dispatcher of f observes the answers of the stations, the service of f
// queues the certificates that provider signs, and everything is sent through the
// emitter of f.
func (f *fixture) signingRouter(provider services.ChargeStationCertificateProvider) transport.MessageHandler {
	f.t.Helper()
	require.NoError(f.t, f.store.SetChargeStationAuth(context.Background(), testStation, &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithClientSideCertificates,
		OrgId:           testOrgId,
	}))
	return ocpp16.NewRouter(f.emitter, f.clock, f.store, events.NopEmitter{}, &tenancy.Resolver{Stations: f.store},
		nil, nil, provider, nil, time.Minute, schemas.OcppSchemas, f.dispatcher, f.tracker, nil, nil, nil, nil, nil, f.service, nil)
}

// signCertificate is the native SignCertificate call of a charge station.
func signCertificate(messageId string) *transport.Message {
	return &transport.Message{
		MessageType:    transport.MessageTypeCall,
		Action:         "SignCertificate",
		MessageId:      messageId,
		RequestPayload: json.RawMessage(`{"csr":"-----BEGIN CERTIFICATE REQUEST-----\nAAAA\n-----END CERTIFICATE REQUEST-----\n"}`),
	}
}

// stationCommands returns the commands of the test station, the oldest first.
func (f *fixture) stationCommands() []*store.Command {
	f.t.Helper()
	cmds, _, err := f.store.ListCommands(context.Background(), store.CommandFilter{OrgId: testOrgId, StationKey: testStation})
	require.NoError(f.t, err)
	return cmds
}

func testChain(t *testing.T) string {
	t.Helper()
	root := pkitest.NewRoot(t, "Station Root")
	return root.NewLeaf(t, "CP001").Pem + root.Pem
}

// TestANativeSignCertificateGetsItsResponseBeforeItsCertificate covers the order that a
// charge station expects: the response to its SignCertificate call first, then the
// CertificateSigned call with the certificate.
func TestANativeSignCertificateGetsItsResponseBeforeItsCertificate(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	chain := testChain(t)
	router := f.signingRouter(chainProvider{chain: chain})

	router.Handle(ctx, testStation, signCertificate("sc-1"))

	sent := f.waitSent(2)
	response, certificateSigned := sent[0], sent[1]
	assert.Equal(t, transport.MessageTypeCallResult, response.msg.MessageType,
		"error %s: %s", response.msg.ErrorCode, response.msg.ErrorDescription)
	assert.Equal(t, "sc-1", response.msg.MessageId)
	assert.Equal(t, testStation, response.stationKey)
	assert.JSONEq(t, `{"status":"Accepted"}`, string(response.msg.ResponsePayload))

	assert.Equal(t, transport.MessageTypeCall, certificateSigned.msg.MessageType)
	assert.Equal(t, "CertificateSigned", certificateSigned.msg.Action)
	assert.Equal(t, transport.OcppVersion16, certificateSigned.version)
	assert.Equal(t, testStation, certificateSigned.stationKey)
	var request struct {
		CertificateChain string `json:"certificateChain"`
	}
	require.NoError(t, json.Unmarshal(certificateSigned.msg.RequestPayload, &request))
	assert.Equal(t, chain, request.CertificateChain)

	// the call is the command: its id is the message id
	cmds := f.stationCommands()
	require.Len(t, cmds, 1)
	cmd := cmds[0]
	assert.Equal(t, cmd.Id, certificateSigned.msg.MessageId)
	assert.Equal(t, store.CommandStatusSent, cmd.Status)
	assert.Equal(t, testOrgId, cmd.OrgId)
	assert.Equal(t, testStation, cmd.StationKey)
	assert.Equal(t, "ocpp1.6", cmd.OcppVersion)
	assert.Equal(t, "CertificateSigned", cmd.Action)
	assert.Equal(t, "system:sign-certificate", deref(cmd.Actor))

	router.Handle(ctx, testStation, result(cmd, `{"status":"Accepted"}`))

	accepted := f.get(cmd.Id)
	assert.Equal(t, store.CommandStatusAccepted, accepted.Status)
	assert.JSONEq(t, `{"status":"Accepted"}`, string(accepted.Result))
	require.Len(t, f.completedEvents(), 1)
	assert.Len(t, f.emitter.sent(), 2, "the result of the station is not answered, and nothing is sent again")

	// the certificate went through the command queue only: nothing waits for the job
	// that installs certificates with DataTransfer messages
	install, err := f.store.LookupChargeStationInstallCertificates(ctx, testStation)
	require.NoError(t, err)
	if install != nil {
		assert.Empty(t, install.Certificates)
	}
	auth, err := f.store.LookupChargeStationAuth(ctx, testStation)
	require.NoError(t, err)
	require.NotNil(t, auth.Ocpp16SecurityExtension)
	assert.True(t, *auth.Ocpp16SecurityExtension)
}

// TestTheCertificateOfANativeSignCertificateWaitsForTheCommandInFlight: a charge station
// answers one command at a time, so the certificate is sent when the command before it
// is answered.
func TestTheCertificateOfANativeSignCertificateWaitsForTheCommandInFlight(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	router := f.signingRouter(chainProvider{chain: testChain(t)})
	reset := f.enqueue("Reset", `{"type":"Soft"}`)
	require.Equal(t, store.CommandStatusSent, reset.Status)

	router.Handle(ctx, testStation, signCertificate("sc-1"))

	sent := f.waitSent(2)
	assert.Equal(t, "Reset", sent[0].msg.Action)
	assert.Equal(t, transport.MessageTypeCallResult, sent[1].msg.MessageType)
	assert.Equal(t, "sc-1", sent[1].msg.MessageId)
	cmds := f.stationCommands()
	require.Len(t, cmds, 2)
	var certificateSigned *store.Command
	for _, cmd := range cmds {
		if cmd.Action == "CertificateSigned" {
			certificateSigned = cmd
		}
	}
	require.NotNil(t, certificateSigned)
	assert.Equal(t, store.CommandStatusQueued, certificateSigned.Status)

	router.Handle(ctx, testStation, result(reset, `{"status":"Accepted"}`))

	sent = f.waitSent(3)
	assert.Equal(t, transport.MessageTypeCall, sent[2].msg.MessageType)
	assert.Equal(t, "CertificateSigned", sent[2].msg.Action)
	assert.Equal(t, certificateSigned.Id, sent[2].msg.MessageId)
	f.waitStatus(certificateSigned.Id, store.CommandStatusSent)
}

func TestANativeSignCertificateThatIsRefusedSendsNoCertificate(t *testing.T) {
	f := newFixture(t)
	router := f.signingRouter(chainProvider{err: errors.New("the request names another charge station")})

	router.Handle(context.Background(), testStation, signCertificate("sc-1"))

	sent := f.waitSent(1)
	assert.Equal(t, transport.MessageTypeCallResult, sent[0].msg.MessageType)
	assert.JSONEq(t, `{"status":"Rejected"}`, string(sent[0].msg.ResponsePayload))
	assert.Empty(t, f.stationCommands())
}

// TestNoCertificateIsQueuedWhenTheResponseToSignCertificateCannotBeSent: a charge
// station that did not get the response does not expect a certificate; it asks again.
func TestNoCertificateIsQueuedWhenTheResponseToSignCertificateCannotBeSent(t *testing.T) {
	f := newFixture(t)
	router := f.signingRouter(chainProvider{chain: testChain(t)})
	f.emitter.setErr(errors.New("no connection"))

	router.Handle(context.Background(), testStation, signCertificate("sc-1"))

	f.emitter.setErr(nil)
	assert.Empty(t, f.stationCommands())
	assert.Empty(t, f.emitter.sent())
}

func TestACertificateThatTheStationRefusesIsARejectedCommand(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	router := f.signingRouter(chainProvider{chain: testChain(t)})
	router.Handle(ctx, testStation, signCertificate("sc-1"))
	f.waitSent(2)
	cmds := f.stationCommands()
	require.Len(t, cmds, 1)

	router.Handle(ctx, testStation, result(cmds[0], `{"status":"Rejected"}`))

	assert.Equal(t, store.CommandStatusRejected, f.get(cmds[0].Id).Status)
	require.Len(t, f.completedEvents(), 1)
}
