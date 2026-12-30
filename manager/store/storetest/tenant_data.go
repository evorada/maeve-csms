// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// tenantDataT0 is the time of the tenant data tests, with more digits than a store keeps.
var tenantDataT0 = time.Date(2026, 12, 12, 9, 0, 0, 123456789, time.UTC)

const (
	tenantDataStale       = 5 * time.Minute
	tenantDataMaxAttempts = 3

	tenantDataUnknownJob = "0193b2c4-0000-7000-8000-00000000f0f0"
)

var exportKind = []store.TenantDataJobKind{store.TenantDataJobExport}

// testExportJob is an export job of the org that was asked for so many minutes after
// tenantDataT0 and is not stored yet.
func testExportJob(orgId string, minutes int) *store.TenantDataJob {
	return &store.TenantDataJob{
		OrgId:       orgId,
		Kind:        store.TenantDataJobExport,
		Params:      json.RawMessage(`{"unmasked": false}`),
		RequestedBy: "svc:provisioner",
		CreatedAt:   tenantDataT0.Add(time.Duration(minutes) * time.Minute),
	}
}

func createTenantDataJob(t *testing.T, s store.Engine, job *store.TenantDataJob) *store.TenantDataJob {
	t.Helper()
	created, isNew, err := s.CreateTenantDataJob(context.Background(), job)
	require.NoError(t, err)
	require.True(t, isNew, "the org has an active job of the kind already")
	return created
}

func getTenantDataJob(t *testing.T, s store.Engine, orgId, jobId string) *store.TenantDataJob {
	t.Helper()
	job, err := s.GetTenantDataJob(context.Background(), orgId, jobId)
	require.NoError(t, err)
	require.NotNil(t, job)
	return job
}

func claimTenantDataJob(t *testing.T, s store.Engine, now time.Time) *store.TenantDataJob {
	t.Helper()
	job, err := s.ClaimTenantDataJob(context.Background(), exportKind, now, tenantDataStale, tenantDataMaxAttempts)
	require.NoError(t, err)
	require.NotNil(t, job)
	return job
}

// assertSameTenantDataJob compares two jobs: the parameters as JSON, because a store may
// give the object back with another layout, and everything else exactly.
func assertSameTenantDataJob(t *testing.T, want, got *store.TenantDataJob, msgAndArgs ...any) {
	t.Helper()
	require.NotNil(t, got, msgAndArgs...)
	assert.JSONEq(t, string(want.Params), string(got.Params), msgAndArgs...)
	w, g := *want, *got
	w.Params, g.Params = nil, nil
	assert.Equal(t, w, g, msgAndArgs...)
}

// TestTenantDataJobStore is the contract of store.TenantDataJobStore for the backends that
// keep the jobs on the data of the tenants.
func TestTenantDataJobStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	t0 := store.TenantDataTimestamp(tenantDataT0)

	t.Run("a job is created queued and read back", func(t *testing.T) {
		s := newStore(t)

		asked := testExportJob(strings.ToUpper(orgA), 0)
		// what a job is created with besides what was asked for is not taken over
		asked.Status = store.TenantDataJobSucceeded
		asked.Attempts = 7
		asked.Error = ptr("no")
		asked.FileId = ptr(tenantDataUnknownJob)
		asked.Counts = map[string]int64{"tokens": 3}
		asked.StartedAt, asked.HeartbeatAt, asked.CompletedAt = &t0, &t0, &t0

		created, isNew, err := s.CreateTenantDataJob(ctx, asked)
		require.NoError(t, err)
		require.True(t, isNew)
		require.NotEmpty(t, created.Id)
		assertSameTenantDataJob(t, &store.TenantDataJob{
			Id:          created.Id,
			OrgId:       orgA,
			Kind:        store.TenantDataJobExport,
			Status:      store.TenantDataJobQueued,
			Params:      json.RawMessage(`{"unmasked":false}`),
			RequestedBy: "svc:provisioner",
			Counts:      map[string]int64{},
			CreatedAt:   t0,
		}, created)
		assert.Equal(t, time.UTC, created.CreatedAt.Location())

		assertSameTenantDataJob(t, created, getTenantDataJob(t, s, orgA, created.Id))
		assertSameTenantDataJob(t, created, getTenantDataJob(t, s, strings.ToUpper(orgA), strings.ToUpper(created.Id)))

		for name, key := range map[string][2]string{
			"another org":             {orgB, created.Id},
			"a job that is not there": {orgA, tenantDataUnknownJob},
			"an id that is no UUID":   {orgA, "job-1"},
			"an org that is no UUID":  {"tenant-a", created.Id},
			"no id":                   {orgA, ""},
		} {
			_, err := s.GetTenantDataJob(ctx, key[0], key[1])
			assert.ErrorIs(t, err, store.ErrNotFound, name)
		}
	})

	t.Run("a job gets the id and the time that it was not given", func(t *testing.T) {
		s := newStore(t)
		before := time.Now().Add(-time.Minute)

		given := testExportJob(orgA, 0)
		given.Id = strings.ToUpper("0193b2c4-0000-7000-8000-00000000f0a1")
		given.Params = nil
		given.CreatedAt = time.Time{}
		created := createTenantDataJob(t, s, given)
		assert.Equal(t, "0193b2c4-0000-7000-8000-00000000f0a1", created.Id)
		assert.JSONEq(t, `{}`, string(created.Params))
		assert.WithinRange(t, created.CreatedAt, before, time.Now().Add(time.Minute))
		assert.Equal(t, created.CreatedAt, store.TenantDataTimestamp(created.CreatedAt), "the time is kept to the microsecond")

		generated := createTenantDataJob(t, s, testExportJob(orgB, 0))
		assert.NotEqual(t, created.Id, generated.Id)
		assert.Len(t, generated.Id, 36)
	})

	t.Run("what cannot be kept is refused", func(t *testing.T) {
		s := newStore(t)
		for name, change := range map[string]func(job *store.TenantDataJob){
			"no org":            func(job *store.TenantDataJob) { job.OrgId = "" },
			"an unknown kind":   func(job *store.TenantDataJob) { job.Kind = "delete" },
			"nobody asked":      func(job *store.TenantDataJob) { job.RequestedBy = "" },
			"parameters a list": func(job *store.TenantDataJob) { job.Params = json.RawMessage(`[1]`) },
			"an id no UUID":     func(job *store.TenantDataJob) { job.Id = "job-1" },
		} {
			job := testExportJob(orgA, 0)
			change(job)
			_, isNew, err := s.CreateTenantDataJob(ctx, job)
			require.Error(t, err, name)
			assert.False(t, isNew, name)
		}
		_, err := s.LatestTenantDataJob(ctx, orgA, store.TenantDataJobExport, nil)
		assert.ErrorIs(t, err, store.ErrNotFound, "nothing was stored")
	})

	t.Run("an org has one active job of a kind", func(t *testing.T) {
		s := newStore(t)
		first := createTenantDataJob(t, s, testExportJob(orgA, 0))

		again := testExportJob(orgA, 5)
		again.Params = json.RawMessage(`{"unmasked":true}`)
		again.RequestedBy = "svc:other"
		existing, isNew, err := s.CreateTenantDataJob(ctx, again)
		require.NoError(t, err)
		assert.False(t, isNew)
		assertSameTenantDataJob(t, first, existing, "the job that is there, as it is")

		// another org and another kind have jobs of their own
		other := createTenantDataJob(t, s, testExportJob(orgB, 1))
		assert.NotEqual(t, first.Id, other.Id)
		archive := testExportJob(orgA, 2)
		archive.Kind = store.TenantDataJobArchive
		archived := createTenantDataJob(t, s, archive)
		assert.Equal(t, store.TenantDataJobArchive, archived.Kind)

		// a running job is still the job of the org
		running := claimTenantDataJob(t, s, t0.Add(10*time.Minute))
		require.Equal(t, first.Id, running.Id)
		existing, isNew, err = s.CreateTenantDataJob(ctx, testExportJob(orgA, 11))
		require.NoError(t, err)
		assert.False(t, isNew)
		assertSameTenantDataJob(t, running, existing)

		// once it has ended, the next request makes a new job
		done := *running
		done.Status = store.TenantDataJobFailed
		done.Error = ptr("the export file could not be written")
		done.CompletedAt = ptr(t0.Add(12 * time.Minute))
		require.NoError(t, s.FinishTenantDataJob(ctx, &done))
		second := createTenantDataJob(t, s, testExportJob(orgA, 13))
		assert.NotEqual(t, first.Id, second.Id)
		assert.Equal(t, store.TenantDataJobQueued, second.Status)

		// the id of a job that is there is not given to another one
		taken := testExportJob(tenantOrgUnrelated, 14)
		taken.Id = first.Id
		_, isNew, err = s.CreateTenantDataJob(ctx, taken)
		assert.ErrorIs(t, err, store.ErrAlreadyExists)
		assert.False(t, isNew)
	})

	t.Run("two requests at once make one job", func(t *testing.T) {
		s := newStore(t)
		const callers = 8
		ids := make([]string, callers)
		created := make([]bool, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				job, isNew, err := s.CreateTenantDataJob(ctx, testExportJob(orgA, i))
				if assert.NoError(t, err) {
					ids[i], created[i] = job.Id, isNew
				}
			}()
		}
		wg.Wait()
		made := 0
		for i := range callers {
			assert.Equal(t, ids[0], ids[i], "every caller got the one job")
			if created[i] {
				made++
			}
		}
		assert.Equal(t, 1, made)
	})

	t.Run("the latest job of an org and a kind", func(t *testing.T) {
		s := newStore(t)
		_, err := s.LatestTenantDataJob(ctx, orgA, store.TenantDataJobExport, nil)
		assert.ErrorIs(t, err, store.ErrNotFound)

		first := createTenantDataJob(t, s, testExportJob(orgA, 0))
		claimed := claimTenantDataJob(t, s, t0.Add(time.Minute))
		done := *claimed
		done.Status = store.TenantDataJobSucceeded
		done.CompletedAt = ptr(t0.Add(2 * time.Minute))
		require.NoError(t, s.FinishTenantDataJob(ctx, &done))
		second := createTenantDataJob(t, s, testExportJob(orgA, 3))
		createTenantDataJob(t, s, testExportJob(orgB, 4))

		latest, err := s.LatestTenantDataJob(ctx, strings.ToUpper(orgA), store.TenantDataJobExport, nil)
		require.NoError(t, err)
		assert.Equal(t, second.Id, latest.Id)

		latest, err = s.LatestTenantDataJob(ctx, orgA, store.TenantDataJobExport, ptr(store.TenantDataJobSucceeded))
		require.NoError(t, err)
		assert.Equal(t, first.Id, latest.Id)
		assert.Equal(t, store.TenantDataJobSucceeded, latest.Status)

		_, err = s.LatestTenantDataJob(ctx, orgA, store.TenantDataJobExport, ptr(store.TenantDataJobFailed))
		assert.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.LatestTenantDataJob(ctx, orgA, store.TenantDataJobPurge, nil)
		assert.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.LatestTenantDataJob(ctx, tenantOrgUnknown, store.TenantDataJobExport, nil)
		assert.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.LatestTenantDataJob(ctx, "tenant-a", store.TenantDataJobExport, nil)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("the oldest queued job of the kinds is claimed", func(t *testing.T) {
		s := newStore(t)
		_, err := s.ClaimTenantDataJob(ctx, exportKind, t0, tenantDataStale, tenantDataMaxAttempts)
		assert.ErrorIs(t, err, store.ErrNotFound)

		purge := testExportJob(tenantOrgUnrelated, 0)
		purge.Kind = store.TenantDataJobPurge
		purged := createTenantDataJob(t, s, purge)
		younger := createTenantDataJob(t, s, testExportJob(orgB, 2))
		older := createTenantDataJob(t, s, testExportJob(orgA, 1))

		now := tenantDataT0.Add(10 * time.Minute)
		first := claimTenantDataJob(t, s, now)
		want := *older
		want.Status = store.TenantDataJobRunning
		want.Attempts = 1
		want.StartedAt = ptr(store.TenantDataTimestamp(now))
		want.HeartbeatAt = ptr(store.TenantDataTimestamp(now))
		assertSameTenantDataJob(t, &want, first)
		assertSameTenantDataJob(t, &want, getTenantDataJob(t, s, orgA, older.Id))

		second := claimTenantDataJob(t, s, now)
		assert.Equal(t, younger.Id, second.Id)

		// a job of a kind that was not asked for stays where it is
		_, err = s.ClaimTenantDataJob(ctx, exportKind, now, tenantDataStale, tenantDataMaxAttempts)
		assert.ErrorIs(t, err, store.ErrNotFound)
		assert.Equal(t, store.TenantDataJobQueued, getTenantDataJob(t, s, tenantOrgUnrelated, purged.Id).Status)
		_, err = s.ClaimTenantDataJob(ctx, nil, now, tenantDataStale, tenantDataMaxAttempts)
		assert.ErrorIs(t, err, store.ErrNotFound)

		other, err := s.ClaimTenantDataJob(ctx, []store.TenantDataJobKind{store.TenantDataJobArchive, store.TenantDataJobPurge}, now, tenantDataStale, tenantDataMaxAttempts)
		require.NoError(t, err)
		assert.Equal(t, purged.Id, other.Id)
	})

	t.Run("two runners never get the same job", func(t *testing.T) {
		s := newStore(t)
		const jobs = 6
		want := make([]string, jobs)
		for i := range jobs {
			orgId := fmt.Sprintf("0193b2c4-0000-7000-8000-0000000c%04d", i)
			want[i] = createTenantDataJob(t, s, testExportJob(orgId, i)).Id
		}

		const runners = 4 * jobs
		claimed := make(chan string, runners)
		var wg sync.WaitGroup
		for range runners {
			wg.Add(1)
			go func() {
				defer wg.Done()
				job, err := s.ClaimTenantDataJob(ctx, exportKind, t0.Add(time.Hour), tenantDataStale, tenantDataMaxAttempts)
				if errors.Is(err, store.ErrNotFound) {
					return
				}
				if assert.NoError(t, err) {
					claimed <- job.Id
				}
			}()
		}
		wg.Wait()
		close(claimed)
		var got []string
		for id := range claimed {
			got = append(got, id)
		}
		// a runner that found the next job locked by another one gets none: what is left is
		// claimed by the next run
		for {
			job, err := s.ClaimTenantDataJob(ctx, exportKind, t0.Add(time.Hour), tenantDataStale, tenantDataMaxAttempts)
			if errors.Is(err, store.ErrNotFound) {
				break
			}
			require.NoError(t, err)
			got = append(got, job.Id)
		}
		assert.ElementsMatch(t, want, got, "every job was claimed once")
	})

	t.Run("a running job without a runner is claimed again", func(t *testing.T) {
		s := newStore(t)
		job := createTenantDataJob(t, s, testExportJob(orgA, 0))
		first := claimTenantDataJob(t, s, t0)
		require.Equal(t, job.Id, first.Id)

		// its runner says that it is there: the job is not taken from it
		require.NoError(t, s.HeartbeatTenantDataJob(ctx, strings.ToUpper(job.Id), 1, tenantDataT0.Add(4*time.Minute)))
		heartbeat := store.TenantDataTimestamp(tenantDataT0.Add(4 * time.Minute))
		assert.Equal(t, &heartbeat, getTenantDataJob(t, s, orgA, job.Id).HeartbeatAt)
		_, err := s.ClaimTenantDataJob(ctx, exportKind, heartbeat.Add(tenantDataStale), tenantDataStale, tenantDataMaxAttempts)
		assert.ErrorIs(t, err, store.ErrNotFound, "a heartbeat that is as old as allowed is not too old")

		// the heartbeat is older than allowed: the runner is taken for gone
		now := heartbeat.Add(tenantDataStale + time.Second)
		second := claimTenantDataJob(t, s, now)
		want := *first
		want.Attempts = 2
		want.HeartbeatAt = &now
		assertSameTenantDataJob(t, &want, second, "it starts again; when it was started first stays")
		assert.Equal(t, &t0, second.StartedAt)

		// the runner that had it before writes nothing any more
		assert.ErrorIs(t, s.HeartbeatTenantDataJob(ctx, job.Id, 1, now.Add(time.Second)), store.ErrInvalidState)
		late := *first
		late.Status = store.TenantDataJobSucceeded
		late.ObjectKey = ptr("late")
		late.CompletedAt = ptr(now.Add(time.Second))
		assert.ErrorIs(t, s.FinishTenantDataJob(ctx, &late), store.ErrInvalidState)
		assertSameTenantDataJob(t, &want, getTenantDataJob(t, s, orgA, job.Id), "nothing was written")

		// the runner that has it now does
		require.NoError(t, s.HeartbeatTenantDataJob(ctx, job.Id, 2, now.Add(time.Minute)))
	})

	t.Run("a job that was claimed as often as allowed is failed", func(t *testing.T) {
		s := newStore(t)
		job := createTenantDataJob(t, s, testExportJob(orgA, 0))
		fresh := createTenantDataJob(t, s, testExportJob(orgB, 1))
		archive := testExportJob(tenantOrgUnrelated, 2)
		archive.Kind = store.TenantDataJobArchive
		archived := createTenantDataJob(t, s, archive)

		now := t0
		for attempt := 1; attempt <= tenantDataMaxAttempts; attempt++ {
			claimed := claimTenantDataJob(t, s, now)
			require.Equal(t, job.Id, claimed.Id)
			require.Equal(t, attempt, claimed.Attempts)

			// not stale yet, or not claimed often enough: nothing is failed
			failed, err := s.FailStaleTenantDataJobs(ctx, exportKind, now.Add(time.Minute), tenantDataStale, tenantDataMaxAttempts, "given up")
			require.NoError(t, err)
			assert.Empty(t, failed)
			if attempt < tenantDataMaxAttempts {
				failed, err = s.FailStaleTenantDataJobs(ctx, exportKind, now.Add(time.Hour), tenantDataStale, tenantDataMaxAttempts, "given up")
				require.NoError(t, err)
				assert.Empty(t, failed)
			}
			now = now.Add(tenantDataStale + time.Second)
		}

		// the other org's job is claimed now and is stale later too, with one attempt; the
		// archive job is stale with as many attempts as allowed, and of another kind
		other := claimTenantDataJob(t, s, now)
		require.Equal(t, fresh.Id, other.Id)
		for range tenantDataMaxAttempts {
			claimed, err := s.ClaimTenantDataJob(ctx, []store.TenantDataJobKind{store.TenantDataJobArchive}, now, 0, tenantDataMaxAttempts)
			require.NoError(t, err)
			require.Equal(t, archived.Id, claimed.Id)
			now = now.Add(time.Second)
		}
		now = now.Add(time.Hour)

		// it is not claimed a fourth time
		claimed, err := s.ClaimTenantDataJob(ctx, exportKind, now, tenantDataStale, tenantDataMaxAttempts)
		require.NoError(t, err)
		require.Equal(t, fresh.Id, claimed.Id, "only the job that may be claimed again is")
		_, err = s.ClaimTenantDataJob(ctx, exportKind, now, tenantDataStale, tenantDataMaxAttempts)
		assert.ErrorIs(t, err, store.ErrNotFound)

		_, err = s.FailStaleTenantDataJobs(ctx, exportKind, now, tenantDataStale, tenantDataMaxAttempts, "")
		require.Error(t, err, "a failed job has a reason")

		failed, err := s.FailStaleTenantDataJobs(ctx, exportKind, now, tenantDataStale, tenantDataMaxAttempts, "given up")
		require.NoError(t, err)
		require.Len(t, failed, 1)
		want := getTenantDataJob(t, s, orgA, job.Id)
		assertSameTenantDataJob(t, want, failed[0])
		assert.Equal(t, store.TenantDataJobFailed, want.Status)
		assert.Equal(t, ptr("given up"), want.Error)
		assert.Equal(t, &now, want.CompletedAt)
		assert.Equal(t, tenantDataMaxAttempts, want.Attempts)
		assert.Equal(t, &t0, want.StartedAt)

		// the others are as they were
		assert.Equal(t, store.TenantDataJobRunning, getTenantDataJob(t, s, orgB, fresh.Id).Status)
		assert.Equal(t, store.TenantDataJobRunning, getTenantDataJob(t, s, tenantOrgUnrelated, archived.Id).Status)
		failed, err = s.FailStaleTenantDataJobs(ctx, exportKind, now, tenantDataStale, tenantDataMaxAttempts, "given up")
		require.NoError(t, err)
		assert.Empty(t, failed, "a job is failed once")

		// the org can ask again
		createTenantDataJob(t, s, testExportJob(orgA, 600))
	})

	t.Run("a job ends with what it made", func(t *testing.T) {
		s := newStore(t)
		job := createTenantDataJob(t, s, testExportJob(orgA, 0))

		queued := *job
		queued.Status = store.TenantDataJobSucceeded
		queued.CompletedAt = ptr(t0)
		assert.ErrorIs(t, s.FinishTenantDataJob(ctx, &queued), store.ErrInvalidState, "a job that nobody claimed does not end")
		assert.ErrorIs(t, s.HeartbeatTenantDataJob(ctx, job.Id, 0, t0), store.ErrInvalidState)

		claimed := claimTenantDataJob(t, s, t0.Add(time.Minute))
		done := *claimed
		done.Status = store.TenantDataJobSucceeded
		done.FileId = ptr(strings.ToUpper("0193b2c4-0000-7000-8000-00000000f1e1"))
		done.ObjectKey = ptr(orgA + "/export/2026/12/0193b2c4-0000-7000-8000-00000000f1e1/cpms-export.zip")
		done.Sha256 = ptr(strings.Repeat("0f", 32))
		done.SizeBytes = ptr(int64(1 << 33))
		done.Counts = map[string]int64{"tokens": 2, "cdrs": 0, "transactions": 1 << 40}
		done.CompletedAt = ptr(tenantDataT0.Add(2 * time.Minute))

		for name, change := range map[string]func(job *store.TenantDataJob){
			"not ended":               func(job *store.TenantDataJob) { job.Status = store.TenantDataJobRunning },
			"failed without an error": func(job *store.TenantDataJob) { job.Status = store.TenantDataJobFailed },
			"no time of the end":      func(job *store.TenantDataJob) { job.CompletedAt = nil },
			"a SHA-256 that is none":  func(job *store.TenantDataJob) { job.Sha256 = ptr("0f") },
			"a negative count":        func(job *store.TenantDataJob) { job.Counts = map[string]int64{"tokens": -1} },
		} {
			refused := done
			change(&refused)
			require.Error(t, s.FinishTenantDataJob(ctx, &refused), name)
		}
		assertSameTenantDataJob(t, claimed, getTenantDataJob(t, s, orgA, job.Id), "nothing was written")

		unknown := done
		unknown.Id = tenantDataUnknownJob
		assert.ErrorIs(t, s.FinishTenantDataJob(ctx, &unknown), store.ErrNotFound)
		assert.ErrorIs(t, s.HeartbeatTenantDataJob(ctx, tenantDataUnknownJob, 1, t0), store.ErrNotFound)
		assert.ErrorIs(t, s.HeartbeatTenantDataJob(ctx, "job-1", 1, t0), store.ErrNotFound)

		require.NoError(t, s.FinishTenantDataJob(ctx, &done))
		want := done
		want.FileId = ptr("0193b2c4-0000-7000-8000-00000000f1e1")
		want.CompletedAt = ptr(store.TenantDataTimestamp(tenantDataT0.Add(2 * time.Minute)))
		assertSameTenantDataJob(t, &want, getTenantDataJob(t, s, orgA, job.Id))

		// what has ended stays as it is
		again := done
		again.Status = store.TenantDataJobFailed
		again.Error = ptr("no")
		assert.ErrorIs(t, s.FinishTenantDataJob(ctx, &again), store.ErrInvalidState)
		assert.ErrorIs(t, s.HeartbeatTenantDataJob(ctx, job.Id, 1, t0.Add(time.Hour)), store.ErrInvalidState)
		assertSameTenantDataJob(t, &want, getTenantDataJob(t, s, orgA, job.Id))
		_, err := s.ClaimTenantDataJob(ctx, exportKind, t0.Add(24*time.Hour), tenantDataStale, tenantDataMaxAttempts)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("a job fails with its error and nothing else", func(t *testing.T) {
		s := newStore(t)
		job := createTenantDataJob(t, s, testExportJob(orgA, 0))
		claimed := claimTenantDataJob(t, s, t0)

		failed := *claimed
		failed.Status = store.TenantDataJobFailed
		failed.Error = ptr("the data of the tenant could not be read")
		failed.Counts = nil
		failed.CompletedAt = ptr(t0.Add(time.Minute))
		require.NoError(t, s.FinishTenantDataJob(ctx, &failed))

		want := failed
		want.Counts = map[string]int64{}
		got := getTenantDataJob(t, s, orgA, job.Id)
		assertSameTenantDataJob(t, &want, got)
		assert.Nil(t, got.FileId)
		assert.Nil(t, got.ObjectKey)
	})
}

// tenantDataFixture is what the tenant data tests store for one org. Every value of the org
// that could show up in an export holds its mark, and every value that must never leave
// the store is one of the secrets.
type tenantDataFixture struct {
	orgId   string
	mark    string // in the values of the org
	station string
	secrets []string
}

// secret returns a value of the org that must never be exported, and remembers it.
func (f *tenantDataFixture) secret(name string) string {
	value := "SECRET-" + name + "-" + f.mark
	f.secrets = append(f.secrets, value)
	return value
}

// seededTenantDatasets are the datasets that newTenantDataFixture stores rows for.
var seededTenantDatasets = []store.TenantDataset{
	"tenant", "tenant_hostnames", "locations", "evses", "connectors", "stations", "station_settings", "token_groups", "tokens",
	"tariffs", "tariff_versions", "transactions", "cdrs", "reservations", "charging_profiles", "local_auth_list",
	"local_auth_list_versions", "session_rules", "session_rule_events", "commands", "status_history",
	"device_model_variables", "device_model_report_requests", "variable_monitoring", "station_events", "display_messages",
	"trust_anchors",
	"files", "ocpi_tenant_parties", "ocpi_connections", "ocpi_authorizations", "ocpi_tokens", "ocpi_commands",
	"ocpi_reservations", "ocpi_sessions", "ocpi_cdrs", "ocpi_locations", "ocpi_parties", "ocpi_registrations",
}

// newTenantDataFixture stores data of every kind that the store API can write for the org,
// with a secret in every place that has one.
func newTenantDataFixture(t *testing.T, s store.Engine, pki *trustPKI, orgId, mark string, n int) *tenantDataFixture {
	t.Helper()
	ctx := context.Background()
	f := &tenantDataFixture{orgId: orgId, mark: mark, station: strings.ToLower(mark) + ".CP001"}
	lower := strings.ToLower(mark)

	tenant := minimalTenant(orgId, "tenant-"+lower, lower)
	tenant.Hostnames = []string{lower + ".ocpp.example.com"}
	tenant.ConfigVersion = 1
	tenant.Config = json.RawMessage(`{"version":1,"heartbeat_interval_s":300,"onboarding_password_sha256":"` + f.secret("ONBOARDING-HASH") + `"}`)
	tenant.EntitlementsVersion = 1
	tenant.Entitlements = json.RawMessage(`{"version":1,"limits":{"cpms.connectors.max":10}}`)
	require.NoError(t, s.PutTenant(ctx, tenant))

	require.NoError(t, s.SetChargeStationAuth(ctx, f.station, &store.ChargeStationAuth{
		SecurityProfile:             store.TLSWithBasicAuth,
		Base64SHA256Password:        f.secret("PASSWORD-HASH"),
		PendingBase64SHA256Password: f.secret("PENDING-PASSWORD-HASH"),
		OrgId:                       orgId,
	}))
	// the same certificate for every org
	require.NoError(t, s.SetCertificate(ctx, orgId, pki.root.Pem))
	require.NoError(t, s.UpdateChargeStationSettings(ctx, f.station, &store.ChargeStationSettings{
		ChargeStationId: f.station,
		Settings: map[string]*store.ChargeStationSetting{
			"AuthorizationKey":  {Value: f.secret("SETTING"), Status: store.ChargeStationSettingStatusPending},
			"HeartbeatInterval": {Value: "300" + mark, Status: store.ChargeStationSettingStatusAccepted},
		},
	}))

	location := testAssetLocation("Plaza " + mark)
	location.OrgId, location.PartyRef = orgId, "party-"+lower
	createAssetLocation(t, s, location)
	evse := testAssetEvse(location.Id, f.station, 1, 1)
	evse.OrgId = orgId
	createAssetEvse(t, s, evse)

	group := createTokenGroup(t, s, &store.TokenGroup{OrgId: orgId, Name: "Fleet " + mark})
	uid := mark + "UID0001"
	token := testToken(orgId, "TWK", uid)
	token.ContractId = "GBTWK" + mark + "0001"
	require.NoError(t, s.SetToken(ctx, token))
	require.NoError(t, s.SetTokenGroup(ctx, orgId, uid, &group.Id))

	tariff := testTariff("Standard " + mark)
	tariff.OrgId, tariff.PartyRef = orgId, "party-"+lower
	createTariff(t, s, tariff, testTariffVersion(2500))

	txId := "tx-" + lower + "-1"
	require.NoError(t, s.CreateTransaction(ctx, f.station, txId, uid, "ISO14443", nil, 0, false))
	cdr := testCdr(f.station, txId)
	cdr.OrgId = orgId
	cdr.Token.Uid, cdr.Token.ContractId = uid, token.ContractId
	createCdr(t, s, cdr)

	reservation := testReservation(f.station, 100+n)
	reservation.IdTag = uid
	require.NoError(t, s.CreateReservation(ctx, reservation))
	require.NoError(t, s.SetChargingProfile(ctx, testChargingProfile(f.station, 200+n)))
	require.NoError(t, s.UpdateLocalAuthList(ctx, f.station, 1, store.LocalAuthListUpdateTypeFull, []*store.LocalAuthListEntry{
		{IdTag: uid, IdTagInfo: &store.IdTagInfo{Status: store.IdTagStatusAccepted}},
	}))

	rule := createSessionRule(t, s, testEnergyRule(orgId, store.SessionRuleScopeToken, uid, `{"limit_kwh": 20, "anchor_day": 1, "time_zone": "Europe/Madrid"}`))
	event := testRuleEvent(rule.Id, f.secret("DEDUPE-KEY"), n)
	event.OrgId, event.StationKey, event.TokenUid = orgId, f.station, &uid
	recordRuleEvent(t, s, event)

	command := testCommand(9000+n, f.station, n)
	command.OrgId = orgId
	command.Action = "ChangeConfiguration"
	command.Payload = json.RawMessage(`{"key":"AuthorizationKey","value":"` + f.secret("COMMAND-VALUE") + `"}`)
	command.RedactPaths = []string{"value"}
	command.Jti = ptr(f.secret("COMMAND-JTI"))
	command.Actor = ptr("user:" + lower)
	// commands as an operator makes them: they name no paths to their secrets
	firmware := testCommand(9100+n, f.station, n+1)
	firmware.OrgId = orgId
	firmware.Action = "UpdateFirmware"
	firmware.Payload = json.RawMessage(`{"location":"ftp://fw:` + f.secret("FILE-SERVER-PASSWORD") + `@files.example.com/fw.bin","retrieveDate":"2026-03-01T10:00:00Z"}`)
	setting := testCommand(9200+n, f.station, n+2)
	setting.OrgId = orgId
	setting.Action = "ChangeConfiguration"
	setting.Payload = json.RawMessage(`{"key":"AuthorizationKey","value":"` + f.secret("OPERATOR-COMMAND-VALUE") + `"}`)
	createCommands(t, s, command, firmware, setting)

	require.NoError(t, s.AppendStatusHistory(ctx, &store.StatusHistoryEntry{
		OrgId: orgId, StationKey: f.station, ConnectorId: 1, Kind: store.StatusHistoryKindConnector,
		Status: "Available", Info: ptr("info " + mark), EffectiveAt: tenantDataT0,
	}))

	// the password of the charge station is WriteOnly: it is never stored, so never exported
	require.NoError(t, s.UpsertDeviceModelVariables(ctx, orgId, f.station, []*store.DeviceModelVariable{
		{
			DeviceModelKey: store.DeviceModelKey{ComponentName: "OCPPCommCtrlr", VariableName: "HeartbeatInterval"},
			Value:          ptr("300" + mark), Mutability: ptr("ReadWrite"), DataType: ptr("integer"),
			Source: store.DeviceModelSourceReport, ReportRequestId: ptr(n), UpdatedAt: tenantDataT0,
		},
		{
			DeviceModelKey: store.DeviceModelKey{ComponentName: "SecurityCtrlr", VariableName: "BasicAuthPassword"},
			Value:          ptr(f.secret("DEVICE-MODEL-PASSWORD")), Mutability: ptr(store.DeviceModelWriteOnly),
			Source: store.DeviceModelSourceReport, ReportRequestId: ptr(n), UpdatedAt: tenantDataT0,
		},
	}))
	require.NoError(t, s.PutDeviceModelReportRequest(ctx, &store.DeviceModelReportRequest{
		OrgId: orgId, StationKey: f.station, RequestId: n, Kind: store.DeviceModelReportBase,
		ReportBase: ptr(store.DeviceModelFullInventory), Status: store.DeviceModelReportComplete,
		RequestedAt: tenantDataT0, Frames: 1, LastSeqNo: ptr(0),
	}))

	require.NoError(t, s.UpsertReportedVariableMonitoring(ctx, f.station, []*store.VariableMonitoringConfig{{
		ChargeStationId: f.station, MonitorId: ptr(n), ComponentName: "EVSE", VariableName: "Power" + mark,
		MonitorType: store.MonitoringTypeUpperThreshold, Value: 22000, Severity: 2, Source: store.VariableMonitoringSourceReport,
	}}))
	require.NoError(t, s.AddChargeStationEvent(ctx, f.station, &store.ChargeStationEvent{
		ChargeStationId: f.station, Timestamp: tenantDataT0, EventType: "Alerting", Category: store.ChargeStationEventCategoryDevice,
		EventId: ptr(n), Trigger: ptr("Alerting"), NotificationType: ptr("CustomMonitor"), ActualValue: ptr("23000" + mark),
		Severity: ptr(2), EvseId: ptr(1), VariableMonitoringId: ptr(n), ComponentId: ptr("EVSE"), VariableId: ptr("Power" + mark),
	}))
	shown := displayMessage(f.station, n, "Welcome "+mark)
	shown.Display, shown.SyncStatus, shown.CommandId = json.RawMessage(`{"name":"Display"}`), store.DisplayMessagePending, ptr(displayCommand)
	require.NoError(t, s.SetDisplayMessage(ctx, shown))

	_, anchor := pki.newIntermediate(t, orgId, 1)
	anchor.KeyRef = ptr("vault-transit://transit/" + f.secret("KEY-REF") + "?version=1")
	require.NoError(t, s.AddTrustAnchor(ctx, anchor))

	file := testFile(orgId, store.FileKindLog)
	file.ObjectKey = orgId + "/log/2026/12/" + f.secret("OBJECT-KEY") + "/content.bin"
	file.FileName = "log-" + lower + ".bin"
	file.Jti = ptr(f.secret("FILE-JTI"))
	file.StationKey = &f.station
	createFile(t, s, file)
	credential := testFileCredential(file, store.FileCredentialUpload, nil)
	credential.Username = "u" + lower + "00000001"
	credential.SecretHash = ptr(strings.Repeat(fmt.Sprintf("c0ffee%02d", n), 8))
	f.secrets = append(f.secrets, *credential.SecretHash, credential.Username)
	createFileCredential(t, s, credential)

	// the multi-party OCPI data: a party, a connection with its tokens, its sync state, a
	// party of a hub, a push and the location in the index. The tokens are exported as
	// hex (PostgreSQL) or base64 (in-memory) when they are exported at all
	partyRef := "party-" + lower
	require.NoError(t, s.SyncOcpiTenantParties(ctx, orgId, []*store.OcpiTenantParty{{
		Id: partyRef, CountryCode: "GB", PartyId: fmt.Sprintf("C%02d", n),
		BusinessDetails: store.OcpiBusinessDetails{Name: "Charging " + mark}, Status: store.OcpiTenantPartyStatusActive,
	}}))
	inboundHash := sha256.Sum256([]byte(f.secret("OCPI-INBOUND-TOKEN")))
	previousHash := sha256.Sum256([]byte(f.secret("OCPI-PREVIOUS-INBOUND-TOKEN")))
	ciphertext := []byte(f.secret("OCPI-OUTBOUND-TOKEN"))
	for _, b := range [][]byte{inboundHash[:], previousHash[:], ciphertext} {
		f.secrets = append(f.secrets, hex.EncodeToString(b), base64.StdEncoding.EncodeToString(b))
	}
	connectionId := fmt.Sprintf("0c0c0c0c-0000-4000-8000-%012d", n)
	require.NoError(t, s.CreateOcpiConnection(ctx, &store.OcpiConnection{
		Id: connectionId, OrgId: orgId, PartyRef: partyRef, Name: "Roaming " + mark, Kind: store.OcpiConnectionKindDirect,
		Purpose: store.OcpiConnectionPurposeRoaming, Status: store.OcpiConnectionStatusConnected,
		InitiatedBy: store.OcpiConnectionInitiatorUs, Version: "2.2.1",
		PeerVersionsUrl:          "https://" + lower + ".emsp.example.com/ocpi/versions",
		PeerRoles:                []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "NL", PartyId: fmt.Sprintf("E%02d", n)}},
		InboundTokenHash:         inboundHash[:],
		PreviousInboundTokenHash: previousHash[:],
		OutboundToken:            &store.SealedSecret{KeyId: f.secret("OCPI-KEY"), Ciphertext: ciphertext},
	}))
	_, err := s.RecordOcpiModuleSync(ctx, connectionId, "locations", store.OcpiSyncPush, tenantDataT0, nil)
	require.NoError(t, err)
	require.True(t, setOcpiHubParty(t, s, &store.OcpiHubParty{ConnectionId: connectionId, CountryCode: "NL",
		PartyId: fmt.Sprintf("H%02d", n), Role: "EMSP", Status: "CONNECTED", LastUpdated: tenantDataT0}))
	require.NoError(t, s.EnqueueOcpiPush(ctx, &store.OcpiPushItem{ConnectionId: connectionId, Module: "locations",
		ObjectKey: location.Id, Operation: store.OcpiPushPut}))
	require.NoError(t, s.TouchOcpiLocation(ctx, &store.OcpiLocationIndexEntry{LocationId: location.Id, OrgId: orgId,
		PartyRef: partyRef, Publish: true, LastUpdated: tenantDataT0}))
	// a session of a roaming token, the authorization by its eMSP and its CDR
	ocpiToken := []byte(`{"uid":"` + uid + `","contract_id":"` + token.ContractId + `","visual_number":"` + mark + `"}`)
	authorization := &store.OcpiAuthorization{Id: fmt.Sprintf("0a0a0a0a-0000-4000-8000-%012d", n), OrgId: orgId,
		PartyRef: partyRef, ConnectionId: connectionId, AuthMethod: store.OcpiAuthMethodWhitelist, Token: ocpiToken,
		TokenUid: uid, EmspCountryCode: "NL", EmspPartyId: fmt.Sprintf("E%02d", n), StationKey: f.station,
		LocationId: "LOC-" + mark, ExpiresAt: tenantDataT0.Add(time.Hour)}
	require.NoError(t, s.CreateOcpiAuthorization(ctx, authorization))
	_, err = s.UpsertOcpiToken(ctx, &store.OcpiToken{OrgId: orgId, PartyRef: partyRef, ConnectionId: connectionId,
		CountryCode: "NL", PartyId: fmt.Sprintf("E%02d", n), Uid: uid, Type: "RFID", ContractId: token.ContractId,
		VisualNumber: &mark, Issuer: "Issuer " + mark, Valid: true, Whitelist: "ALLOWED",
		EnergyContract: []byte(`{"supplier_name":"Supplier ` + mark + `"}`), LastUpdated: tenantDataT0})
	require.NoError(t, err)
	ocppReservationId := store.MinOcppReservationId + n
	require.NoError(t, s.CreateOcpiCommand(ctx, &store.OcpiCommand{Id: fmt.Sprintf("0c0c0c0c-0000-4000-8000-%012d", n), OrgId: orgId,
		PartyRef: partyRef, ConnectionId: connectionId, EmspCountryCode: "NL", EmspPartyId: fmt.Sprintf("E%02d", n),
		Command: "RESERVE_NOW", ResponseUrl: "https://emsp.example.com/" + f.secret("OCPI-RESPONSE-URL"), StationKey: f.station,
		OcppReservationId: &ocppReservationId, DeadlineAt: tenantDataT0}))
	require.NoError(t, s.SaveOcpiReservation(ctx, &store.OcpiReservation{OrgId: orgId, PartyRef: partyRef, ConnectionId: connectionId,
		EmspCountryCode: "NL", EmspPartyId: fmt.Sprintf("E%02d", n), ReservationId: "RES-" + mark, OcppReservationId: ocppReservationId,
		StationKey: f.station, ExpiryDate: tenantDataT0.Add(time.Hour)}))
	ocpiSession := &store.OcpiSessionRecord{Id: fmt.Sprintf("0d0d0d0d-0000-4000-8000-%012d", n), OrgId: orgId,
		PartyRef: partyRef, ConnectionId: connectionId, EmspCountryCode: "NL", EmspPartyId: fmt.Sprintf("E%02d", n),
		StationKey: f.station, TransactionId: txId, AuthorizationId: &authorization.Id, Status: store.OcpiSessionStatusCompleted,
		Data: []byte(`{"location_id":"LOC-` + mark + `","cdr_token":` + string(ocpiToken) + `}`), LastUpdated: tenantDataT0}
	require.NoError(t, s.UpsertOcpiSession(ctx, ocpiSession))
	require.NoError(t, s.CreateOcpiCdr(ctx, &store.OcpiCdrRecord{Id: cdr.Id, OrgId: orgId, PartyRef: partyRef,
		ConnectionId: connectionId, EmspCountryCode: "NL", EmspPartyId: fmt.Sprintf("E%02d", n), SessionId: &ocpiSession.Id,
		Data: []byte(`{"id":"` + cdr.OcpiId + `","cdr_token":` + string(ocpiToken) + `}`), LastUpdated: tenantDataT0}))

	require.NoError(t, s.SetLocation(ctx, testLocation("loc-"+lower, orgId, "Legacy "+mark)))
	require.NoError(t, s.SetPartyDetails(ctx, &store.OcpiParty{
		CountryCode: "GB", PartyId: fmt.Sprintf("P%02d", n), Role: "EMSP", Url: "https://" + lower + ".emsp.example.com/ocpi",
		Token: f.secret("OCPI-PARTY-TOKEN"), OrgId: orgId,
	}))
	require.NoError(t, s.SetRegistrationDetails(ctx, f.secret("OCPI-REGISTRATION-TOKEN"),
		&store.OcpiRegistration{Status: store.OcpiRegistrationStatusPending, OrgId: orgId}))
	return f
}

// exportedTenantDataset is what a store exported of one dataset of one org.
type exportedTenantDataset struct {
	rows []json.RawMessage
	text string
}

func exportTenantDataset(t *testing.T, s store.Engine, orgId string, dataset store.TenantDataset) exportedTenantDataset {
	t.Helper()
	var out exportedTenantDataset
	var text bytes.Buffer
	count, err := s.ExportTenantDataset(context.Background(), orgId, dataset, func(row json.RawMessage) error {
		// the store may use the bytes of a row again after the call
		out.rows = append(out.rows, slices.Clone(row))
		text.Write(row)
		text.WriteByte('\n')
		return nil
	})
	require.NoError(t, err, string(dataset))
	require.Equal(t, int64(len(out.rows)), count, string(dataset))
	out.text = text.String()
	return out
}

// tenantDataRowColumns returns the names of the members of a row in their order.
func tenantDataRowColumns(t *testing.T, row json.RawMessage) []string {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(row))
	start, err := decoder.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('{'), start, "a row is a JSON object")
	var names []string
	for decoder.More() {
		name, err := decoder.Token()
		require.NoError(t, err)
		names = append(names, name.(string))
		var value json.RawMessage
		require.NoError(t, decoder.Decode(&value))
	}
	return names
}

func tenantDatasetColumns(spec *store.TenantDatasetSpec) []string {
	names := make([]string, len(spec.Columns))
	for i, c := range spec.Columns {
		names[i] = c.Name
	}
	return names
}

// TestTenantDataStore is the contract of store.TenantDataStore for the backends that can
// export the data of a tenant.
func TestTenantDataStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("every dataset holds the rows of the org and nothing of another org or of the secrets", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		a := newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)
		b := newTenantDataFixture(t, s, pki, orgB, "MARKB", 2)
		secrets := append(slices.Clone(a.secrets), b.secrets...)
		secrets = append(secrets, "vault-transit://")

		for _, pair := range []struct{ own, other *tenantDataFixture }{{a, b}, {b, a}} {
			for i := range store.TenantDatasets {
				spec := &store.TenantDatasets[i]
				exported := exportTenantDataset(t, s, strings.ToUpper(pair.own.orgId), spec.Name)
				name := string(spec.Name) + " of " + pair.own.mark

				if slices.Contains(seededTenantDatasets, spec.Name) {
					assert.NotEmpty(t, exported.rows, name)
				}
				for _, row := range exported.rows {
					assert.Equal(t, tenantDatasetColumns(spec), tenantDataRowColumns(t, row), name)
					assert.NotContains(t, string(row), "\n", name)
				}
				assert.NotContains(t, exported.text, pair.other.mark, name)
				assert.NotContains(t, exported.text, strings.ToLower(pair.other.mark), name)
				assert.NotContains(t, exported.text, pair.other.orgId, name)
				for _, secret := range secrets {
					assert.NotContains(t, exported.text, secret, name)
				}
			}
		}

		// what is exported is what was stored
		tokens := exportTenantDataset(t, s, orgA, "tokens")
		require.Len(t, tokens.rows, 1)
		var token struct {
			OrgId      string `json:"org_id"`
			Uid        string `json:"uid"`
			ContractId string `json:"contract_id"`
			Valid      bool   `json:"valid"`
		}
		require.NoError(t, json.Unmarshal(tokens.rows[0], &token))
		assert.Equal(t, orgA, token.OrgId)
		assert.Equal(t, "MARKAUID0001", token.Uid, "the store does not mask: the caller knows whether to")
		assert.Equal(t, "GBTWKMARKA0001", token.ContractId)
		assert.True(t, token.Valid)

		// the secrets are gone, the rest of their rows is there
		tenant := exportTenantDataset(t, s, orgA, "tenant")
		require.Len(t, tenant.rows, 1)
		var tenantRow struct {
			Slug   string         `json:"slug"`
			Config map[string]any `json:"config"`
		}
		require.NoError(t, json.Unmarshal(tenant.rows[0], &tenantRow))
		assert.Equal(t, "tenant-marka", tenantRow.Slug)
		assert.Equal(t, map[string]any{"version": float64(1), "heartbeat_interval_s": float64(300)}, tenantRow.Config)

		settings := exportTenantDataset(t, s, orgA, "station_settings")
		require.Len(t, settings.rows, 1)
		assert.Contains(t, settings.text, "AuthorizationKey")
		assert.Contains(t, settings.text, store.TenantDataRedactedValue)
		assert.Contains(t, settings.text, "300MARKA", "a setting that is no secret is exported as it is")

		commands := exportTenantDataset(t, s, orgA, "commands")
		require.Len(t, commands.rows, 3)
		payloads := map[string]map[string]string{}
		for _, row := range commands.rows {
			var command struct {
				Action  string            `json:"action"`
				Payload map[string]string `json:"payload"`
			}
			require.NoError(t, json.Unmarshal(row, &command))
			if command.Action == "ChangeConfiguration" {
				// with the paths to its secret and without: the value is replaced in both
				assert.Equal(t, map[string]string{"key": "AuthorizationKey", "value": store.TenantDataRedactedValue}, command.Payload)
			}
			payloads[command.Action] = command.Payload
		}
		assert.Contains(t, payloads, "ChangeConfiguration")
		assert.Equal(t, map[string]string{"location": store.TenantDataRedactedValue, "retrieveDate": "2026-03-01T10:00:00Z"}, payloads["UpdateFirmware"])

		stations := exportTenantDataset(t, s, orgB, "stations")
		require.Len(t, stations.rows, 1)
		assert.Contains(t, stations.text, `"charge_station_id":"markb.CP001"`)
	})

	t.Run("an org without data exports nothing", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)

		for i := range store.TenantDatasets {
			exported := exportTenantDataset(t, s, tenantOrgUnknown, store.TenantDatasets[i].Name)
			assert.Empty(t, exported.rows, string(store.TenantDatasets[i].Name))
		}
	})

	t.Run("what is no dataset and no org is refused", func(t *testing.T) {
		s := newStore(t)
		emit := func(json.RawMessage) error { return nil }

		_, err := s.ExportTenantDataset(ctx, orgA, "no_such_dataset", emit)
		require.Error(t, err)
		_, err = s.ExportTenantDataset(ctx, orgA, "tenants; DROP TABLE tenants", emit)
		require.Error(t, err)
		_, err = s.ExportTenantDataset(ctx, "tenant-a", "tenant", emit)
		require.Error(t, err)
		_, err = s.ExportTenantDataset(ctx, "", "tenant", emit)
		require.Error(t, err)
		_, err = s.ExportTenantDataset(ctx, orgA, "tenant", nil)
		require.Error(t, err)
	})

	t.Run("the rows come in the order of the dataset, and the export ends when a row is not taken", func(t *testing.T) {
		s := newStore(t)
		for i, uid := range []string{"UID-C", "UID-A", "UID-B"} {
			token := testToken(orgA, "TWK", uid)
			token.ContractId = fmt.Sprintf("GBTWK%09dV", i)
			require.NoError(t, s.SetToken(ctx, token))
		}

		tokens := exportTenantDataset(t, s, orgA, "tokens")
		require.Len(t, tokens.rows, 3)
		uids := make([]string, len(tokens.rows))
		for i, row := range tokens.rows {
			var token struct {
				Uid string `json:"uid"`
			}
			require.NoError(t, json.Unmarshal(row, &token))
			uids[i] = token.Uid
		}
		assert.Equal(t, []string{"UID-C", "UID-A", "UID-B"}, uids, "by the id that the store gave them: in the order in which they were stored")

		notTaken := errors.New("the writer is gone")
		emitted := 0
		count, err := s.ExportTenantDataset(ctx, orgA, "tokens", func(json.RawMessage) error {
			emitted++
			if emitted == 2 {
				return notTaken
			}
			return nil
		})
		assert.ErrorIs(t, err, notTaken)
		assert.Equal(t, 2, emitted, "no row after the one that was not taken")
		assert.Equal(t, int64(1), count)

		// a context that has ended ends the export
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err = s.ExportTenantDataset(cancelled, orgA, "tokens", func(json.RawMessage) error { return nil })
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("a session stays with the org that owned it when its charge station moves", func(t *testing.T) {
		s := newStore(t)
		newTransferFixture(t, s)
		require.NoError(t, s.UpdateTransaction(ctx, assetStationA, "tx-1", []store.MeterValue{{
			Timestamp:     "2026-12-12T09:00:00Z",
			SampledValues: []store.SampledValue{{Value: 1200}},
		}}))
		require.NoError(t, s.UpdateChargeStationSettings(ctx, assetStationA, &store.ChargeStationSettings{
			ChargeStationId: assetStationA,
			Settings:        map[string]*store.ChargeStationSetting{"HeartbeatInterval": {Value: "300", Status: store.ChargeStationSettingStatusAccepted}},
		}))

		rowsOf := func(orgId string, dataset store.TenantDataset) string {
			return exportTenantDataset(t, s, orgId, dataset).text
		}
		assert.Contains(t, rowsOf(orgA, "transactions"), `"id":"tx-1"`)
		assert.Contains(t, rowsOf(orgA, "stations"), assetStationA)
		assert.Contains(t, rowsOf(orgA, "station_settings"), assetStationA)
		assert.Contains(t, rowsOf(orgA, "transaction_meter_values"), `"transaction_id":"tx-1"`)

		_, err := s.TransferChargeStation(ctx, store.TransferParams{
			StationKey: assetStationA, FromOrgId: orgA, ToOrgId: orgB, MoveLocation: true, TargetPartyRef: ptr(assetPartyB),
		})
		require.NoError(t, err)

		// the session and its meter values: still of the org that had the station then
		assert.Contains(t, rowsOf(orgA, "transactions"), `"id":"tx-1"`)
		assert.Empty(t, rowsOf(orgB, "transactions"))
		assert.Contains(t, rowsOf(orgA, "transaction_meter_values"), `"transaction_id":"tx-1"`)
		assert.Empty(t, rowsOf(orgB, "transaction_meter_values"))

		// the charge station and what is kept by its id: of the org that has it now
		assert.NotContains(t, rowsOf(orgA, "stations"), assetStationA)
		assert.Contains(t, rowsOf(orgA, "stations"), assetStationB)
		assert.Contains(t, rowsOf(orgB, "stations"), assetStationA)
		assert.Empty(t, rowsOf(orgA, "station_settings"))
		assert.Contains(t, rowsOf(orgB, "station_settings"), assetStationA)
		assert.Contains(t, rowsOf(orgB, "evses"), assetStationA)
		assert.NotContains(t, rowsOf(orgA, "evses"), assetStationA)
	})
}
