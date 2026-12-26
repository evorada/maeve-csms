// SPDX-License-Identifier: Apache-2.0

package tenantdata_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

const (
	orgA    = "0193b2c4-0000-7000-8000-0000000000a1"
	orgB    = "0193b2c4-0000-7000-8000-0000000000b2"
	orgNone = "0193b2c4-0000-7000-8000-0000000000ff"

	stationA = "aaaa.CP001"
	stationB = "bbbb.CP001"
	uidA     = "04A1B2C3D4E5F6"
	uidB     = "04FFEEDDCCBBAA"

	requester = "svc:provisioner"

	// a signing key of the least length, which is a test value
	signingKey     = "tenant-data-test-signing-key-32b"
	publicBaseURL  = "https://files.example.com"
	exportKept     = 720 * time.Hour
	pendingKept    = 48 * time.Hour
	passwordHashA  = "SECRET-PASSWORD-HASH-A"
	commandSecretA = "SECRET-COMMAND-VALUE-A"
)

var start = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

type fixture struct {
	*tenantdata.Service
	engine  *inmemory.Store
	objects *files.MemoryObjectStore
	files   *files.Service
	clock   *clocktest.FakeClock
	events  *eventstest.Fixture
}

type fixtureOption func(objects *files.ObjectStore)

func withObjects(wrap func(memory *files.MemoryObjectStore) files.ObjectStore) fixtureOption {
	return func(objects *files.ObjectStore) { *objects = wrap((*objects).(*files.MemoryObjectStore)) }
}

func filesConfig() files.Config {
	return files.Config{
		PublicBaseURL:         publicBaseURL,
		SigningKey:            files.Secret(signingKey),
		MaxFirmwareBytes:      1 << 20,
		MaxStationUploadBytes: 1 << 20,
		DownloadMode:          files.URLModeEndpoint,
		OperatorUploadMode:    files.URLModeEndpoint,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Export: exportKept, Pending: pendingKept},
	}
}

func putTenant(t testing.TB, engine *inmemory.Store, orgId, key string) {
	t.Helper()
	require.NoError(t, engine.PutTenant(context.Background(), &store.Tenant{
		OrgId: orgId, Path: store.OrgPathLabel(orgId), Slug: "tenant-" + key, OrgKey: key, Status: store.TenantStatusActive,
		ConfigVersion: 1,
		Config:        json.RawMessage(`{"version":1,"heartbeat_interval_s":300,"onboarding_password_sha256":"SECRET-ONBOARDING-HASH-` + key + `"}`),
	}))
}

// seed stores a charge station, a token, a session with its CDR, a rule for the token and a
// command for each of the two tenants.
func seed(t testing.TB, engine *inmemory.Store) {
	t.Helper()
	ctx := context.Background()
	for _, org := range []struct{ id, key, station, uid, hash, secret string }{
		{orgA, "aaaa", stationA, uidA, passwordHashA, commandSecretA},
		{orgB, "bbbb", stationB, uidB, "SECRET-PASSWORD-HASH-B", "SECRET-COMMAND-VALUE-B"},
	} {
		require.NoError(t, engine.SetChargeStationAuth(ctx, org.station, &store.ChargeStationAuth{
			SecurityProfile: store.TLSWithBasicAuth, Base64SHA256Password: org.hash, OrgId: org.id,
		}))
		require.NoError(t, engine.SetToken(ctx, &store.Token{
			OrgId: org.id, CountryCode: "GB", PartyId: "TWK", Type: "RFID", Uid: org.uid, ContractId: "GBTWK" + org.uid,
			Issuer: "Issuer", Valid: true, CacheMode: store.CacheModeAlways, LastUpdated: "2026-11-27T08:30:00Z",
		}))
		require.NoError(t, engine.CreateTransaction(ctx, org.station, "tx-"+org.key, org.uid, "ISO14443", nil, 0, false))
		require.NoError(t, engine.CreateCdr(ctx, &store.Cdr{
			OrgId: org.id, StationKey: org.station, TransactionId: "tx-" + org.key, FinancialType: store.CdrFinancialTypeDebit,
			StartDateTime: start.Add(-2 * time.Hour), EndDateTime: start.Add(-time.Hour), AuthMethod: store.CdrAuthMethodAuthRequest,
			Token:    store.CdrToken{Uid: org.uid, Type: "RFID", ContractId: "GBTWK" + org.uid, CountryCode: "GB", PartyId: "TWK"},
			Currency: "EUR", ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
			TotalEnergyWh: 11000, TotalTimeS: 3600, TotalChargingS: 3600,
			TotalCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900}, TotalEnergyCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900},
		}))
		require.NoError(t, engine.CreateSessionRule(ctx, &store.SessionRule{
			OrgId: org.id, Scope: store.SessionRuleScopeToken, ScopeRef: org.uid, Kind: store.SessionRuleKindEnergyLimit,
			Params: json.RawMessage(`{"limit_kwh": 20, "anchor_day": 1, "time_zone": "Europe/Madrid"}`), Enabled: true,
		}))
		for i, cmd := range []store.Command{
			{Action: "RemoteStartTransaction", Payload: json.RawMessage(`{"connectorId":1,"idTag":"` + org.uid + `"}`)},
			{Action: "ChangeConfiguration", Payload: json.RawMessage(`{"key":"AuthorizationKey","value":"` + org.secret + `"}`), RedactPaths: []string{"value"}},
		} {
			cmd.Id = "0193b2c4-0000-7000-8000-0000000c" + org.key[:2] + "0" + string(rune('1'+i))
			cmd.OrgId, cmd.StationKey, cmd.OcppVersion, cmd.Status = org.id, org.station, "ocpp1.6", store.CommandStatusQueued
			cmd.CreatedAt, cmd.ExpiresAt = start.Add(-time.Hour), start.Add(time.Hour)
			require.NoError(t, engine.CreateCommand(ctx, &cmd))
		}
	}
}

func newFixture(t testing.TB, opts ...fixtureOption) *fixture {
	t.Helper()
	fakeClock := clocktest.NewFakeClock(start)
	engine := inmemory.NewStore(fakeClock)
	putTenant(t, engine, orgA, "aaaa")
	putTenant(t, engine, orgB, "bbbb")
	seed(t, engine)

	memory := files.NewMemoryObjectStore()
	var objects files.ObjectStore = memory
	for _, opt := range opts {
		opt(&objects)
	}
	fileService, err := files.NewService(engine, objects, engine, fakeClock, filesConfig())
	require.NoError(t, err)
	provider, err := files.NewProvider(fileService)
	require.NoError(t, err)

	ev := eventstest.New(engine, orgA, fakeClock)
	service, err := tenantdata.NewService(engine, provider, ev.Events, fakeClock, tenantdata.Config{})
	require.NoError(t, err)
	service.Tx = ev.Tx
	service.Version = "1.2.3"
	return &fixture{Service: service, engine: engine, objects: memory, files: fileService, clock: fakeClock, events: ev}
}

func (f *fixture) request(t testing.TB, orgId string) *store.TenantDataJob {
	t.Helper()
	job, err := f.RequestExport(context.Background(), orgId, requester, false)
	require.NoError(t, err)
	return job
}

func (f *fixture) job(t testing.TB, orgId, jobId string) *store.TenantDataJob {
	t.Helper()
	job, err := f.GetJob(context.Background(), orgId, jobId)
	require.NoError(t, err)
	return job
}

// run runs one job and fails the test when there was none.
func (f *fixture) run(t testing.TB) {
	t.Helper()
	ran, err := f.RunOnce(context.Background())
	require.NoError(t, err)
	require.True(t, ran, "there was no job to run")
}

func (f *fixture) filesOf(t testing.TB, orgId string) []*store.FileRecord {
	t.Helper()
	records, next, err := f.engine.ListFiles(context.Background(), store.FileFilter{OrgIds: []string{orgId}})
	require.NoError(t, err)
	require.Empty(t, next)
	return records
}

// sensitive is the ctx of a caller that may see the identifiers of tokens.
func sensitive() context.Context {
	return tenancy.WithPrincipal(context.Background(), &tenancy.Principal{
		Subject: requester, Perms: []string{tenancy.PermTenantManage, tenancy.PermMessageLogReadSensitive},
	})
}

// bundle is an export as it was read back from the object store.
type bundle struct {
	raw      []byte
	names    []string
	content  map[string][]byte
	manifest tenantdata.Manifest
}

// lines returns the rows of a dataset.
func (b *bundle) lines(t testing.TB, dataset string) []map[string]json.RawMessage {
	t.Helper()
	content, found := b.content[dataset+tenantdata.DatasetSuffix]
	require.True(t, found, dataset)
	var rows []map[string]json.RawMessage
	scanner := bufio.NewScanner(bytes.NewReader(content))
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var row map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &row), dataset)
		rows = append(rows, row)
	}
	require.NoError(t, scanner.Err())
	return rows
}

// text returns everything that the export holds, uncompressed.
func (b *bundle) text() string {
	var all strings.Builder
	for _, name := range b.names {
		all.Write(b.content[name])
	}
	return all.String()
}

func (f *fixture) bundle(t testing.TB, objectKey string) *bundle {
	t.Helper()
	body, _, err := f.objects.Get(context.Background(), objectKey, 0, -1)
	require.NoError(t, err)
	defer func() { _ = body.Close() }()
	raw, err := io.ReadAll(body)
	require.NoError(t, err)

	archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)
	b := &bundle{raw: raw, content: map[string][]byte{}}
	for _, entry := range archive.File {
		reader, err := entry.Open()
		require.NoError(t, err)
		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		b.names = append(b.names, entry.Name)
		b.content[entry.Name] = content
	}
	require.NoError(t, json.Unmarshal(b.content[tenantdata.ManifestName], &b.manifest))
	return b
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func text(t testing.TB, value json.RawMessage) string {
	t.Helper()
	var s string
	require.NoError(t, json.Unmarshal(value, &s), string(value))
	return s
}

func TestNewService(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})
	_, err := tenantdata.NewService(nil, nil, events.NopEmitter{}, clock.RealClock{}, tenantdata.Config{})
	require.ErrorContains(t, err, "no store")
	_, err = tenantdata.NewService(engine, nil, nil, clock.RealClock{}, tenantdata.Config{})
	require.ErrorContains(t, err, "no event emitter")
	_, err = tenantdata.NewService(engine, nil, events.NopEmitter{}, nil, tenantdata.Config{})
	require.ErrorContains(t, err, "no clock")
	for _, ttl := range []time.Duration{-time.Second, files.MaxURLLifetime + time.Second} {
		_, err = tenantdata.NewService(engine, nil, events.NopEmitter{}, clock.RealClock{}, tenantdata.Config{ExportURLTTL: ttl})
		require.ErrorContains(t, err, "the lifetime of the URL to an export", ttl.String())
	}

	// without a file store the service is there and refuses
	service, err := tenantdata.NewService(engine, nil, events.NopEmitter{}, clock.RealClock{}, tenantdata.Config{ExportURLTTL: files.MaxURLLifetime})
	require.NoError(t, err)
	assert.Nil(t, service.Files)
}

func TestRequestExport(t *testing.T) {
	ctx := context.Background()

	t.Run("makes a queued job that a later run writes", func(t *testing.T) {
		f := newFixture(t)
		job, err := f.RequestExport(ctx, strings.ToUpper(orgA), requester, false)
		require.NoError(t, err)
		assert.Equal(t, orgA, job.OrgId)
		assert.Equal(t, store.TenantDataJobExport, job.Kind)
		assert.Equal(t, store.TenantDataJobQueued, job.Status)
		assert.Equal(t, requester, job.RequestedBy)
		assert.JSONEq(t, `{"unmasked":false}`, string(job.Params))
		assert.Equal(t, start, job.CreatedAt)
		assert.True(t, tenantdata.Masked(job))
		assert.Empty(t, f.objects.Keys(), "nothing is written by the request")
		assert.Empty(t, f.events.Take(t))

		got, err := f.GetJob(ctx, orgA, job.Id)
		require.NoError(t, err)
		assert.Equal(t, job.Id, got.Id)
	})

	t.Run("gives the job that is there while it is queued or running", func(t *testing.T) {
		f := newFixture(t)
		first := f.request(t, orgA)
		again, err := f.RequestExport(ctx, orgA, "svc:another", false)
		require.NoError(t, err)
		assert.Equal(t, first.Id, again.Id)
		assert.Equal(t, requester, again.RequestedBy, "the job is the one that was asked for first")

		// another tenant has a job of its own
		other := f.request(t, orgB)
		assert.NotEqual(t, first.Id, other.Id)

		// once it has ended, a request makes a new job
		f.run(t)
		require.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgA, first.Id).Status)
		second := f.request(t, orgA)
		assert.NotEqual(t, first.Id, second.Id)
	})

	t.Run("an unmasked export needs the permission to see the identifiers of tokens", func(t *testing.T) {
		f := newFixture(t)
		for name, ctx := range map[string]context.Context{
			"nobody": context.Background(),
			"a caller that may manage tenants": tenancy.WithPrincipal(context.Background(),
				&tenancy.Principal{Subject: requester, Perms: []string{tenancy.PermTenantManage, tenancy.PermSessionRead}}),
		} {
			_, err := f.RequestExport(ctx, orgA, requester, true)
			require.ErrorIs(t, err, tenantdata.ErrForbidden, name)
		}
		_, err := f.engine.LatestTenantDataJob(ctx, orgA, store.TenantDataJobExport, nil)
		require.ErrorIs(t, err, store.ErrNotFound, "a request that is refused makes no job")

		job, err := f.RequestExport(sensitive(), orgA, requester, true)
		require.NoError(t, err)
		assert.JSONEq(t, `{"unmasked":true}`, string(job.Params))
		assert.False(t, tenantdata.Masked(job))

		// a masked export needs no more than the request itself
		_, err = f.RequestExport(ctx, orgB, requester, false)
		require.NoError(t, err)
	})

	t.Run("a request with the other choice of masking is refused while a job is active", func(t *testing.T) {
		f := newFixture(t)
		masked := f.request(t, orgA)
		_, err := f.RequestExport(sensitive(), orgA, requester, true)
		require.ErrorIs(t, err, tenantdata.ErrExportInProgress)

		unmasked, err := f.RequestExport(sensitive(), orgB, requester, true)
		require.NoError(t, err)
		_, err = f.RequestExport(ctx, orgB, requester, false)
		require.ErrorIs(t, err, tenantdata.ErrExportInProgress)

		// the jobs are as they were
		assert.True(t, tenantdata.Masked(f.job(t, orgA, masked.Id)))
		assert.False(t, tenantdata.Masked(f.job(t, orgB, unmasked.Id)))

		// after the job has ended the other choice is a new job
		f.run(t)
		_, err = f.RequestExport(sensitive(), orgA, requester, true)
		require.NoError(t, err)
	})

	t.Run("an org that is not a tenant has no export", func(t *testing.T) {
		f := newFixture(t)
		for _, orgId := range []string{orgNone, "tenant-a", ""} {
			_, err := f.RequestExport(ctx, orgId, requester, false)
			require.ErrorIs(t, err, tenantdata.ErrTenantNotFound, orgId)
			_, err = f.GetJob(ctx, orgId, "0193b2c4-0000-7000-8000-00000000f0f0")
			require.ErrorIs(t, err, tenantdata.ErrTenantNotFound, orgId)
		}
	})

	t.Run("a tenant is exported whatever its status", func(t *testing.T) {
		f := newFixture(t)
		for orgId, status := range map[string]store.TenantStatus{orgA: store.TenantStatusSuspended, orgB: store.TenantStatusCancelled} {
			changed, err := f.engine.SetTenantStatus(ctx, orgId, status)
			require.NoError(t, err)
			require.True(t, changed)
			job := f.request(t, orgId)
			f.run(t)
			assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgId, job.Id).Status, string(status))
		}
	})

	t.Run("a job of another tenant is not found", func(t *testing.T) {
		f := newFixture(t)
		job := f.request(t, orgA)
		_, err := f.GetJob(ctx, orgB, job.Id)
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = f.GetJob(ctx, orgA, "no-uuid")
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

func TestRequestExportWithoutAFileStore(t *testing.T) {
	ctx := context.Background()

	t.Run("is refused and makes no job when the manager has no file store", func(t *testing.T) {
		f := newFixture(t)
		f.Files = nil
		for _, orgId := range []string{orgA, orgNone} {
			_, err := f.RequestExport(ctx, orgId, requester, false)
			require.ErrorIs(t, err, tenantdata.ErrNotConfigured, orgId)
		}
		_, err := f.engine.LatestTenantDataJob(ctx, orgA, store.TenantDataJobExport, nil)
		require.ErrorIs(t, err, store.ErrNotFound)

		ran, err := f.RunOnce(ctx)
		require.NoError(t, err)
		assert.False(t, ran)
	})

	t.Run("is accepted and waits while the file store is not ready", func(t *testing.T) {
		f := newFixture(t)
		ready := f.Files
		// the file store of a manager that started while its secrets could not be read
		notReady, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) {
			return nil, errors.New("still no secret")
		}, errors.New("vault is sealed"))
		require.NoError(t, err)
		f.Files = notReady

		job := f.request(t, orgA)
		for range 3 {
			ran, err := f.RunOnce(ctx)
			require.NoError(t, err)
			assert.False(t, ran, "no job is claimed while there is nowhere to write to")
		}
		waiting := f.job(t, orgA, job.Id)
		assert.Equal(t, store.TenantDataJobQueued, waiting.Status, "the job is not failed")
		assert.Zero(t, waiting.Attempts)
		assert.Empty(t, f.events.Take(t))

		// when the file store has come, the job is run
		f.Files = ready
		f.run(t)
		assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgA, job.Id).Status)
	})
}

func TestRunOnceWritesTheExport(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	job := f.request(t, orgA)
	f.request(t, orgB)
	f.clock.SetTime(start.Add(time.Minute))

	f.run(t)

	done := f.job(t, orgA, job.Id)
	require.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, 1, done.Attempts)
	assert.Equal(t, ptr(start.Add(time.Minute)), done.StartedAt)
	assert.Equal(t, ptr(start.Add(time.Minute)), done.CompletedAt)
	assert.Nil(t, done.Error)
	require.NotNil(t, done.FileId)
	require.NotNil(t, done.ObjectKey)

	t.Run("the file of the job is an export of the org in the file store", func(t *testing.T) {
		records := f.filesOf(t, orgA)
		require.Len(t, records, 1)
		record := records[0]
		assert.Equal(t, *done.FileId, record.Id)
		assert.Equal(t, *done.ObjectKey, record.ObjectKey)
		assert.Equal(t, store.FileKindExport, record.Kind)
		assert.Equal(t, store.FileStatusAvailable, record.Status)
		assert.Equal(t, "cpms-export-"+job.Id+".zip", record.FileName)
		assert.Equal(t, ptr("application/zip"), record.ContentType)
		assert.Equal(t, ptr(requester), record.CreatedBy)
		assert.JSONEq(t, `{"job_id":"`+job.Id+`","masked":true}`, string(record.Metadata))
		assert.Equal(t, ptr(start.Add(time.Minute).Add(exportKept)), record.ExpiresAt, "deleted by the retention of the file store")
		assert.Equal(t, record.Sha256, done.Sha256)
		assert.Equal(t, record.SizeBytes, done.SizeBytes)
		assert.Equal(t, []string{record.ObjectKey}, f.objects.Keys())
		assert.True(t, strings.HasPrefix(record.ObjectKey, orgA+"/export/"), record.ObjectKey)
	})

	b := f.bundle(t, *done.ObjectKey)

	t.Run("what the job says about the file is what was written", func(t *testing.T) {
		assert.Equal(t, sha256Hex(b.raw), *done.Sha256)
		assert.Equal(t, int64(len(b.raw)), *done.SizeBytes)
	})

	t.Run("one file per dataset in the order of the registry, then the manifest", func(t *testing.T) {
		want := make([]string, 0, len(store.TenantDatasets)+1)
		for _, spec := range store.TenantDatasets {
			want = append(want, string(spec.Name)+".ndjson")
		}
		want = append(want, "manifest.json")
		assert.Equal(t, want, b.names)
		assert.Equal(t, "tenant.ndjson", b.names[0])
	})

	t.Run("the manifest names every file with its rows and its hash", func(t *testing.T) {
		assert.Equal(t, "cpms", b.manifest.Product)
		assert.Equal(t, "1.2.3", b.manifest.AppVersion)
		assert.Equal(t, orgA, b.manifest.OrgId)
		assert.Equal(t, job.Id, b.manifest.JobId)
		assert.Equal(t, start.Add(time.Minute), b.manifest.GeneratedAt)
		assert.True(t, b.manifest.Masked)
		require.Len(t, b.manifest.Files, len(store.TenantDatasets))
		for i, file := range b.manifest.Files {
			name := string(store.TenantDatasets[i].Name)
			assert.Equal(t, name+".ndjson", file.Name)
			assert.Equal(t, sha256Hex(b.content[file.Name]), file.Sha256, name)
			assert.Equal(t, int64(bytes.Count(b.content[file.Name], []byte("\n"))), file.Rows, name)
			assert.Equal(t, file.Rows, done.Counts[name], name)
		}
		assert.Len(t, done.Counts, len(store.TenantDatasets), "a dataset without rows is counted with 0")

		// the manifest as it is written: the keys of the spec
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(b.content["manifest.json"], &raw))
		for _, key := range []string{"product", "app_version", "org_id", "job_id", "generated_at", "masked", "files"} {
			assert.Contains(t, raw, key)
		}
		assert.Len(t, raw, 7)
	})

	t.Run("the rows are those of the org", func(t *testing.T) {
		for name, rows := range map[string]int64{"tenant": 1, "stations": 1, "tokens": 1, "transactions": 1, "cdrs": 1, "session_rules": 1, "commands": 2, "files": 1} {
			assert.Equal(t, rows, done.Counts[name], name)
		}
		// the files of the org are a dataset, and the export is one of them: it is in its
		// own list as the file that it was while it was written
		own := b.lines(t, "files")[0]
		assert.Equal(t, *done.FileId, text(t, own["id"]))
		assert.Equal(t, "export", text(t, own["kind"]))
		assert.Equal(t, "pending", text(t, own["status"]))
		assert.NotContains(t, own, "object_key")
		tenant := b.lines(t, "tenant")
		require.Len(t, tenant, 1)
		assert.Equal(t, orgA, text(t, tenant[0]["org_id"]))

		all := b.text()
		// each with a character that a hash of the manifest cannot have
		for _, other := range []string{orgB, stationB, uidB, `"bbbb"`, "tenant-bbbb", "tx-bbbb", "DDCCBBAA"} {
			assert.NotContains(t, all, other)
		}
	})

	t.Run("the identifiers of tokens are masked", func(t *testing.T) {
		const masked = "**********E5F6"
		token := b.lines(t, "tokens")[0]
		assert.Equal(t, masked, text(t, token["uid"]))
		assert.Equal(t, "***************E5F6", text(t, token["contract_id"]))
		assert.Equal(t, "GB", text(t, token["country_code"]), "what does not identify the token stays")

		assert.Equal(t, masked, text(t, b.lines(t, "transactions")[0]["token_uid"]))

		cdr := b.lines(t, "cdrs")[0]
		assert.Equal(t, masked, text(t, cdr["token_uid"]))
		var cdrToken map[string]string
		require.NoError(t, json.Unmarshal(cdr["token"], &cdrToken))
		assert.Equal(t, masked, cdrToken["uid"])
		assert.Equal(t, "***************E5F6", cdrToken["contract_id"])
		assert.Equal(t, "RFID", cdrToken["type"])

		rule := b.lines(t, "session_rules")[0]
		assert.Equal(t, masked, text(t, rule["scope_ref"]), "the rule is for a token")

		var payload map[string]any
		require.NoError(t, json.Unmarshal(b.lines(t, "commands")[0]["payload"], &payload))
		assert.Equal(t, map[string]any{"connectorId": float64(1), "idTag": masked}, payload)

		assert.NotContains(t, b.text(), uidA, "the identifier is nowhere in the export")
		assert.NotContains(t, b.text(), uidA[:10])
	})

	t.Run("no secret is in the export", func(t *testing.T) {
		all := b.text()
		for _, secret := range []string{passwordHashA, commandSecretA, "SECRET-ONBOARDING-HASH", "SECRET", signingKey} {
			assert.NotContains(t, all, secret)
		}
		station := b.lines(t, "stations")[0]
		assert.Equal(t, stationA, text(t, station["charge_station_id"]))
		assert.NotContains(t, station, "base64_sha256_password")

		var payload map[string]string
		require.NoError(t, json.Unmarshal(b.lines(t, "commands")[1]["payload"], &payload))
		assert.Equal(t, map[string]string{"key": "AuthorizationKey", "value": "***"}, payload)
	})

	t.Run("an event says that the export is there, without a URL to it", func(t *testing.T) {
		emitted := f.events.Take(t)
		require.Len(t, emitted, 1)
		event := emitted[0]
		assert.Equal(t, "tenant.export_completed", event.Type)
		assert.Equal(t, orgA, event.OrgId)
		assert.Equal(t, "urn:cpms:"+orgA+":tenant_data_job/"+job.Id, event.Subject)
		assert.Equal(t, requester, event.Actor)
		assert.Equal(t, start.Add(time.Minute), event.Time)

		var data events.TenantExportCompletedData
		require.NoError(t, json.Unmarshal(event.Data, &data))
		assert.Equal(t, events.TenantExportCompletedData{
			JobId: job.Id, OrgId: orgA, FileId: *done.FileId, ObjectKey: *done.ObjectKey, Sha256: *done.Sha256,
			SizeBytes: *done.SizeBytes, Counts: done.Counts, Masked: true, ExpiresAt: ptr(start.Add(time.Minute).Add(exportKept)),
		}, data)
		for _, part := range []string{"http", publicBaseURL, "download_url", "/d/"} {
			assert.NotContains(t, string(event.Data), part)
		}
	})

	t.Run("the next run takes the next job, and then there is none", func(t *testing.T) {
		f.run(t)
		other, err := f.engine.LatestTenantDataJob(ctx, orgB, store.TenantDataJobExport, nil)
		require.NoError(t, err)
		assert.Equal(t, store.TenantDataJobSucceeded, other.Status)
		assert.Contains(t, f.bundle(t, *other.ObjectKey).text(), stationB)

		ran, err := f.RunOnce(ctx)
		require.NoError(t, err)
		assert.False(t, ran)
		assert.Len(t, f.events.Take(t), 1)
	})
}

func TestRunOnceWritesAnUnmaskedExport(t *testing.T) {
	f := newFixture(t)
	job, err := f.RequestExport(sensitive(), orgA, requester, true)
	require.NoError(t, err)

	// the job is run without the caller: what was asked for is in the job
	f.run(t)
	done := f.job(t, orgA, job.Id)
	require.Equal(t, store.TenantDataJobSucceeded, done.Status)
	b := f.bundle(t, *done.ObjectKey)

	assert.False(t, b.manifest.Masked)
	assert.Equal(t, uidA, text(t, b.lines(t, "tokens")[0]["uid"]))
	assert.Equal(t, "GBTWK"+uidA, text(t, b.lines(t, "tokens")[0]["contract_id"]))
	assert.Equal(t, uidA, text(t, b.lines(t, "transactions")[0]["token_uid"]))
	assert.Equal(t, uidA, text(t, b.lines(t, "session_rules")[0]["scope_ref"]))
	assert.Contains(t, string(b.lines(t, "cdrs")[0]["token"]), uidA)
	assert.Contains(t, string(b.lines(t, "commands")[0]["payload"]), uidA)

	// the secrets and the other tenants stay out of it all the same
	all := b.text()
	for _, hidden := range []string{"SECRET", uidB, orgB} {
		assert.NotContains(t, all, hidden)
	}

	records := f.filesOf(t, orgA)
	require.Len(t, records, 1)
	assert.JSONEq(t, `{"job_id":"`+job.Id+`","masked":false}`, string(records[0].Metadata))

	emitted := f.events.Take(t)
	require.Len(t, emitted, 1)
	var data events.TenantExportCompletedData
	require.NoError(t, json.Unmarshal(emitted[0].Data, &data))
	assert.False(t, data.Masked)
}

func TestDownloadURL(t *testing.T) {
	ctx := context.Background()

	t.Run("a succeeded export has a URL that works for a day", func(t *testing.T) {
		f := newFixture(t)
		job := f.request(t, orgA)
		f.run(t)
		done := f.job(t, orgA, job.Id)

		downloadURL, expires, err := f.DownloadURL(ctx, done)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(downloadURL, publicBaseURL+"/d/"), "the endpoint of the manager")
		assert.Equal(t, start.Add(24*time.Hour), expires)
		assert.Equal(t, time.UTC, expires.Location())

		// each call makes a URL; none is kept
		assert.NotContains(t, string(done.Params), "http")
		assert.Nil(t, done.Error)
	})

	t.Run("the configured lifetime, and never longer than the file is kept", func(t *testing.T) {
		f := newFixture(t)
		f.Config.ExportURLTTL = 2 * time.Hour
		job := f.request(t, orgA)
		f.run(t)
		done := f.job(t, orgA, job.Id)

		_, expires, err := f.DownloadURL(ctx, done)
		require.NoError(t, err)
		assert.Equal(t, start.Add(2*time.Hour), expires)

		f.clock.SetTime(start.Add(exportKept - 30*time.Minute))
		_, expires, err = f.DownloadURL(ctx, done)
		require.NoError(t, err)
		assert.Equal(t, start.Add(exportKept), expires, "the URL ends when the file is deleted")

		f.clock.SetTime(start.Add(exportKept))
		_, _, err = f.DownloadURL(ctx, done)
		require.ErrorIs(t, err, tenantdata.ErrNoDownload, "the time of the file is over")
	})

	t.Run("a job without a file has none", func(t *testing.T) {
		f := newFixture(t)
		job := f.request(t, orgA)
		_, _, err := f.DownloadURL(ctx, job)
		require.ErrorIs(t, err, tenantdata.ErrNoDownload, "queued")
		_, _, err = f.DownloadURL(ctx, nil)
		require.ErrorIs(t, err, tenantdata.ErrNoDownload)

		f.run(t)
		done := f.job(t, orgA, job.Id)
		_, _, err = f.DownloadURL(ctx, done)
		require.NoError(t, err)

		// the retention, or somebody, deleted the file: the job stays, its download is gone
		require.NoError(t, f.files.Delete(ctx, *done.FileId))
		_, _, err = f.DownloadURL(ctx, done)
		require.ErrorIs(t, err, tenantdata.ErrNoDownload)

		// a job that names a file of another org, or of another kind, gets no URL to it
		other := f.request(t, orgB)
		f.run(t)
		otherDone := f.job(t, orgB, other.Id)
		forged := *done
		forged.FileId = otherDone.FileId
		_, _, err = f.DownloadURL(ctx, &forged)
		require.ErrorIs(t, err, tenantdata.ErrNoDownload)
		unknown := *done
		unknown.FileId = ptr("0193b2c4-0000-7000-8000-00000000f0f0")
		_, _, err = f.DownloadURL(ctx, &unknown)
		require.ErrorIs(t, err, tenantdata.ErrNoDownload)
	})

	t.Run("the file of an unmasked export is for those who may see the identifiers of tokens", func(t *testing.T) {
		f := newFixture(t)
		job, err := f.RequestExport(sensitive(), orgA, requester, true)
		require.NoError(t, err)
		f.run(t)
		done := f.job(t, orgA, job.Id)
		require.Equal(t, store.TenantDataJobSucceeded, done.Status)

		for name, ctx := range map[string]context.Context{
			"nobody": context.Background(),
			"a caller that may manage tenants": tenancy.WithPrincipal(context.Background(),
				&tenancy.Principal{Subject: "svc:billing", Perms: []string{tenancy.PermTenantManage}}),
		} {
			_, _, err = f.DownloadURL(ctx, done)
			require.ErrorIs(t, err, tenantdata.ErrForbidden, name)
		}
		downloadURL, _, err := f.DownloadURL(sensitive(), done)
		require.NoError(t, err)
		assert.NotEmpty(t, downloadURL)

		// a masked export has no such limit
		masked := f.request(t, orgB)
		f.run(t)
		_, _, err = f.DownloadURL(ctx, f.job(t, orgB, masked.Id))
		require.NoError(t, err)
	})

	t.Run("while the file store is off or not ready the error says so", func(t *testing.T) {
		f := newFixture(t)
		job := f.request(t, orgA)
		f.run(t)
		done := f.job(t, orgA, job.Id)

		ready := f.Files
		notReady, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) { return nil, errors.New("no") }, errors.New("vault is sealed"))
		require.NoError(t, err)
		f.Files = notReady
		_, _, err = f.DownloadURL(ctx, done)
		require.ErrorIs(t, err, files.ErrNotReady)

		f.Files = nil
		_, _, err = f.DownloadURL(ctx, done)
		require.ErrorIs(t, err, tenantdata.ErrNotConfigured)

		f.Files = ready
		_, _, err = f.DownloadURL(ctx, done)
		require.NoError(t, err)
	})
}

// failingData is the data of the tenants with one dataset that cannot be read.
type failingData struct {
	store.TenantDataStore
	dataset store.TenantDataset
	err     error
	// during is called in the dataset before it fails or goes on
	during func()
}

func (d *failingData) ExportTenantDataset(ctx context.Context, orgId string, dataset store.TenantDataset, emit func(row json.RawMessage) error) (int64, error) {
	if dataset == d.dataset {
		if d.during != nil {
			d.during()
		}
		if d.err != nil {
			return 0, d.err
		}
	}
	return d.TenantDataStore.ExportTenantDataset(ctx, orgId, dataset, emit)
}

// failingPuts is an object store that reads the content and then fails.
type failingPuts struct {
	files.ObjectStore
	err error
}

func (s *failingPuts) Put(_ context.Context, _ string, r io.Reader, _ int64, _ string) (files.ObjectInfo, error) {
	_, _ = io.Copy(io.Discard, r)
	return files.ObjectInfo{}, s.err
}

func TestRunOnceFailsTheJob(t *testing.T) {
	ctx := context.Background()

	// assertFailed checks that the job is failed with the reason, that an event says so,
	// and that nothing of its file is left
	assertFailed := func(t *testing.T, f *fixture, job *store.TenantDataJob, reason string) {
		t.Helper()
		failed := f.job(t, orgA, job.Id)
		assert.Equal(t, store.TenantDataJobFailed, failed.Status)
		assert.Equal(t, ptr(reason), failed.Error)
		assert.NotNil(t, failed.CompletedAt)
		assert.Nil(t, failed.FileId)
		assert.Nil(t, failed.ObjectKey)
		assert.Nil(t, failed.Sha256)
		assert.Empty(t, failed.Counts)

		assert.Empty(t, f.objects.Keys(), "nothing is left in the object store")
		records := f.filesOf(t, orgA)
		require.Len(t, records, 1)
		assert.Equal(t, store.FileStatusFailed, records[0].Status)

		emitted := f.events.Take(t)
		require.Len(t, emitted, 1)
		assert.Equal(t, "tenant.export_failed", emitted[0].Type)
		assert.Equal(t, orgA, emitted[0].OrgId)
		assert.Equal(t, requester, emitted[0].Actor)
		assert.JSONEq(t, `{"job_id":"`+job.Id+`","org_id":"`+orgA+`","error":"`+reason+`"}`, string(emitted[0].Data))

		_, _, err := f.DownloadURL(ctx, failed)
		require.ErrorIs(t, err, tenantdata.ErrNoDownload)
	}

	t.Run("when the data cannot be read, with an error that says nothing of the cause", func(t *testing.T) {
		f := newFixture(t)
		f.Data = &failingData{TenantDataStore: f.engine, dataset: "cdrs",
			err: errors.New(`pq: connection to postgres://manager:SECRET-DSN@db failed while reading token ` + uidA)}
		job := f.request(t, orgA)

		f.run(t)
		assertFailed(t, f, job, "the data of the tenant could not be read")
	})

	t.Run("when the file cannot be written", func(t *testing.T) {
		f := newFixture(t, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
			return &failingPuts{ObjectStore: memory, err: errors.New("s3: access key AKIASECRET denied")}
		}))
		job := f.request(t, orgA)

		f.run(t)
		assertFailed(t, f, job, "the export file could not be written")
	})

	t.Run("and the tenant can ask again", func(t *testing.T) {
		f := newFixture(t)
		broken := &failingData{TenantDataStore: f.engine, dataset: "tokens", err: errors.New("no")}
		f.Data = broken
		first := f.request(t, orgA)
		f.run(t)
		require.Equal(t, store.TenantDataJobFailed, f.job(t, orgA, first.Id).Status)

		// a job that failed is not run again by itself
		ran, err := f.RunOnce(ctx)
		require.NoError(t, err)
		assert.False(t, ran)

		broken.err = nil
		second := f.request(t, orgA)
		assert.NotEqual(t, first.Id, second.Id)
		f.run(t)
		assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgA, second.Id).Status)
	})
}

func TestRunOnceWhenTheRunnerIsStopped(t *testing.T) {
	f := newFixture(t)
	job := f.request(t, orgA)

	// the manager is shut down while the export is written
	ctx, cancel := context.WithCancel(context.Background())
	interrupted := &failingData{TenantDataStore: f.engine, dataset: "tokens", during: cancel}
	f.Data = interrupted
	ran, err := f.RunOnce(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, ran)

	// the job is not failed: it is still running, for a runner that is gone
	left := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobRunning, left.Status)
	assert.Equal(t, 1, left.Attempts)
	assert.Empty(t, f.objects.Keys(), "nothing of the file is left")
	records := f.filesOf(t, orgA)
	require.Len(t, records, 1)
	assert.Equal(t, store.FileStatusFailed, records[0].Status)
	assert.Empty(t, f.events.Take(t), "no event for a job that has not ended")

	// while its heartbeat is fresh nobody takes it
	interrupted.during = nil
	f.clock.SetTime(start.Add(tenantdata.DefaultStaleAfter))
	ran, err = f.RunOnce(context.Background())
	require.NoError(t, err)
	assert.False(t, ran)

	// then it is claimed again and starts from the beginning, with a new file
	f.clock.SetTime(start.Add(tenantdata.DefaultStaleAfter + time.Second))
	f.run(t)
	done := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, 2, done.Attempts)
	assert.Equal(t, ptr(start), done.StartedAt, "when it was started first")
	records = f.filesOf(t, orgA)
	require.Len(t, records, 2)
	assert.Equal(t, []string{*done.ObjectKey}, f.objects.Keys())
	assert.Equal(t, int64(1), done.Counts["tokens"])
	emitted := f.events.Take(t)
	require.Len(t, emitted, 1)
	assert.Equal(t, "tenant.export_completed", emitted[0].Type)
}

func TestRunOnceGivesUpAJobThatWasStartedTooOften(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	job := f.request(t, orgA)

	// three runners took the job and went away without a word
	now := start
	for attempt := 1; attempt <= tenantdata.DefaultMaxAttempts; attempt++ {
		claimed, err := f.engine.ClaimTenantDataJob(ctx, []store.TenantDataJobKind{store.TenantDataJobExport}, now,
			tenantdata.DefaultStaleAfter, tenantdata.DefaultMaxAttempts)
		require.NoError(t, err)
		require.Equal(t, attempt, claimed.Attempts)
		now = now.Add(tenantdata.DefaultStaleAfter + time.Second)
	}

	f.clock.SetTime(now)
	ran, err := f.RunOnce(ctx)
	require.NoError(t, err)
	assert.False(t, ran, "it is not started a fourth time")

	failed := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobFailed, failed.Status)
	assert.Equal(t, ptr("the export was given up: it was started as often as an export may be and never finished"), failed.Error)
	assert.Equal(t, ptr(now), failed.CompletedAt)
	assert.Equal(t, tenantdata.DefaultMaxAttempts, failed.Attempts)

	emitted := f.events.Take(t)
	require.Len(t, emitted, 1)
	assert.Equal(t, "tenant.export_failed", emitted[0].Type)
	assert.Contains(t, string(emitted[0].Data), job.Id)

	// once: the next run finds nothing to give up
	ran, err = f.RunOnce(ctx)
	require.NoError(t, err)
	assert.False(t, ran)
	assert.Empty(t, f.events.Take(t))

	// and the tenant can ask again
	again := f.request(t, orgA)
	assert.NotEqual(t, job.Id, again.Id)
}

func TestRunOnceLeavesAJobThatAnotherRunnerTook(t *testing.T) {
	ctx := context.Background()

	t.Run("when the job was claimed again before it ended", func(t *testing.T) {
		f := newFixture(t)
		job := f.request(t, orgA)
		// while this runner writes the last dataset, its heartbeat is taken for too old
		// and another runner claims the job
		f.Data = &failingData{TenantDataStore: f.engine, dataset: "ocpi_registrations", during: func() {
			_, err := f.engine.ClaimTenantDataJob(ctx, []store.TenantDataJobKind{store.TenantDataJobExport},
				start.Add(time.Hour), tenantdata.DefaultStaleAfter, tenantdata.DefaultMaxAttempts)
			require.NoError(t, err)
		}}

		ran, err := f.RunOnce(ctx)
		require.NoError(t, err)
		assert.True(t, ran)

		// the job is the job of the other runner; what this one wrote is thrown away
		taken := f.job(t, orgA, job.Id)
		assert.Equal(t, store.TenantDataJobRunning, taken.Status)
		assert.Equal(t, 2, taken.Attempts)
		assert.Nil(t, taken.FileId)
		assert.Empty(t, f.objects.Keys())
		records := f.filesOf(t, orgA)
		require.Len(t, records, 1)
		assert.Equal(t, store.FileStatusDeleted, records[0].Status)
		assert.Empty(t, f.events.Take(t))
	})

	t.Run("when a heartbeat says so, it stops writing", func(t *testing.T) {
		f := newFixture(t)
		f.HeartbeatInterval = 5 * time.Millisecond
		job := f.request(t, orgA)

		var once sync.Once
		stopped := make(chan struct{})
		f.Data = &blockingData{TenantDataStore: f.engine, dataset: "tokens", before: func(exportCtx context.Context) {
			once.Do(func() {
				_, err := f.engine.ClaimTenantDataJob(ctx, []store.TenantDataJobKind{store.TenantDataJobExport},
					start.Add(time.Hour), tenantdata.DefaultStaleAfter, tenantdata.DefaultMaxAttempts)
				require.NoError(t, err)
				// the next heartbeat finds the job gone and ends the work
				select {
				case <-exportCtx.Done():
					close(stopped)
				case <-time.After(10 * time.Second):
				}
			})
		}}

		ran, err := f.RunOnce(ctx)
		require.NoError(t, err)
		assert.True(t, ran)
		select {
		case <-stopped:
		default:
			t.Fatal("the export was not stopped when its job was taken")
		}

		taken := f.job(t, orgA, job.Id)
		assert.Equal(t, store.TenantDataJobRunning, taken.Status, "the job is left to the runner that has it")
		assert.Equal(t, 2, taken.Attempts)
		assert.Empty(t, f.objects.Keys())
		assert.Empty(t, f.events.Take(t))
	})
}

// blockingData calls before with the ctx of the export when the dataset is read.
type blockingData struct {
	store.TenantDataStore
	dataset store.TenantDataset
	before  func(ctx context.Context)
}

func (d *blockingData) ExportTenantDataset(ctx context.Context, orgId string, dataset store.TenantDataset, emit func(row json.RawMessage) error) (int64, error) {
	if dataset == d.dataset {
		d.before(ctx)
	}
	return d.TenantDataStore.ExportTenantDataset(ctx, orgId, dataset, emit)
}

// While a runner works on a job it says so, and so keeps the job.
func TestRunOnceSendsHeartbeats(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.HeartbeatInterval = 5 * time.Millisecond
	job := f.request(t, orgA)

	var seen *time.Time
	f.Data = &blockingData{TenantDataStore: f.engine, dataset: "tokens", before: func(context.Context) {
		// the work takes long: the clock is four minutes on, and a heartbeat says so
		f.clock.SetTime(start.Add(4 * time.Minute))
		require.Eventually(t, func() bool {
			seen = f.job(t, orgA, job.Id).HeartbeatAt
			return seen != nil && seen.Equal(start.Add(4*time.Minute))
		}, 10*time.Second, 5*time.Millisecond)

		// with the heartbeat no other runner takes the job, eight minutes after its start
		_, err := f.engine.ClaimTenantDataJob(ctx, []store.TenantDataJobKind{store.TenantDataJobExport},
			start.Add(8*time.Minute), tenantdata.DefaultStaleAfter, tenantdata.DefaultMaxAttempts)
		require.ErrorIs(t, err, store.ErrNotFound)
	}}

	f.run(t)
	require.NotNil(t, seen)
	done := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, 1, done.Attempts)
}

// The end of a job and its event are one change: when the event cannot be stored, the job
// has not ended, and its file is not kept.
func TestRunOnceEndsTheJobAndEmitsTheEventTogether(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	job := f.request(t, orgA)

	f.events.Events.Err = errors.New("the outbox is full")
	ran, err := f.RunOnce(ctx)
	require.ErrorContains(t, err, "the outbox is full")
	assert.True(t, ran)

	left := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobRunning, left.Status, "a job without its event has not ended")
	assert.Nil(t, left.FileId)
	assert.Nil(t, left.CompletedAt)
	assert.Empty(t, f.objects.Keys(), "a file that no job points to is deleted")
	records := f.filesOf(t, orgA)
	require.Len(t, records, 1)
	assert.Equal(t, store.FileStatusDeleted, records[0].Status)
	assert.Empty(t, f.events.Take(t))

	// the job is run again when its heartbeat is old, as the job of a runner that went away
	f.events.Events.Err = nil
	f.clock.SetTime(start.Add(tenantdata.DefaultStaleAfter + time.Second))
	f.run(t)
	done := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, 2, done.Attempts)
	assert.Equal(t, []string{*done.ObjectKey}, f.objects.Keys())
	emitted := f.events.Take(t)
	require.Len(t, emitted, 1)
	assert.Equal(t, "tenant.export_completed", emitted[0].Type)
}

// A run whose first change cannot be stored takes no job.
func TestRunOnceWhenTheStoreFails(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	job := f.request(t, orgA)

	f.events.Tx.CommitErr = errors.New("the database is gone")
	ran, err := f.RunOnce(ctx)
	require.ErrorContains(t, err, "tenant data jobs: the database is gone")
	assert.False(t, ran)
	assert.Equal(t, store.TenantDataJobQueued, f.job(t, orgA, job.Id).Status)
	assert.Empty(t, f.objects.Keys())
	assert.Empty(t, f.events.Take(t))

	// the run of the job runner says so, and the next one goes on
	require.ErrorContains(t, f.Job().Run(ctx), "the database is gone")
	f.events.Tx.CommitErr = nil
	require.NoError(t, f.Job().Run(ctx))
	assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgA, job.Id).Status)
}

func TestJob(t *testing.T) {
	f := newFixture(t)
	first := f.request(t, orgA)
	second := f.request(t, orgB)

	job := f.Job()
	assert.Equal(t, "tenant-data-jobs", job.Name)
	assert.Regexp(t, `^[a-z0-9-]+$`, job.Name)
	assert.Equal(t, 30*time.Second, job.Interval)

	// one run takes every job that waits
	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgA, first.Id).Status)
	assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgB, second.Id).Status)
	assert.Len(t, f.events.Take(t), 2)
	require.NoError(t, job.Run(context.Background()))

	// a run that is stopped says so
	f.request(t, orgA)
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, job.Run(stopped))
}

func ptr[T any](v T) *T { return &v }
