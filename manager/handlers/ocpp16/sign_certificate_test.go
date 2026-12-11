// SPDX-License-Identifier: Apache-2.0

package ocpp16_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	handlers16 "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"k8s.io/utils/clock"
)

const (
	signOrgId = "0193b2c4-0000-7000-8000-0000000000a1"
	// signStation is the station key of the connection: the org key and the id that the
	// charge station presents.
	signStation = "k7f2.CP001"
)

// signCall is one request that the certificate provider was asked to sign.
type signCall struct {
	typ     services.CertificateType
	csr     string
	station string
}

// signProvider is a certificate provider that returns chain or fails with err.
type signProvider struct {
	chain string
	err   error
	calls []signCall
}

func (p *signProvider) ProvideCertificate(_ context.Context, typ services.CertificateType, csr string, station string) (string, error) {
	p.calls = append(p.calls, signCall{typ: typ, csr: csr, station: station})
	return p.chain, p.err
}

// commandQueue records the commands that are queued; it fails with err when that is set.
type commandQueue struct {
	commands []*store.Command
	err      error
}

func (q *commandQueue) Enqueue(_ context.Context, cmd *store.Command) (*store.Command, error) {
	if q.err != nil {
		return nil, q.err
	}
	stored := *cmd
	stored.Id = "0193b2c4-0000-7000-8000-00000000c001"
	q.commands = append(q.commands, &stored)
	return &stored, nil
}

type signFixture struct {
	engine   *inmemory.Store
	provider *signProvider
	queue    *commandQueue
	handler  handlers16.SignCertificateHandler
	// chain is the certificate chain that the provider returns; serial the serial number
	// of its first certificate, as the log has it.
	chain  string
	serial string
	logs   *bytes.Buffer
}

func newSignFixture(t *testing.T) *signFixture {
	t.Helper()
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), signStation, &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithClientSideCertificates,
		OrgId:           signOrgId,
	}))

	root := pkitest.NewRoot(t, "Station Root")
	leaf := root.NewLeaf(t, "CP001", pkitest.Serial(big.NewInt(0x1a2b3c4d)))
	chain := leaf.Pem + root.Pem

	logs := new(bytes.Buffer)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	provider := &signProvider{chain: chain}
	queue := &commandQueue{}
	return &signFixture{
		engine:   engine,
		provider: provider,
		queue:    queue,
		handler: handlers16.SignCertificateHandler{
			Provider:    provider,
			Commands:    queue,
			Stations:    engine,
			OrgResolver: &tenancy.Resolver{Stations: engine},
		},
		chain:  chain,
		serial: "1a2b3c4d",
		logs:   logs,
	}
}

// call sends the SignCertificate request to the handler and returns its response.
func (f *signFixture) call(t *testing.T, csr string) ocpp.Response {
	t.Helper()
	response, err := f.handler.HandleCall(context.Background(), signStation, &ocpp16.SignCertificateJson{Csr: csr})
	require.NoError(t, err, "a request that cannot be signed is rejected, it is no error of the handler")
	return response
}

// supported returns what is recorded of the security extension of the charge station.
func (f *signFixture) supported(t *testing.T) *bool {
	t.Helper()
	auth, err := f.engine.LookupChargeStationAuth(context.Background(), signStation)
	require.NoError(t, err)
	require.NotNil(t, auth)
	return auth.Ocpp16SecurityExtension
}

// assertNothingToInstall fails when a certificate waits in the certificates that the
// sync job installs on the charge station with DataTransfer messages.
func (f *signFixture) assertNothingToInstall(t *testing.T) {
	t.Helper()
	certs, err := f.engine.LookupChargeStationInstallCertificates(context.Background(), signStation)
	require.NoError(t, err)
	if certs != nil {
		assert.Empty(t, certs.Certificates)
	}
}

// assertLogsHoldNoSecretMaterial fails when the request or the chain is in the log.
func (f *signFixture) assertLogsHoldNoSecretMaterial(t *testing.T, csr string) {
	t.Helper()
	logged := f.logs.String()
	assert.NotContains(t, logged, "BEGIN CERTIFICATE", "the chain is never logged")
	for _, secret := range []string{csr, f.chain} {
		for _, line := range bytes.Split([]byte(secret), []byte("\n")) {
			if len(line) < 16 || bytes.HasPrefix(line, []byte("-----")) {
				continue
			}
			assert.NotContains(t, logged, string(line))
		}
	}
}

func statusOf(t *testing.T, response ocpp.Response) string {
	t.Helper()
	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	var decoded struct {
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	return decoded.Status
}

func TestSignCertificateIsSignedForTheStationOfTheConnection(t *testing.T) {
	f := newSignFixture(t)
	csr := newPemEncodedCsr(t, "CP001")
	tracer, exporter := testutil.GetTracer()

	var response ocpp.Response
	func() {
		ctx, span := tracer.Start(context.Background(), t.Name())
		defer span.End()
		var err error
		response, err = f.handler.HandleCall(ctx, signStation, &ocpp16.SignCertificateJson{Csr: csr})
		require.NoError(t, err)
	}()

	// the provider signs a certificate of the charge station (CSO) for the station key of
	// the connection, with the request as it came
	require.Equal(t, []signCall{{typ: services.CertificateTypeCSO, csr: csr, station: signStation}}, f.provider.calls)

	// the response is the status and nothing else: the chain is not serialised
	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	assert.JSONEq(t, `{"status":"Accepted"}`, string(encoded))
	assert.NotContains(t, string(encoded), "CERTIFICATE")
	testutil.AssertSpan(t, &exporter.GetSpans()[0], t.Name(), map[string]any{"request.status": "Accepted"})

	// nothing is queued before the response is sent
	assert.Empty(t, f.queue.commands)

	f.handler.AfterResponse(context.Background(), signStation, &ocpp16.SignCertificateJson{Csr: csr}, response)

	require.Len(t, f.queue.commands, 1)
	cmd := f.queue.commands[0]
	assert.Equal(t, signOrgId, cmd.OrgId)
	assert.Equal(t, signStation, cmd.StationKey)
	assert.Equal(t, "ocpp1.6", cmd.OcppVersion)
	assert.Equal(t, "CertificateSigned", cmd.Action)
	require.NotNil(t, cmd.Actor)
	assert.Equal(t, "system:sign-certificate", *cmd.Actor)
	var payload ocpp16.CertificateSignedJson
	require.NoError(t, json.Unmarshal(cmd.Payload, &payload))
	assert.Equal(t, f.chain, payload.CertificateChain)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(cmd.Payload, &fields))
	assert.Len(t, fields, 1, "the request has the chain and nothing else")

	// the certificate goes through the command queue only
	f.assertNothingToInstall(t)

	// the log names the charge station and the certificate, and holds neither the request
	// nor the chain
	logged := f.logs.String()
	assert.Contains(t, logged, "charge_station_id="+signStation)
	assert.Contains(t, logged, "serial_number="+f.serial)
	f.assertLogsHoldNoSecretMaterial(t, csr)
}

func TestSignCertificateIsRejectedWhenTheProviderRefuses(t *testing.T) {
	f := newSignFixture(t)
	f.provider.chain = ""
	f.provider.err = services.ErrCommonNameMismatch
	csr := newPemEncodedCsr(t, "CP002")
	tracer, exporter := testutil.GetTracer()

	var response ocpp.Response
	func() {
		ctx, span := tracer.Start(context.Background(), t.Name())
		defer span.End()
		var err error
		response, err = f.handler.HandleCall(ctx, signStation, &ocpp16.SignCertificateJson{Csr: csr})
		require.NoError(t, err)
	}()

	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	assert.JSONEq(t, `{"status":"Rejected"}`, string(encoded))

	spans := exporter.GetSpans()
	testutil.AssertSpan(t, &spans[0], t.Name(), map[string]any{"request.status": "Rejected"})
	require.Len(t, spans[0].Events, 1, "the error is recorded on the span")
	assert.Equal(t, "exception", spans[0].Events[0].Name)

	f.handler.AfterResponse(context.Background(), signStation, &ocpp16.SignCertificateJson{Csr: csr}, response)
	assert.Empty(t, f.queue.commands, "nothing is queued for a request that was not signed")
	f.assertNothingToInstall(t)

	logged := f.logs.String()
	assert.Contains(t, logged, "level=WARN", "a refused request is a warning, not an error")
	assert.NotContains(t, logged, "level=ERROR")
	assert.Contains(t, logged, "charge_station_id="+signStation)
	f.assertLogsHoldNoSecretMaterial(t, csr)
}

func TestSignCertificateIsRejectedWithoutACertificate(t *testing.T) {
	tests := map[string]func(f *signFixture){
		"no provider": func(f *signFixture) {
			f.handler.Provider = nil
		},
		"a provider that returns nothing": func(f *signFixture) {
			f.provider.chain = ""
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			f := newSignFixture(t)
			setup(f)

			response := f.call(t, newPemEncodedCsr(t, "CP001"))

			assert.Equal(t, "Rejected", statusOf(t, response))
			f.handler.AfterResponse(context.Background(), signStation, &ocpp16.SignCertificateJson{}, response)
			assert.Empty(t, f.queue.commands)
			f.assertNothingToInstall(t)
		})
	}
}

// TestSignCertificateWithTheCAOfTheTenant signs with the provider that the manager uses
// for the charge stations of its tenants: it decides whether the request is one of the
// charge station of the connection.
func TestSignCertificateWithTheCAOfTheTenant(t *testing.T) {
	tests := map[string]struct {
		commonName string
		status     string
	}{
		"the request of the charge station":       {commonName: "cs001", status: "Accepted"},
		"a request that names another station":    {commonName: "cs002", status: "Rejected"},
		"a request that names no station at all":  {commonName: "", status: "Rejected"},
		"a request with the name in another case": {commonName: "CS001", status: "Rejected"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			engine := inmemory.NewStore(clock.RealClock{})
			require.NoError(t, engine.SetChargeStationAuth(context.Background(), "cs001",
				&store.ChargeStationAuth{SecurityProfile: store.TLSWithClientSideCertificates}))
			queue := &commandQueue{}
			resolver := &tenancy.Resolver{Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
			handler := handlers16.SignCertificateHandler{
				Provider:    tenantLocalProvider(t, engine),
				Commands:    queue,
				Stations:    engine,
				OrgResolver: resolver,
			}
			request := &ocpp16.SignCertificateJson{Csr: orgCSR(t, tc.commonName)}

			response, err := handler.HandleCall(context.Background(), "cs001", request)
			require.NoError(t, err)
			require.Equal(t, tc.status, statusOf(t, response))
			handler.AfterResponse(context.Background(), "cs001", request, response)

			issued, _, err := engine.ListIssuedCertificates(context.Background(), store.LegacyOrgId, "cs001", store.PageRequest{Limit: 10})
			require.NoError(t, err)
			if tc.status == "Rejected" {
				assert.Empty(t, queue.commands)
				assert.Empty(t, issued, "nothing is issued for a request that is refused")
				return
			}

			require.Len(t, queue.commands, 1)
			var payload ocpp16.CertificateSignedJson
			require.NoError(t, json.Unmarshal(queue.commands[0].Payload, &payload))
			chain, err := pki.ParseCertificateChainPEM(payload.CertificateChain)
			require.NoError(t, err)
			require.Len(t, chain, 3, "the certificate, the CA of the tenant and the issuing CA")
			assert.Equal(t, "cs001", chain[0].Subject.CommonName)
			assert.False(t, chain[0].IsCA)
			require.Len(t, issued, 1, "the certificate is in the register, so that it can be revoked")
			assert.Equal(t, chain[0].SerialNumber.Text(16), issued[0].SerialNumber)
			assert.LessOrEqual(t, len(payload.CertificateChain), 10000, "what OCPP 1.6 allows for a chain")
		})
	}
}

func TestSignCertificateRecordsTheSecurityExtension(t *testing.T) {
	yes, no := true, false
	tests := map[string]struct {
		recorded *bool
		want     *bool
	}{
		"nothing recorded yet":         {recorded: nil, want: &yes},
		"recorded as supported":        {recorded: &yes, want: &yes},
		"switched off for the station": {recorded: &no, want: &no},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newSignFixture(t)
			require.NoError(t, f.engine.SetOcpp16SecurityExtension(context.Background(), signStation, tc.recorded))

			response := f.call(t, newPemEncodedCsr(t, "CP001"))

			assert.Equal(t, tc.want, f.supported(t))
			// the call is answered natively whatever is recorded
			assert.Equal(t, "Accepted", statusOf(t, response))
			f.handler.AfterResponse(context.Background(), signStation, &ocpp16.SignCertificateJson{}, response)
			assert.Len(t, f.queue.commands, 1)
		})
	}
}

func TestSignCertificateOfAStationThatIsNotRegistered(t *testing.T) {
	f := newSignFixture(t)

	response, err := f.handler.HandleCall(context.Background(), "k7f2.CP999", &ocpp16.SignCertificateJson{Csr: newPemEncodedCsr(t, "CP999")})
	require.NoError(t, err)
	assert.Equal(t, "Accepted", statusOf(t, response), "the provider decides, and this one signs anything")

	auth, err := f.engine.LookupChargeStationAuth(context.Background(), "k7f2.CP999")
	require.NoError(t, err)
	assert.Nil(t, auth, "the call registers no charge station")
}

func TestSignCertificateThatCannotBeQueuedIsLogged(t *testing.T) {
	tests := map[string]func(f *signFixture){
		"the queue refuses the command": func(f *signFixture) {
			f.queue.err = errors.New("payload does not match the schema")
		},
		"the org of the station is not known": func(f *signFixture) {
			f.handler.OrgResolver = failingOrgResolver{err: errors.New("store is down")}
		},
		"no command queue": func(f *signFixture) {
			f.handler.Commands = nil
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			f := newSignFixture(t)
			csr := newPemEncodedCsr(t, "CP001")
			response := f.call(t, csr)
			require.Equal(t, "Accepted", statusOf(t, response))
			setup(f)

			require.NotPanics(t, func() {
				f.handler.AfterResponse(context.Background(), signStation, &ocpp16.SignCertificateJson{Csr: csr}, response)
			})

			assert.Empty(t, f.queue.commands)
			logged := f.logs.String()
			assert.Contains(t, logged, "level=ERROR")
			assert.Contains(t, logged, "signed certificate not delivered")
			assert.Contains(t, logged, "charge_station_id="+signStation)
			assert.Contains(t, logged, "serial_number="+f.serial)
			f.assertLogsHoldNoSecretMaterial(t, csr)
			f.assertNothingToInstall(t)
		})
	}
}

func TestSignCertificateAfterResponseQueuesOnlyWhatItSigned(t *testing.T) {
	f := newSignFixture(t)

	// a response that carries no chain: one that this handler did not build
	for _, response := range []ocpp.Response{
		&ocpp16.SignCertificateResponseJson{Status: ocpp16.GenericStatusEnumTypeAccepted},
		&ocpp16.SignCertificateResponseJson{Status: ocpp16.GenericStatusEnumTypeRejected},
		&ocpp16.HeartbeatResponseJson{},
		nil,
	} {
		require.NotPanics(t, func() {
			f.handler.AfterResponse(context.Background(), signStation, &ocpp16.SignCertificateJson{}, response)
		})
	}

	assert.Empty(t, f.queue.commands)
}

// TestSignCertificateHandlerIsCalledAfterItsResponse fails when the handler loses the
// hook that the router calls once the response is sent.
func TestSignCertificateHandlerIsCalledAfterItsResponse(t *testing.T) {
	var handler handlers.CallHandler = handlers16.SignCertificateHandler{}
	_, ok := handler.(handlers.AfterResponder)
	assert.True(t, ok)
}

// orgCSR returns a certificate request of a new P-256 key for the common name and the
// organization that tenantLocalProvider accepts.
func orgCSR(t *testing.T, commonName string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: commonName, Organization: []string{"Charge Co"}},
	}, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// tenantLocalProvider returns the provider that signs with the CA of the org of the
// charge station, for a manager in single-tenant mode with an issuing CA of the station
// PKI.
func tenantLocalProvider(t *testing.T, engine *inmemory.Store) *services.TenantLocalChargeStationCertificateProvider {
	t.Helper()
	ctx := context.Background()
	keys := &pki.FileKeyManager{Dir: t.TempDir()}
	root := pkitest.NewRoot(t, "Station Root")
	keyRef, err := keys.CreateSigningKey(ctx, "station-issuing-g1")
	require.NoError(t, err)
	signer, err := keys.Signer(ctx, keyRef)
	require.NoError(t, err)
	issuing := root.NewCAFor(t, "Station Issuing CA G1", signer.Public(),
		pkitest.Validity(time.Now().Add(-time.Hour), time.Now().AddDate(10, 0, 0)))
	ca := &store.PlatformIssuingCA{CertificatePem: issuing.Pem, RootCertificatePem: root.Pem, KeyRef: keyRef}
	require.NoError(t, engine.AddPlatformIssuingCA(ctx, ca))
	require.NoError(t, engine.SetActivePlatformIssuingCA(ctx, ca.Id))

	resolver := &tenancy.Resolver{Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	return &services.TenantLocalChargeStationCertificateProvider{
		Trust:            engine,
		Certs:            engine,
		Tx:               engine,
		Stations:         resolver,
		OrgNames:         &tenancy.ConfigProvider{Resolver: resolver},
		FallbackOrgNames: []string{"Charge Co"},
		CAs: &pki.TenantCAProvisioner{
			Trust: engine, Tenants: engine, Keys: keys, Tx: engine,
			Config: pki.CAConfig{TenantKeyPrefix: "station-tenant-", IntermediateValidity: 5 * 365 * 24 * time.Hour,
				RotateBefore: 180 * 24 * time.Hour, DefaultOrgId: store.LegacyOrgId},
		},
		Keys: keys,
	}
}
