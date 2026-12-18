// SPDX-License-Identifier: Apache-2.0

package tenantdata_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/files/filestest"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

const (
	archivePrefix = "cpms/"
	archiveReason = "the contract ended on 30 November; ticket 4711"
)

// defaultRetainUntil is until when an archive that is asked for at start without a date
// is retained.
var defaultRetainUntil = start.Add(tenantdata.DefaultArchiveRetention)

var archiveKinds = []store.TenantDataJobKind{store.TenantDataJobArchive}

// newArchiveFixture is the fixture with a legal archive and with org A cancelled.
func newArchiveFixture(t testing.TB) (*fixture, *files.MemoryArchiveStore) {
	t.Helper()
	f := newFixture(t)
	archive := files.NewMemoryArchiveStore()
	provider, err := files.NewArchiveProvider(archive)
	require.NoError(t, err)
	f.Archive = provider
	f.Config.ArchivePrefix = archivePrefix
	f.setStatus(t, orgA, store.TenantStatusCancelled)
	return f, archive
}

func (f *fixture) setStatus(t testing.TB, orgId string, status store.TenantStatus) {
	t.Helper()
	found, err := f.engine.SetTenantStatus(context.Background(), orgId, status)
	require.NoError(t, err)
	require.True(t, found)
}

func (f *fixture) requestArchive(t testing.TB, orgId string) *store.TenantDataJob {
	t.Helper()
	job, err := f.RequestArchive(context.Background(), orgId, requester, "", "")
	require.NoError(t, err)
	return job
}

// noArchiveJob checks that the org has no archive job at all.
func (f *fixture) noArchiveJob(t testing.TB, orgId string) {
	t.Helper()
	_, err := f.engine.LatestTenantDataJob(context.Background(), orgId, store.TenantDataJobArchive, nil)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// archived is a legal archive as it was read back from the archive store.
type archived struct {
	prefix   string
	manifest tenantdata.ArchiveManifest
	// raw is the manifest as it is stored
	raw []byte
	// stored is each file as it is stored, and content what it holds
	stored  map[string][]byte
	content map[string][]byte
}

func gunzip(t testing.TB, compressed []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	require.NoError(t, err)
	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	return content
}

func jsonLines(t testing.TB, content []byte) []map[string]json.RawMessage {
	t.Helper()
	var rows []map[string]json.RawMessage
	scanner := bufio.NewScanner(bytes.NewReader(content))
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var row map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &row))
		rows = append(rows, row)
	}
	require.NoError(t, scanner.Err())
	return rows
}

// lines returns the rows of a set.
func (a *archived) lines(t testing.TB, set store.TenantArchiveSet) []map[string]json.RawMessage {
	t.Helper()
	content, found := a.content[string(set)+tenantdata.ArchiveFileSuffix]
	require.True(t, found, string(set))
	return jsonLines(t, content)
}

// column returns the text values of a column of a set, in the order of the rows.
func (a *archived) column(t testing.TB, set store.TenantArchiveSet, name string) []string {
	t.Helper()
	var values []string
	for _, row := range a.lines(t, set) {
		values = append(values, text(t, row[name]))
	}
	return values
}

// text returns everything that the files of the archive hold, uncompressed, without the
// manifest.
func (a *archived) text() string {
	var all strings.Builder
	for _, file := range a.manifest.Files {
		all.Write(a.content[file.Name])
	}
	return all.String()
}

// readArchive reads the archive whose manifest has the key.
func readArchive(t testing.TB, archive *files.MemoryArchiveStore, manifestKey string) *archived {
	t.Helper()
	require.True(t, strings.HasSuffix(manifestKey, "/"+tenantdata.ManifestName), manifestKey)
	a := &archived{prefix: strings.TrimSuffix(manifestKey, tenantdata.ManifestName), stored: map[string][]byte{}, content: map[string][]byte{}}
	object, found := archive.Object(manifestKey)
	require.True(t, found, manifestKey)
	assert.Equal(t, "application/json", object.ContentType)
	a.raw = object.Content
	require.NoError(t, json.Unmarshal(object.Content, &a.manifest))
	for _, file := range a.manifest.Files {
		object, found := archive.Object(a.prefix + file.Name)
		require.True(t, found, file.Name)
		assert.Equal(t, "application/gzip", object.ContentType, file.Name)
		a.stored[file.Name] = object.Content
		a.content[file.Name] = gunzip(t, object.Content)
	}
	return a
}

// seedArchive adds to what seed stores: for org A a tariff with three versions, a second
// session whose CDR was corrected (the CDRs name the versions 1 and 2), and a third session
// without a CDR; for org B a tariff and a session with a CDR that names it. It returns the
// ids of the CDRs of org A that it made, and of the tariffs of A and B.
func seedArchive(t testing.TB, engine *inmemory.Store) (cdrsOfA []string, tariffA, tariffB string) {
	t.Helper()
	ctx := context.Background()
	version := func(price money.Amount) *store.TariffVersion {
		return &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice-of-the-tenant", Elements: []store.TariffElement{{
			PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: price, StepSize: 1}},
		}}}
	}
	ofA := &store.Tariff{OrgId: orgA, PartyRef: "party-a", Name: "Standard A"}
	require.NoError(t, engine.CreateTariff(ctx, ofA, version(2500)))
	require.NoError(t, engine.AddTariffVersion(ctx, ofA.Id, 1, version(2600)))
	require.NoError(t, engine.AddTariffVersion(ctx, ofA.Id, 2, version(2700)))
	ofB := &store.Tariff{OrgId: orgB, PartyRef: "party-b", Name: "Standard B"}
	require.NoError(t, engine.CreateTariff(ctx, ofB, version(1100)))

	cdr := func(orgId, station, tx, uid string, tariffId *string, tariffVersion int) *store.Cdr {
		return &store.Cdr{
			OrgId: orgId, StationKey: station, TransactionId: tx, FinancialType: store.CdrFinancialTypeDebit,
			StartDateTime: start.Add(-4 * time.Hour), EndDateTime: start.Add(-3 * time.Hour), AuthMethod: store.CdrAuthMethodAuthRequest,
			Token:    store.CdrToken{Uid: uid, Type: "RFID", ContractId: "GBTWK" + uid, CountryCode: "GB", PartyId: "TWK"},
			Currency: "EUR", ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
			TariffId: tariffId, TariffVersion: &tariffVersion,
			TotalEnergyWh: 8000, TotalTimeS: 3600, TotalChargingS: 3600,
			TotalCost: money.Price{ExclVat: 2_0000, InclVat: 2_4200}, TotalEnergyCost: money.Price{ExclVat: 2_0000, InclVat: 2_4200},
		}
	}
	require.NoError(t, engine.CreateTransaction(ctx, stationA, "tx-aaaa-2", uidA, "ISO14443", nil, 0, false))
	require.NoError(t, engine.CreateTransaction(ctx, stationA, "tx-aaaa-open", uidA, "ISO14443", nil, 0, false))
	require.NoError(t, engine.CreateTransaction(ctx, stationB, "tx-bbbb-2", uidB, "ISO14443", nil, 0, false))

	first := cdr(orgA, stationA, "tx-aaaa-2", uidA, &ofA.Id, 1)
	require.NoError(t, engine.CreateCdr(ctx, first))
	correction := &store.CdrCorrection{Mode: "rerate", Reason: "the idle time was counted too early", Actor: "user:alice",
		OriginalCdrId: first.Id, At: start.Add(-time.Hour)}
	credit := cdr(orgA, stationA, "tx-aaaa-2", uidA, &ofA.Id, 1)
	credit.FinancialType, credit.CreditReferenceId, credit.Correction = store.CdrFinancialTypeCredit, &first.Id, correction
	credit.TotalCost = money.Price{ExclVat: -2_0000, InclVat: -2_4200}
	credit.TotalEnergyCost = credit.TotalCost
	next := cdr(orgA, stationA, "tx-aaaa-2", uidA, &ofA.Id, 2)
	next.Revision, next.Correction = 1, correction
	require.NoError(t, engine.CreateCdrCorrection(ctx, credit, next))
	require.NoError(t, engine.CreateCdr(ctx, cdr(orgB, stationB, "tx-bbbb-2", uidB, &ofB.Id, 1)))
	return []string{first.Id, credit.Id, next.Id}, ofA.Id, ofB.Id
}

func TestNewServiceChecksTheArchiveConfig(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})
	for name, cfg := range map[string]tenantdata.Config{
		"the prefix of the legal archive":  {ArchivePrefix: "cpms"},
		"the retention of a legal archive": {ArchiveRetention: -time.Hour},
	} {
		_, err := tenantdata.NewService(engine, nil, events.NopEmitter{}, clock.RealClock{}, cfg)
		require.ErrorContains(t, err, name)
	}
	_, err := tenantdata.NewService(engine, nil, events.NopEmitter{}, clock.RealClock{},
		tenantdata.Config{ArchiveRetention: tenantdata.MaxArchiveDefaultRetention + time.Hour})
	require.ErrorContains(t, err, "the retention of a legal archive")

	service, err := tenantdata.NewService(engine, nil, events.NopEmitter{}, clock.RealClock{},
		tenantdata.Config{ArchivePrefix: "legal/cpms/", ArchiveRetention: tenantdata.MaxArchiveDefaultRetention})
	require.NoError(t, err)
	assert.Nil(t, service.Archive, "the legal archive is off until it is given a store")
}

func TestRequestArchive(t *testing.T) {
	ctx := context.Background()

	t.Run("makes a queued job that a later run writes", func(t *testing.T) {
		f, archive := newArchiveFixture(t)
		job, err := f.RequestArchive(ctx, strings.ToUpper(orgA), requester, "", "")
		require.NoError(t, err)
		assert.Equal(t, orgA, job.OrgId)
		assert.Equal(t, store.TenantDataJobArchive, job.Kind)
		assert.Equal(t, store.TenantDataJobQueued, job.Status)
		assert.Equal(t, requester, job.RequestedBy)
		assert.Equal(t, start, job.CreatedAt)
		assert.JSONEq(t, `{"retain_until":"2036-12-09T09:00:00Z","default_retention":true}`, string(job.Params),
			"without a date the archive is retained for the configured time: 87600 hours are 3650 days")
		request, ok := tenantdata.ArchiveOf(job)
		require.True(t, ok)
		assert.Equal(t, tenantdata.ArchiveRequest{RetainUntil: defaultRetainUntil}, request)

		assert.Empty(t, archive.Keys(), "nothing is written by the request")
		assert.Zero(t, archive.Checks(), "and the bucket is not asked")
		assert.Empty(t, f.events.Take(t))

		got, err := f.GetJob(ctx, orgA, job.Id)
		require.NoError(t, err)
		assert.Equal(t, job.Id, got.Id)
	})

	t.Run("with the day through which it is retained, and why", func(t *testing.T) {
		f, _ := newArchiveFixture(t)
		job, err := f.RequestArchive(ctx, orgA, requester, "2036-12-31", archiveReason)
		require.NoError(t, err)
		request, ok := tenantdata.ArchiveOf(job)
		require.True(t, ok)
		assert.Equal(t, time.Date(2037, 1, 1, 0, 0, 0, 0, time.UTC), request.RetainUntil,
			"through the whole of the day in UTC: until the start of the next day")
		assert.Equal(t, archiveReason, request.Reason)
		assert.JSONEq(t, `{"retain_until":"2037-01-01T00:00:00Z","reason":"`+archiveReason+`"}`, string(job.Params))

		// the bounds: today is a day that is not over, and thirty years from now is the most
		f.clock.SetTime(start)
		for date, want := range map[string]time.Time{
			"2026-12-12": time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC),
			"2056-12-11": time.Date(2056, 12, 12, 0, 0, 0, 0, time.UTC),
		} {
			g, _ := newArchiveFixture(t)
			job, err := g.RequestArchive(ctx, orgA, requester, date, "")
			require.NoError(t, err, date)
			request, _ := tenantdata.ArchiveOf(job)
			assert.Equal(t, want, request.RetainUntil, date)
		}
	})

	t.Run("the configured retention, to the second and never shorter", func(t *testing.T) {
		f, _ := newArchiveFixture(t)
		f.Config.ArchiveRetention = 48 * time.Hour
		f.clock.SetTime(start.Add(1500 * time.Millisecond))
		job := f.requestArchive(t, orgA)
		request, _ := tenantdata.ArchiveOf(job)
		assert.Equal(t, start.Add(48*time.Hour+2*time.Second), request.RetainUntil)
	})

	t.Run("a reason of the most characters fits", func(t *testing.T) {
		f, _ := newArchiveFixture(t)
		// characters that JSON writes long
		reason := strings.Repeat("<", 250) + strings.Repeat(" ", 125) + strings.Repeat("語", 125)
		job, err := f.RequestArchive(ctx, orgA, requester, "", reason)
		require.NoError(t, err)
		request, _ := tenantdata.ArchiveOf(job)
		assert.Equal(t, reason, request.Reason)
		assert.LessOrEqual(t, len(job.Params), store.MaxTenantDataJobParamsBytes)
	})

	t.Run("is refused, and nothing is made", func(t *testing.T) {
		f, archive := newArchiveFixture(t)
		invalid := func(t *testing.T, err error, field string) {
			t.Helper()
			var refused *tenantdata.InvalidRequestError
			require.ErrorAs(t, err, &refused)
			assert.Equal(t, field, refused.Field)
			assert.NotEmpty(t, refused.Message)
		}

		// a date that is none, in every form that is not YYYY-MM-DD
		for _, date := range []string{"2036-12-31T00:00:00Z", "31-12-2036", "2036-02-30", "20361231", "tomorrow", " 2036-12-31", "2036-12-31 "} {
			_, err := f.RequestArchive(ctx, orgA, requester, date, "")
			invalid(t, err, "retain_until")
			assert.NotContains(t, err.Error(), strings.TrimSpace(date), "the error does not repeat the value")
		}
		// a day that is over, and a day that is too far away to be meant
		for _, date := range []string{"2026-12-11", "2020-01-01", "2056-12-12", "2136-12-31", "9999-12-31"} {
			_, err := f.RequestArchive(ctx, orgA, requester, date, "")
			invalid(t, err, "retain_until")
		}
		// a reason that is too long, or no text
		for _, reason := range []string{strings.Repeat("x", 501), strings.Repeat("語", 501), "a\x00b", "\xff\xfe"} {
			_, err := f.RequestArchive(ctx, orgA, requester, "", reason)
			invalid(t, err, "reason")
		}
		// what is wrong with the request is said before the tenant is looked at
		_, err := f.RequestArchive(ctx, orgNone, requester, "never", "")
		invalid(t, err, "retain_until")

		// an org that is not a tenant
		for _, org := range []string{orgNone, "not-an-org", ""} {
			_, err := f.RequestArchive(ctx, org, requester, "", "")
			require.ErrorIs(t, err, tenantdata.ErrTenantNotFound, org)
		}

		// a tenant that is not cancelled: active (org B), and suspended
		_, err = f.RequestArchive(ctx, orgB, requester, "", "")
		require.ErrorIs(t, err, tenantdata.ErrTenantNotCancelled)
		f.setStatus(t, orgB, store.TenantStatusSuspended)
		_, err = f.RequestArchive(ctx, orgB, requester, "2036-12-31", archiveReason)
		require.ErrorIs(t, err, tenantdata.ErrTenantNotCancelled)

		f.noArchiveJob(t, orgA)
		f.noArchiveJob(t, orgB)
		assert.Empty(t, archive.Keys())
		assert.Empty(t, f.events.Take(t))
	})

	t.Run("without a legal archive every request is refused first", func(t *testing.T) {
		f, _ := newArchiveFixture(t)
		f.Archive = nil
		for _, org := range []string{orgA, orgB, orgNone, "not-an-org"} {
			_, err := f.RequestArchive(ctx, org, requester, "never", strings.Repeat("x", 501))
			require.ErrorIs(t, err, tenantdata.ErrArchiveNotConfigured, org)
		}
		f.noArchiveJob(t, orgA)

		// the file store is no legal archive: an export can still be asked for
		_, err := f.RequestExport(ctx, orgA, requester, false)
		require.NoError(t, err)
	})

	t.Run("gives the job that is there to a request that asks the same, and refuses one that asks something else", func(t *testing.T) {
		f, _ := newArchiveFixture(t)
		first := f.requestArchive(t, orgA)

		// the same again, later and by somebody else: the job that is there
		f.clock.SetTime(start.Add(time.Hour))
		again, err := f.RequestArchive(ctx, orgA, "svc:another", "", "")
		require.NoError(t, err)
		assert.Equal(t, first.Id, again.Id)
		assert.Equal(t, requester, again.RequestedBy, "the job is the one that was asked for first")
		request, _ := tenantdata.ArchiveOf(again)
		assert.Equal(t, defaultRetainUntil, request.RetainUntil, "and keeps the time of the first request")

		// something else: a reason, a date, even the date that the job has
		for name, asked := range map[string][2]string{
			"a reason":                  {"", archiveReason},
			"a date":                    {"2036-12-31", ""},
			"the date that the job has": {"2036-12-08", ""},
		} {
			_, err := f.RequestArchive(ctx, orgA, requester, asked[0], asked[1])
			require.ErrorIs(t, err, tenantdata.ErrArchiveInProgress, name)
			assert.Contains(t, err.Error(), first.Id, name)
		}

		// an export of the org is another kind of job, and does not stand in the way
		export, err := f.RequestExport(ctx, orgA, requester, false)
		require.NoError(t, err)
		assert.NotEqual(t, first.Id, export.Id)

		// once the archive has ended, a request makes a new job
		for range 2 {
			f.run(t)
		}
		require.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgA, first.Id).Status)
		second, err := f.RequestArchive(ctx, orgA, requester, "2036-12-31", archiveReason)
		require.NoError(t, err)
		assert.NotEqual(t, first.Id, second.Id)

		// with a date and a reason: the same date and the same reason are the same request
		same, err := f.RequestArchive(ctx, orgA, requester, "2036-12-31", archiveReason)
		require.NoError(t, err)
		assert.Equal(t, second.Id, same.Id)
		for name, asked := range map[string][2]string{
			"another date":   {"2037-01-01", archiveReason},
			"no date":        {"", archiveReason},
			"another reason": {"2036-12-31", archiveReason + "."},
			"no reason":      {"2036-12-31", ""},
		} {
			_, err := f.RequestArchive(ctx, orgA, requester, asked[0], asked[1])
			require.ErrorIs(t, err, tenantdata.ErrArchiveInProgress, name)
		}
	})
}

func TestArchiveOf(t *testing.T) {
	for name, job := range map[string]*store.TenantDataJob{
		"no job":                    nil,
		"an export":                 {Kind: store.TenantDataJobExport, Params: json.RawMessage(`{"retain_until":"2036-12-31T00:00:00Z"}`)},
		"parameters without a date": {Kind: store.TenantDataJobArchive, Params: json.RawMessage(`{"reason":"x"}`)},
		"parameters that are none":  {Kind: store.TenantDataJobArchive, Params: json.RawMessage(`{"retain_until":"soon"}`)},
		"no parameters":             {Kind: store.TenantDataJobArchive},
	} {
		_, ok := tenantdata.ArchiveOf(job)
		assert.False(t, ok, name)
	}
	request, ok := tenantdata.ArchiveOf(&store.TenantDataJob{Kind: store.TenantDataJobArchive,
		Params: json.RawMessage(`{"retain_until":"2036-12-31T01:00:00+01:00","reason":"x"}`)})
	require.True(t, ok)
	assert.Equal(t, tenantdata.ArchiveRequest{RetainUntil: time.Date(2036, 12, 31, 0, 0, 0, 0, time.UTC), Reason: "x"}, request)
}

func TestRunOnceWritesTheArchive(t *testing.T) {
	ctx := context.Background()
	f, archive := newArchiveFixture(t)
	madeOfA, tariffA, tariffB := seedArchive(t, f.engine)
	retainUntil := time.Date(2037, 1, 1, 0, 0, 0, 0, time.UTC)
	job, err := f.RequestArchive(ctx, orgA, requester, "2036-12-31", archiveReason)
	require.NoError(t, err)

	f.clock.SetTime(start.Add(time.Minute))
	f.run(t)

	done := f.job(t, orgA, job.Id)
	require.Equal(t, store.TenantDataJobSucceeded, done.Status, "%v", done.Error)
	assert.Equal(t, 1, done.Attempts)
	assert.Nil(t, done.Error)
	assert.Nil(t, done.FileId, "an archive is no file of the file store")
	assert.Empty(t, f.filesOf(t, orgA))
	assert.Empty(t, f.objects.Keys(), "and nothing of it is in the bucket of the file store")
	prefix := archivePrefix + orgA + "/" + job.Id + "/attempt-1/"
	require.NotNil(t, done.ObjectKey)
	assert.Equal(t, prefix+"manifest.json", *done.ObjectKey, "the job points to the manifest")
	assert.Equal(t, map[string]int64{"cdrs": 4, "sessions": 2, "tariff_versions": 2}, done.Counts)
	assert.Equal(t, 1, archive.Checks(), "the bucket was asked once, before anything was written")

	// the objects: three files and the manifest, each retained until the time
	assert.Equal(t, []string{prefix + "cdrs.ndjson.gz", prefix + "manifest.json", prefix + "sessions.ndjson.gz", prefix + "tariff_versions.ndjson.gz"},
		archive.Keys())
	for _, key := range archive.Keys() {
		object, _ := archive.Object(key)
		assert.Equal(t, retainUntil, object.RetainUntil, key)
	}

	a := readArchive(t, archive, *done.ObjectKey)
	assert.Equal(t, ptr(sha256Hex(a.raw)), done.Sha256, "the SHA-256 of the manifest")
	assert.Equal(t, ptr(int64(len(a.raw))), done.SizeBytes)
	assert.Equal(t, tenantdata.ArchiveManifest{
		Product: "cpms", AppVersion: "1.2.3", OrgId: orgA, JobId: job.Id, GeneratedAt: start.Add(time.Minute),
		RetainUntil: retainUntil, RetentionMode: "GOVERNANCE", Reason: archiveReason, RequestedBy: requester,
		Files: []tenantdata.ManifestFile{
			{Name: "cdrs.ndjson.gz", Rows: 4, Sha256: sha256Hex(a.stored["cdrs.ndjson.gz"])},
			{Name: "sessions.ndjson.gz", Rows: 2, Sha256: sha256Hex(a.stored["sessions.ndjson.gz"])},
			{Name: "tariff_versions.ndjson.gz", Rows: 2, Sha256: sha256Hex(a.stored["tariff_versions.ndjson.gz"])},
		},
	}, a.manifest)
	var document map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(a.raw, &document))
	assert.ElementsMatch(t, []string{"product", "app_version", "org_id", "job_id", "generated_at", "retain_until", "retention_mode",
		"reason", "requested_by", "files"}, slices.Collect(mapKeys(document)))

	// the CDRs: every CDR of the org, with the CDR that a correction took back, its credit
	// CDR and the CDR that replaced it
	cdrs := a.lines(t, store.TenantArchiveCdrs)
	require.Len(t, cdrs, 4)
	ids := a.column(t, store.TenantArchiveCdrs, "id")
	assert.True(t, slices.IsSorted(ids))
	for _, id := range madeOfA {
		assert.Contains(t, ids, id)
	}
	assert.ElementsMatch(t, []string{"DEBIT", "DEBIT", "DEBIT", "CREDIT"}, a.column(t, store.TenantArchiveCdrs, "financial_type"))
	for _, row := range cdrs {
		assert.Equal(t, orgA, text(t, row["org_id"]))
		assert.Equal(t, uidA, text(t, row["token_uid"]), "the token is in the archive as it is stored: nothing is masked")
		assert.Len(t, row, len(store.TenantArchiveSets[0].Columns), "a row has the columns of the set")
	}

	// the sessions that the CDRs name, and no other: not the one without a CDR
	assert.Equal(t, []string{"tx-aaaa", "tx-aaaa-2"}, a.column(t, store.TenantArchiveSessions, "id"))
	for _, row := range a.lines(t, store.TenantArchiveSessions) {
		assert.Equal(t, stationA, text(t, row["charge_station_id"]))
		assert.Equal(t, uidA, text(t, row["token_uid"]))
		assert.NotContains(t, row, "id_token_group")
	}
	// the tariff versions that the CDRs name, and no other: not version 3
	versions := a.lines(t, store.TenantArchiveTariffVersions)
	require.Len(t, versions, 2)
	for i, row := range versions {
		assert.Equal(t, tariffA, text(t, row["tariff_id"]))
		assert.Equal(t, fmt.Sprint(i+1), string(row["version"]))
		assert.NotContains(t, row, "created_by")
	}

	// nothing of the other tenant, no secret, and nothing that the sets leave out
	all := a.text()
	for _, other := range []string{orgB, stationB, uidB, tariffB, "tx-bbbb", passwordHashA, commandSecretA, "SECRET-", "alice-of-the-tenant"} {
		assert.NotContains(t, all, other)
	}
	assert.NotContains(t, all, archiveReason, "the reason is in the manifest only")

	// the event of the archive, with what the job says and without the reason
	emitted := f.events.Take(t)
	require.Len(t, emitted, 1)
	assert.Equal(t, "tenant.archive_completed", emitted[0].Type)
	assert.Equal(t, orgA, emitted[0].OrgId)
	assert.Equal(t, requester, emitted[0].Actor)
	assert.Equal(t, "urn:cpms:"+orgA+":tenant_data_job/"+job.Id, emitted[0].Subject)
	assert.JSONEq(t, `{"job_id":"`+job.Id+`","org_id":"`+orgA+`","manifest_key":"`+prefix+`manifest.json","sha256":"`+*done.Sha256+`",`+
		`"size_bytes":`+fmt.Sprint(len(a.raw))+`,"retain_until":"2037-01-01T00:00:00Z",`+
		`"counts":{"cdrs":4,"sessions":2,"tariff_versions":2}}`, string(emitted[0].Data))
	assert.Zero(t, f.events.Events.OutsideTx(), "the event is stored with the end of the job")

	// the other tenant, once it is cancelled, gets its own and only its own
	f.setStatus(t, orgB, store.TenantStatusCancelled)
	other := f.requestArchive(t, orgB)
	f.run(t)
	otherDone := f.job(t, orgB, other.Id)
	require.Equal(t, store.TenantDataJobSucceeded, otherDone.Status)
	assert.True(t, strings.HasPrefix(*otherDone.ObjectKey, archivePrefix+orgB+"/"+other.Id+"/"))
	b := readArchive(t, archive, *otherDone.ObjectKey)
	assert.Equal(t, map[string]int64{"cdrs": 2, "sessions": 2, "tariff_versions": 1}, otherDone.Counts)
	for _, mine := range []string{orgA, stationA, uidA, tariffA, "tx-aaaa"} {
		assert.NotContains(t, b.text(), mine)
	}
	assert.Empty(t, b.manifest.Reason)
	assert.Len(t, archive.Keys(), 8, "nothing of the first archive was written over or removed")
}

func mapKeys[V any](m map[string]V) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		for key := range m {
			if !yield(key) {
				return
			}
		}
	}
}

// A CDR keeps its org when its charge station moves to another one: it is in the archive of
// the org that it was made for, with its session.
func TestRunOnceArchivesTheCdrsOfAStationThatMoved(t *testing.T) {
	ctx := context.Background()
	f, archive := newArchiveFixture(t)
	_, err := f.engine.TransferChargeStation(ctx, store.TransferParams{StationKey: stationA, FromOrgId: orgA, ToOrgId: orgB})
	require.NoError(t, err)
	// the station charges on, for its new org
	require.NoError(t, f.engine.CreateTransaction(ctx, stationA, "tx-moved", uidB, "ISO14443", nil, 0, false))

	job := f.requestArchive(t, orgA)
	f.run(t)
	done := f.job(t, orgA, job.Id)
	require.Equal(t, store.TenantDataJobSucceeded, done.Status)
	a := readArchive(t, archive, *done.ObjectKey)
	assert.Equal(t, []string{stationA}, a.column(t, store.TenantArchiveCdrs, "station_key"))
	assert.Equal(t, []string{"tx-aaaa"}, a.column(t, store.TenantArchiveSessions, "id"))
	assert.Equal(t, []string{orgA}, a.column(t, store.TenantArchiveSessions, "org_id"))
	assert.NotContains(t, a.text(), "tx-moved")
}

// A tenant without CDRs has an archive too: three empty files and the manifest.
func TestRunOnceArchivesATenantWithoutCdrs(t *testing.T) {
	ctx := context.Background()
	f, archive := newArchiveFixture(t)
	const orgEmpty = "0193b2c4-0000-7000-8000-0000000000e0"
	putTenant(t, f.engine, orgEmpty, "eeee")
	f.setStatus(t, orgEmpty, store.TenantStatusCancelled)

	job, err := f.RequestArchive(ctx, orgEmpty, requester, "", "")
	require.NoError(t, err)
	f.run(t)
	done := f.job(t, orgEmpty, job.Id)
	require.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, map[string]int64{"cdrs": 0, "sessions": 0, "tariff_versions": 0}, done.Counts,
		"the number of the CDRs is there, and it is 0")
	a := readArchive(t, archive, *done.ObjectKey)
	require.Len(t, a.manifest.Files, 3)
	for _, file := range a.manifest.Files {
		assert.Zero(t, file.Rows)
		assert.Empty(t, a.content[file.Name])
		assert.Equal(t, sha256Hex(a.stored[file.Name]), file.Sha256)
	}
	assert.Equal(t, defaultRetainUntil, a.manifest.RetainUntil)
}

// assertArchiveFailed checks that the job is failed with the reason and that an event
// says so.
func assertArchiveFailed(t *testing.T, f *fixture, job *store.TenantDataJob, reason string) {
	t.Helper()
	failed := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobFailed, failed.Status)
	assert.Equal(t, ptr(reason), failed.Error)
	assert.NotNil(t, failed.CompletedAt)
	assert.Nil(t, failed.FileId)
	assert.Nil(t, failed.ObjectKey, "a failed archive has no manifest")
	assert.Nil(t, failed.Sha256)
	assert.Nil(t, failed.SizeBytes)
	assert.Empty(t, failed.Counts)

	emitted := f.events.Take(t)
	require.Len(t, emitted, 1)
	assert.Equal(t, "tenant.archive_failed", emitted[0].Type)
	assert.Equal(t, orgA, emitted[0].OrgId)
	assert.Equal(t, requester, emitted[0].Actor)
	assert.Equal(t, "urn:cpms:"+orgA+":tenant_data_job/"+job.Id, emitted[0].Subject)
	assert.JSONEq(t, `{"job_id":"`+job.Id+`","org_id":"`+orgA+`","error":"`+reason+`"}`, string(emitted[0].Data))
}

func TestRunOnceChecksTheBucketBeforeItWrites(t *testing.T) {
	ctx := context.Background()

	for name, tc := range map[string]struct {
		check error
		want  string
	}{
		"a bucket without an object lock": {
			&files.BucketNotCompliantError{Bucket: "legal", Lacks: files.BucketLacksObjectLock},
			"archive_bucket_not_compliant: the bucket of the legal archive has no object lock; nothing was written"},
		"a bucket with a default retention that is not GOVERNANCE": {
			&files.BucketNotCompliantError{Bucket: "legal", Lacks: files.BucketLacksGovernanceMode},
			"archive_bucket_not_compliant: the bucket of the legal archive has a default retention whose mode is not GOVERNANCE; nothing was written"},
		"a bucket without a default encryption": {
			&files.BucketNotCompliantError{Bucket: "legal", Lacks: files.BucketLacksEncryption},
			"archive_bucket_not_compliant: the bucket of the legal archive has no default encryption; nothing was written"},
		"a bucket without a default retention": {
			&files.BucketNotCompliantError{Bucket: "legal", Lacks: files.BucketLacksRetention},
			"archive_bucket_not_compliant: the bucket of the legal archive has no default retention; nothing was written"},
		"a bucket that does not exist": {
			fmt.Errorf("check: %w", &files.BucketNotCompliantError{Bucket: "legal", Lacks: files.BucketLacksExistence}),
			"archive_bucket_not_compliant: the bucket of the legal archive does not exist; nothing was written"},
		"a bucket that lacks something that has no fixed words": {
			&files.BucketNotCompliantError{Bucket: "legal", Lacks: "said AKIASECRET"},
			"archive_bucket_not_compliant: the bucket of the legal archive is not set up as a legal archive needs it; nothing was written"},
		"an object store that does not answer": {
			fmt.Errorf("dial tcp 10.0.0.7:9000 with key AKIASECRET: %w", files.ErrObjectStoreUnreachable),
			"the object store of the legal archive did not answer; nothing was written"},
		"an object store that takes too long": {
			context.DeadlineExceeded,
			"the object store of the legal archive did not answer; nothing was written"},
		"an object store that refuses the question": {
			errors.New("the object store answered 403 AccessDenied for AKIASECRET"),
			"the object store of the legal archive did not say how its bucket is set up; nothing was written"},
	} {
		t.Run(name, func(t *testing.T) {
			f, archive := newArchiveFixture(t)
			seedArchive(t, f.engine)
			archive.SetCheckError(tc.check)
			job := f.requestArchive(t, orgA)

			f.run(t)
			assertArchiveFailed(t, f, job, tc.want)
			assert.Empty(t, archive.Keys(), "nothing was written")
			assert.Equal(t, 1, archive.Checks())
			assert.NotContains(t, tc.want, "AKIASECRET")

			// the bucket is asked each time a job runs: once it is right, a new job is written
			archive.SetCheckError(nil)
			ran, err := f.RunOnce(ctx)
			require.NoError(t, err)
			assert.False(t, ran, "a failed job is not run again by itself")
			again := f.requestArchive(t, orgA)
			assert.NotEqual(t, job.Id, again.Id)
			f.run(t)
			assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgA, again.Id).Status)
			assert.Equal(t, 2, archive.Checks())
			assert.Len(t, archive.Keys(), 4)
		})
	}
}

func TestRunOnceRefusesAnArchiveThatMustNotBeWritten(t *testing.T) {
	ctx := context.Background()

	t.Run("when the tenant is not cancelled any more", func(t *testing.T) {
		for _, status := range []store.TenantStatus{store.TenantStatusActive, store.TenantStatusSuspended} {
			f, archive := newArchiveFixture(t)
			job := f.requestArchive(t, orgA)
			// the tenant was made active again before the job ran (and then suspended)
			f.setStatus(t, orgA, store.TenantStatusActive)
			f.setStatus(t, orgA, status)

			f.run(t)
			assertArchiveFailed(t, f, job, "the tenant is not cancelled any more; nothing was written")
			assert.Empty(t, archive.Keys(), string(status))
			assert.Zero(t, archive.Checks(), "the bucket is not even asked")
		}
	})

	t.Run("when the day until which it was to be retained is over", func(t *testing.T) {
		f, archive := newArchiveFixture(t)
		job, err := f.RequestArchive(ctx, orgA, requester, "2026-12-12", "")
		require.NoError(t, err)
		// the job waited: for the archive store, or for a runner
		f.clock.SetTime(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC))

		f.run(t)
		assertArchiveFailed(t, f, job, "the date until which the archive was to be retained has passed; nothing was written")
		assert.Empty(t, archive.Keys())
	})

	t.Run("when its request cannot be read", func(t *testing.T) {
		f, archive := newArchiveFixture(t)
		job, created, err := f.engine.CreateTenantDataJob(ctx, &store.TenantDataJob{
			OrgId: orgA, Kind: store.TenantDataJobArchive, RequestedBy: requester, Params: json.RawMessage(`{"reason":"no date"}`),
		})
		require.NoError(t, err)
		require.True(t, created)

		f.run(t)
		assertArchiveFailed(t, f, job, "the request of the archive could not be read; nothing was written")
		assert.Empty(t, archive.Keys())
	})
}

// failingArchiveData is the data of the tenants whose snapshot cannot read one set.
type failingArchiveData struct {
	store.TenantDataStore
	set store.TenantArchiveSet
	err error
	// during is called with the ctx of the read before the set fails or goes on
	during func(ctx context.Context)
}

type failingSnapshot struct {
	store.TenantArchiveSnapshot
	data *failingArchiveData
}

func (d *failingArchiveData) ReadTenantArchive(ctx context.Context, orgId string, read func(store.TenantArchiveSnapshot) error) error {
	return d.TenantDataStore.ReadTenantArchive(ctx, orgId, func(snapshot store.TenantArchiveSnapshot) error {
		return read(&failingSnapshot{TenantArchiveSnapshot: snapshot, data: d})
	})
}

func (s *failingSnapshot) ReadSet(ctx context.Context, set store.TenantArchiveSet, emit func(row json.RawMessage) error) (int64, error) {
	if set == s.data.set {
		if s.data.during != nil {
			s.data.during(ctx)
		}
		if s.data.err != nil {
			return 0, s.data.err
		}
	}
	return s.TenantArchiveSnapshot.ReadSet(ctx, set, emit)
}

// failingArchive is an archive store that cannot write the objects whose key has a part.
type failingArchive struct {
	files.ArchiveStore
	part string
	err  error
}

func (s *failingArchive) PutRetained(ctx context.Context, key string, r io.Reader, size int64, contentType string, retainUntil time.Time) (files.ObjectInfo, error) {
	if strings.Contains(key, s.part) {
		// the object store takes a part of the content and then gives up
		_, _ = io.CopyN(io.Discard, r, 16)
		return files.ObjectInfo{}, s.err
	}
	return s.ArchiveStore.PutRetained(ctx, key, r, size, contentType, retainUntil)
}

func (f *fixture) useArchive(t testing.TB, archive files.ArchiveStore) {
	t.Helper()
	provider, err := files.NewArchiveProvider(archive)
	require.NoError(t, err)
	f.Archive = provider
}

func manifests(keys []string) []string {
	var found []string
	for _, key := range keys {
		if strings.HasSuffix(key, "/"+tenantdata.ManifestName) {
			found = append(found, key)
		}
	}
	return found
}

func TestRunOnceFailsTheArchive(t *testing.T) {
	ctx := context.Background()

	t.Run("when the data cannot be read, with an error that says nothing of the cause", func(t *testing.T) {
		f, archive := newArchiveFixture(t)
		seedArchive(t, f.engine)
		broken := &failingArchiveData{TenantDataStore: f.engine, set: store.TenantArchiveSessions,
			err: errors.New(`pq: connection to postgres://manager:SECRET-DSN@db failed while reading token ` + uidA)}
		f.Data = broken
		job := f.requestArchive(t, orgA)

		f.run(t)
		assertArchiveFailed(t, f, job, "the data of the tenant could not be read; no archive was made")
		// what was written before it failed stays: nothing of an archive is ever removed.
		// There is no manifest, so there is no archive.
		prefix := archivePrefix + orgA + "/" + job.Id + "/attempt-1/"
		assert.Equal(t, []string{prefix + "cdrs.ndjson.gz"}, archive.Keys())

		// and the tenant can ask again: a new job writes under its own keys
		broken.err = nil
		again := f.requestArchive(t, orgA)
		f.run(t)
		done := f.job(t, orgA, again.Id)
		require.Equal(t, store.TenantDataJobSucceeded, done.Status)
		assert.Equal(t, []string{*done.ObjectKey}, manifests(archive.Keys()))
		assert.Contains(t, archive.Keys(), prefix+"cdrs.ndjson.gz", "the object of the failed job is still there")
		assert.Len(t, archive.Keys(), 5)
	})

	for name, part := range map[string]string{
		"when a file cannot be written":     "sessions.ndjson.gz",
		"when the first file cannot be":     "cdrs.ndjson.gz",
		"when the manifest cannot be":       "manifest.json",
		"when the last file cannot be":      "tariff_versions.ndjson.gz",
		"when nothing at all can be stored": "/",
	} {
		t.Run(name, func(t *testing.T) {
			f, archive := newArchiveFixture(t)
			seedArchive(t, f.engine)
			f.useArchive(t, &failingArchive{ArchiveStore: archive, part: part, err: errors.New("s3: access key AKIASECRET denied")})
			job := f.requestArchive(t, orgA)

			f.run(t)
			assertArchiveFailed(t, f, job, "the legal archive could not be written; no archive was made")
			assert.Empty(t, manifests(archive.Keys()), "there is no manifest, so there is no archive")
			for _, key := range archive.Keys() {
				assert.NotContains(t, key, part)
			}
		})
	}

	t.Run("when the object store says that the object is there already", func(t *testing.T) {
		f, archive := newArchiveFixture(t)
		job := f.requestArchive(t, orgA)
		// somebody wrote the key of the first file of the first attempt
		key := archivePrefix + orgA + "/" + job.Id + "/attempt-1/cdrs.ndjson.gz"
		_, err := archive.PutRetained(ctx, key, strings.NewReader("not an archive"), -1, "text/plain", start.Add(time.Hour))
		require.NoError(t, err)

		f.run(t)
		assertArchiveFailed(t, f, job, "the legal archive could not be written; no archive was made")
		object, _ := archive.Object(key)
		assert.Equal(t, "not an archive", string(object.Content), "an object of the archive is never written over")
		assert.Equal(t, []string{key}, archive.Keys())
	})
}

// A job whose runner went away is taken over by a later run, which starts from the
// beginning under keys of its own and ends the job with one manifest.
func TestRunOnceTakesOverAnArchiveWhoseRunnerIsGone(t *testing.T) {
	f, archive := newArchiveFixture(t)
	seedArchive(t, f.engine)
	job := f.requestArchive(t, orgA)

	// the manager is shut down while the second file is written
	ctx, cancel := context.WithCancel(context.Background())
	interrupted := &failingArchiveData{TenantDataStore: f.engine, set: store.TenantArchiveSessions, during: func(context.Context) { cancel() }}
	f.Data = interrupted
	ran, err := f.RunOnce(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, ran)

	// the job is not failed: it is still running, for a runner that is gone
	left := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobRunning, left.Status)
	assert.Equal(t, 1, left.Attempts)
	assert.Nil(t, left.ObjectKey)
	assert.Empty(t, f.events.Take(t), "no event for a job that has not ended")
	first := archivePrefix + orgA + "/" + job.Id + "/attempt-1/"
	assert.Equal(t, []string{first + "cdrs.ndjson.gz"}, archive.Keys(), "what it wrote stays, and is no archive")

	// while its heartbeat is fresh nobody takes it
	interrupted.during = nil
	f.clock.SetTime(start.Add(tenantdata.DefaultStaleAfter))
	ran, err = f.RunOnce(context.Background())
	require.NoError(t, err)
	assert.False(t, ran)

	// then it is claimed again and starts from the beginning, under the keys of its attempt
	f.clock.SetTime(start.Add(tenantdata.DefaultStaleAfter + time.Second))
	f.run(t)
	done := f.job(t, orgA, job.Id)
	require.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, 2, done.Attempts)
	second := archivePrefix + orgA + "/" + job.Id + "/attempt-2/"
	assert.Equal(t, ptr(second+"manifest.json"), done.ObjectKey)
	assert.Equal(t, []string{second + "manifest.json"}, manifests(archive.Keys()), "one manifest: one archive")
	assert.Equal(t, []string{
		first + "cdrs.ndjson.gz",
		second + "cdrs.ndjson.gz", second + "manifest.json", second + "sessions.ndjson.gz", second + "tariff_versions.ndjson.gz",
	}, archive.Keys(), "the object of the first attempt was not met, not written over and not removed")
	a := readArchive(t, archive, *done.ObjectKey)
	assert.Len(t, a.lines(t, store.TenantArchiveCdrs), 4)

	emitted := f.events.Take(t)
	require.Len(t, emitted, 1)
	assert.Equal(t, "tenant.archive_completed", emitted[0].Type)
	assert.Contains(t, string(emitted[0].Data), second+"manifest.json")
}

func TestRunOnceGivesUpAnArchiveThatWasStartedTooOften(t *testing.T) {
	ctx := context.Background()
	f, archive := newArchiveFixture(t)
	job := f.requestArchive(t, orgA)
	export := f.request(t, orgB)

	// three runners took the job and went away without a word
	now := start
	for attempt := 1; attempt <= tenantdata.DefaultMaxAttempts; attempt++ {
		claimed, err := f.engine.ClaimTenantDataJob(ctx, archiveKinds, now, tenantdata.DefaultStaleAfter, tenantdata.DefaultMaxAttempts)
		require.NoError(t, err)
		require.Equal(t, attempt, claimed.Attempts)
		now = now.Add(tenantdata.DefaultStaleAfter + time.Second)
	}

	f.clock.SetTime(now)
	// the run gives the archive up, and takes the export that waits
	f.run(t)
	assertArchiveFailedWith := "the legal archive was given up: it was started as often as an archive may be and never finished"
	failed := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobFailed, failed.Status)
	assert.Equal(t, ptr(assertArchiveFailedWith), failed.Error)
	assert.Equal(t, tenantdata.DefaultMaxAttempts, failed.Attempts)
	assert.Empty(t, archive.Keys())
	assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgB, export.Id).Status)

	emitted := f.events.Take(t)
	require.Len(t, emitted, 2)
	assert.Equal(t, "tenant.archive_failed", emitted[0].Type, "the event of an archive, not of an export")
	assert.JSONEq(t, `{"job_id":"`+job.Id+`","org_id":"`+orgA+`","error":"`+assertArchiveFailedWith+`"}`, string(emitted[0].Data))
	assert.Equal(t, "tenant.export_completed", emitted[1].Type)

	// and the tenant can ask again
	again := f.requestArchive(t, orgA)
	assert.NotEqual(t, job.Id, again.Id)
}

func TestRunOnceLeavesAnArchiveThatAnotherRunnerTook(t *testing.T) {
	ctx := context.Background()

	t.Run("when the job was claimed again before it ended", func(t *testing.T) {
		f, archive := newArchiveFixture(t)
		job := f.requestArchive(t, orgA)
		// while this runner writes the last file, its heartbeat is taken for too old and
		// another runner claims the job
		f.Data = &failingArchiveData{TenantDataStore: f.engine, set: store.TenantArchiveTariffVersions, during: func(context.Context) {
			_, err := f.engine.ClaimTenantDataJob(ctx, archiveKinds, start.Add(time.Hour), tenantdata.DefaultStaleAfter, tenantdata.DefaultMaxAttempts)
			require.NoError(t, err)
		}}

		ran, err := f.RunOnce(ctx)
		require.NoError(t, err)
		assert.True(t, ran)

		// the job is the job of the other runner. This one wrote a whole archive under the
		// keys of its attempt, manifest and all, and no job points to it
		taken := f.job(t, orgA, job.Id)
		assert.Equal(t, store.TenantDataJobRunning, taken.Status)
		assert.Equal(t, 2, taken.Attempts)
		assert.Nil(t, taken.ObjectKey)
		assert.Empty(t, f.events.Take(t))
		assert.Len(t, archive.Keys(), 4, "nothing is removed")
		for _, key := range archive.Keys() {
			assert.Contains(t, key, "/attempt-1/")
		}
	})

	t.Run("when a heartbeat says so, it stops writing", func(t *testing.T) {
		f, archive := newArchiveFixture(t)
		f.HeartbeatInterval = 5 * time.Millisecond
		job := f.requestArchive(t, orgA)

		var once sync.Once
		stopped := make(chan struct{})
		f.Data = &failingArchiveData{TenantDataStore: f.engine, set: store.TenantArchiveSessions, during: func(archiveCtx context.Context) {
			once.Do(func() {
				_, err := f.engine.ClaimTenantDataJob(ctx, archiveKinds, start.Add(time.Hour), tenantdata.DefaultStaleAfter, tenantdata.DefaultMaxAttempts)
				require.NoError(t, err)
				// the next heartbeat finds the job gone and ends the work
				select {
				case <-archiveCtx.Done():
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
			t.Fatal("the archive was not stopped when its job was taken")
		}

		taken := f.job(t, orgA, job.Id)
		assert.Equal(t, store.TenantDataJobRunning, taken.Status, "the job is left to the runner that has it")
		assert.Equal(t, 2, taken.Attempts)
		assert.Empty(t, manifests(archive.Keys()), "it wrote no manifest")
		assert.Empty(t, f.events.Take(t))
	})
}

// The end of a job and its event are one change: when the event cannot be stored, the job
// has not ended. The manifest that was written stays, because nothing of an archive is
// removed, and no job points to it.
func TestRunOnceEndsTheArchiveAndEmitsTheEventTogether(t *testing.T) {
	ctx := context.Background()
	f, archive := newArchiveFixture(t)
	job := f.requestArchive(t, orgA)

	f.events.Events.Err = errors.New("the outbox is full")
	ran, err := f.RunOnce(ctx)
	require.ErrorContains(t, err, "the outbox is full")
	assert.True(t, ran)

	left := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobRunning, left.Status, "a job without its event has not ended")
	assert.Nil(t, left.ObjectKey)
	assert.Nil(t, left.CompletedAt)
	assert.Empty(t, f.events.Take(t))
	assert.Len(t, archive.Keys(), 4)

	// the job is run again when its heartbeat is old, as the job of a runner that went away
	f.events.Events.Err = nil
	f.clock.SetTime(start.Add(tenantdata.DefaultStaleAfter + time.Second))
	f.run(t)
	done := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, 2, done.Attempts)
	assert.Equal(t, ptr(archivePrefix+orgA+"/"+job.Id+"/attempt-2/manifest.json"), done.ObjectKey,
		"the archive is the one that the job points to")
	assert.Len(t, archive.Keys(), 8)
	emitted := f.events.Take(t)
	require.Len(t, emitted, 1)
	assert.Equal(t, "tenant.archive_completed", emitted[0].Type)
}

// While the store of the legal archive is not ready, an archive can be asked for and its
// job waits; nothing else waits with it.
func TestRunOnceWaitsForTheArchiveStore(t *testing.T) {
	ctx := context.Background()
	f, archive := newArchiveFixture(t)
	var ready sync.Mutex
	var made files.ArchiveStore
	provider, err := files.NewDeferredArchiveProvider(func(context.Context) (files.ArchiveStore, error) {
		ready.Lock()
		defer ready.Unlock()
		if made == nil {
			return nil, errors.New("vault-kv://secret/legal-archive#secret_access_key: Vault is sealed")
		}
		return made, nil
	}, errors.New("Vault is sealed"))
	require.NoError(t, err)
	provider.RetryPause, provider.RetryMax = time.Millisecond, 5*time.Millisecond
	f.Archive = provider

	// the request is taken
	job := f.requestArchive(t, orgA)
	assert.Equal(t, store.TenantDataJobQueued, job.Status)

	// the job stays queued, run after run, and is not failed
	for range 3 {
		ran, err := f.RunOnce(ctx)
		require.NoError(t, err)
		assert.False(t, ran)
	}
	f.clock.SetTime(start.Add(24 * time.Hour))
	ran, err := f.RunOnce(ctx)
	require.NoError(t, err)
	assert.False(t, ran)
	waiting := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobQueued, waiting.Status)
	assert.Zero(t, waiting.Attempts)
	assert.Empty(t, f.events.Take(t))

	// an export does not wait for the legal archive
	export := f.request(t, orgB)
	f.run(t)
	assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgB, export.Id).Status)
	assert.Equal(t, store.TenantDataJobQueued, f.job(t, orgA, job.Id).Status)
	f.events.Take(t)

	// Vault gives the secret: the store is made, and the next run writes the archive
	ready.Lock()
	made = archive
	ready.Unlock()
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	provider.Run(runCtx)
	require.True(t, provider.Ready())
	f.run(t)
	done := f.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, 1, done.Attempts)
	assert.Len(t, archive.Keys(), 4)

	// and an archive does not wait for the file store: without one it is written all the same
	f.Files = nil
	again := f.requestArchive(t, orgA)
	f.run(t)
	assert.Equal(t, store.TenantDataJobSucceeded, f.job(t, orgA, again.Id).Status)
	// while an export has nowhere to go
	_, err = f.RequestExport(ctx, orgA, requester, false)
	require.ErrorIs(t, err, tenantdata.ErrNotConfigured)
}

// Without a legal archive no archive job is claimed: a job that is there from a time when
// the manager had one stays queued.
func TestRunOnceWithoutALegalArchive(t *testing.T) {
	ctx := context.Background()
	f, _ := newArchiveFixture(t)
	job := f.requestArchive(t, orgA)
	f.Archive = nil

	ran, err := f.RunOnce(ctx)
	require.NoError(t, err)
	assert.False(t, ran)
	assert.Equal(t, store.TenantDataJobQueued, f.job(t, orgA, job.Id).Status)

	// with neither store the run does nothing at all
	f.Files = nil
	ran, err = f.RunOnce(ctx)
	require.NoError(t, err)
	assert.False(t, ran)
}

// A whole archive run against an S3 object store that records every request: the manager
// asks how the bucket is set up before it writes, never removes an object or a version,
// never lifts a retention, and locks every object that it makes.
func TestArchiveRunAgainstAnObjectStoreThatRecordsEveryRequest(t *testing.T) {
	ctx := context.Background()
	const bucket = "maeve-legal-archive"
	newStore := func(t *testing.T, s3 *filestest.S3) files.ArchiveStore {
		t.Helper()
		archive, err := files.NewMinioArchiveStore(files.ArchiveS3Config{
			Endpoint: s3.Endpoint(), Region: "us-east-1", Bucket: bucket, PathStyle: true,
		}, files.Credentials{AccessKeyID: files.Secret("test-access-key"), SecretAccessKey: files.Secret("test-secret-access-key")})
		require.NoError(t, err)
		return archive
	}

	t.Run("a run that writes the archive", func(t *testing.T) {
		f, _ := newArchiveFixture(t)
		seedArchive(t, f.engine)
		s3 := filestest.NewS3(t, bucket)
		f.useArchive(t, newStore(t, s3))
		job, err := f.RequestArchive(ctx, orgA, requester, "2036-12-31", archiveReason)
		require.NoError(t, err)

		f.run(t)
		done := f.job(t, orgA, job.Id)
		require.Equal(t, store.TenantDataJobSucceeded, done.Status, "%v", done.Error)

		requests := s3.Requests()
		writes, starts := filestest.AssertOnlyRetainedWrites(t, bucket, requests, "2037-01-01T00:00:00Z")
		assert.Equal(t, 4, writes+starts, "three files and the manifest")
		// the bucket is asked before the first object is written
		firstWrite := slices.IndexFunc(requests, func(r filestest.Request) bool { return r.IsObjectWrite() || r.IsUploadStart() })
		require.Positive(t, firstWrite)
		var asked []string
		for _, request := range requests[:firstWrite] {
			require.Contains(t, []string{"GET", "HEAD"}, request.Method)
			asked = append(asked, request.Query.Encode())
		}
		assert.Contains(t, asked, "object-lock=")
		assert.Contains(t, asked, "encryption=")

		prefix := archivePrefix + orgA + "/" + job.Id + "/attempt-1/"
		assert.Equal(t, []string{prefix + "cdrs.ndjson.gz", prefix + "manifest.json", prefix + "sessions.ndjson.gz", prefix + "tariff_versions.ndjson.gz"}, s3.Keys())
		manifest, found := s3.Object(prefix + "manifest.json")
		require.True(t, found)
		assert.Equal(t, "GOVERNANCE", manifest.LockMode)
		assert.Equal(t, "2037-01-01T00:00:00Z", manifest.RetainUntil)
		assert.Equal(t, ptr(sha256Hex(manifest.Content)), done.Sha256)
		var document tenantdata.ArchiveManifest
		require.NoError(t, json.Unmarshal(manifest.Content, &document))
		for _, file := range document.Files {
			object, found := s3.Object(prefix + file.Name)
			require.True(t, found, file.Name)
			assert.Equal(t, file.Sha256, sha256Hex(object.Content), file.Name)
			assert.Len(t, jsonLines(t, gunzip(t, object.Content)), int(file.Rows), file.Name)
			assert.Equal(t, "GOVERNANCE", object.LockMode, file.Name)
		}
	})

	for name, change := range map[string]func(*filestest.S3){
		"a bucket without an object lock":              func(s *filestest.S3) { s.ObjectLock = false },
		"a bucket with a default COMPLIANCE retention": func(s *filestest.S3) { s.DefaultRetentionMode = "COMPLIANCE" },
		"a bucket without a default encryption":        func(s *filestest.S3) { s.Encryption = false },
		"a bucket that does not exist":                 func(s *filestest.S3) { s.Missing = true },
	} {
		t.Run(name+" gets no request that writes", func(t *testing.T) {
			f, _ := newArchiveFixture(t)
			seedArchive(t, f.engine)
			s3 := filestest.NewS3(t, bucket)
			s3.Set(change)
			f.useArchive(t, newStore(t, s3))
			job := f.requestArchive(t, orgA)

			f.run(t)
			failed := f.job(t, orgA, job.Id)
			require.Equal(t, store.TenantDataJobFailed, failed.Status)
			require.NotNil(t, failed.Error)
			assert.True(t, strings.HasPrefix(*failed.Error, "archive_bucket_not_compliant: "), *failed.Error)
			assert.True(t, strings.HasSuffix(*failed.Error, "; nothing was written"), *failed.Error)

			requests := s3.Requests()
			require.NotEmpty(t, requests)
			for _, request := range requests {
				assert.Contains(t, []string{"GET", "HEAD"}, request.Method, "the bucket is only asked: %s %s", request.Method, request.Path)
			}
			assert.Empty(t, s3.Keys())
		})
	}

	t.Run("an object store that does not answer gets nothing, and the job says so", func(t *testing.T) {
		f, _ := newArchiveFixture(t)
		s3 := filestest.NewS3(t, bucket)
		archive := newStore(t, s3)
		s3.Close()
		f.useArchive(t, archive)
		job := f.requestArchive(t, orgA)

		f.run(t)
		failed := f.job(t, orgA, job.Id)
		require.Equal(t, store.TenantDataJobFailed, failed.Status)
		assert.Equal(t, ptr("the object store of the legal archive did not answer; nothing was written"), failed.Error)
	})
}
