// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// archivedSets is what a store gave of the sets of the legal archive of one org, each row
// decoded.
type archivedSets struct {
	rows   map[store.TenantArchiveSet][]map[string]any
	raw    map[store.TenantArchiveSet][]json.RawMessage
	counts map[store.TenantArchiveSet]int64
}

// text returns the rows of the set as the lines of its file.
func (a *archivedSets) text(set store.TenantArchiveSet) string {
	var text strings.Builder
	for _, row := range a.raw[set] {
		text.Write(row)
		text.WriteByte('\n')
	}
	return text.String()
}

// values returns the values of the column of the rows of the set, in the order of the rows.
func (a *archivedSets) values(set store.TenantArchiveSet, column string) []any {
	values := make([]any, 0, len(a.rows[set]))
	for _, row := range a.rows[set] {
		values = append(values, row[column])
	}
	return values
}

// sessions returns the transactions of the archive as "charge station/transaction id".
func (a *archivedSets) sessions() []string {
	sessions := make([]string, 0, len(a.rows[store.TenantArchiveSessions]))
	for _, row := range a.rows[store.TenantArchiveSessions] {
		sessions = append(sessions, row["charge_station_id"].(string)+"/"+row["id"].(string))
	}
	return sessions
}

// tariffVersions returns the tariff versions of the archive as "tariff id/version".
func (a *archivedSets) tariffVersions() []string {
	versions := make([]string, 0, len(a.rows[store.TenantArchiveTariffVersions]))
	for _, row := range a.rows[store.TenantArchiveTariffVersions] {
		versions = append(versions, row["tariff_id"].(string)+"/"+row["version"].(json.Number).String())
	}
	return versions
}

// readArchiveSets reads every set from the snapshot, in the order of store.TenantArchiveSets.
func readArchiveSets(t *testing.T, snapshot store.TenantArchiveSnapshot) *archivedSets {
	t.Helper()
	out := &archivedSets{
		rows:   map[store.TenantArchiveSet][]map[string]any{},
		raw:    map[store.TenantArchiveSet][]json.RawMessage{},
		counts: map[store.TenantArchiveSet]int64{},
	}
	for i := range store.TenantArchiveSets {
		set := &store.TenantArchiveSets[i]
		count, err := snapshot.ReadSet(context.Background(), set.Name, func(row json.RawMessage) error {
			// the store may use the bytes of a row again after the call
			line := slices.Clone(row)
			assert.NotContains(t, string(line), "\n", "a row is one line")
			assert.Equal(t, set.Columns, tenantDataRowColumns(t, line), "the set %s has exactly its columns, in their order", set.Name)
			decoder := json.NewDecoder(strings.NewReader(string(line)))
			decoder.UseNumber()
			var values map[string]any
			if err := decoder.Decode(&values); err != nil {
				return err
			}
			out.raw[set.Name] = append(out.raw[set.Name], line)
			out.rows[set.Name] = append(out.rows[set.Name], values)
			return nil
		})
		require.NoError(t, err, string(set.Name))
		require.Equal(t, int64(len(out.rows[set.Name])), count, "the store counts the rows of %s", set.Name)
		out.counts[set.Name] = count
	}
	return out
}

func readTenantArchive(t *testing.T, s store.Engine, orgId string) *archivedSets {
	t.Helper()
	var out *archivedSets
	require.NoError(t, s.ReadTenantArchive(context.Background(), orgId, func(snapshot store.TenantArchiveSnapshot) error {
		out = readArchiveSets(t, snapshot)
		return nil
	}))
	return out
}

// archiveCdr stores a debit CDR of the org for the transaction and returns it.
func archiveCdr(t *testing.T, s store.Engine, orgId, stationKey, transactionId string, tariffId *string, tariffVersion *int) *store.Cdr {
	t.Helper()
	cdr := testCdr(stationKey, transactionId)
	cdr.OrgId = orgId
	cdr.TariffId, cdr.TariffVersion = tariffId, tariffVersion
	return createCdr(t, s, cdr)
}

func archiveTransaction(t *testing.T, s store.Engine, stationKey, transactionId, tokenUid string) {
	t.Helper()
	require.NoError(t, s.CreateTransaction(context.Background(), stationKey, transactionId, tokenUid, "ISO14443", nil, 0, false))
}

func sortedStrings(values ...string) []string {
	slices.Sort(values)
	return values
}

// TestTenantArchiveStore is the contract of store.TenantArchiveStore for the backends that
// can read the legal archive of a tenant. newStore returns an empty store.
func TestTenantArchiveStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	const (
		stationOfA = "arca.CP001"
		stationOfB = "arcb.CP001"
	)

	t.Run("the sets hold the CDRs of the org with the sessions and the tariff versions that they name, and nothing of another org", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, stationOfA, orgA)
		registerStation(t, s, stationOfB, orgB)

		// org A: a tariff with three versions, of which the CDRs name two, and a tariff
		// that no CDR names
		tariffA := testTariff("Standard A")
		createTariff(t, s, tariffA, testTariffVersion(2500))
		require.NoError(t, s.AddTariffVersion(ctx, tariffA.Id, 1, testTariffVersion(2600)))
		require.NoError(t, s.AddTariffVersion(ctx, tariffA.Id, 2, testTariffVersion(2700)))
		unused := testTariff("Unused A")
		unused.OcpiId = "UNUSED-A"
		createTariff(t, s, unused, testTariffVersion(9900))
		// org B: its own tariff, session and CDR
		tariffB := testTariff("Standard B")
		tariffB.OrgId, tariffB.PartyRef = orgB, "party-b"
		createTariff(t, s, tariffB, testTariffVersion(1100))

		archiveTransaction(t, s, stationOfA, "tx-a-1", "UIDA0001")
		archiveTransaction(t, s, stationOfA, "tx-a-2", "UIDA0002")
		archiveTransaction(t, s, stationOfA, "tx-a-none", "UIDA0003") // a session without a CDR
		archiveTransaction(t, s, stationOfB, "tx-b-1", "UIDB0001")
		archiveTransaction(t, s, stationOfB, "tx-b-2", "UIDB0002")

		first := archiveCdr(t, s, orgA, stationOfA, "tx-a-1", &tariffA.Id, ptr(1))
		// a correction: the CDR that it takes back, the credit CDR and the new debit CDR
		// are three CDRs of the org
		credit, next := correctionOf(first)
		credit.TariffId, credit.TariffVersion = &tariffA.Id, ptr(1)
		next.TariffId, next.TariffVersion = &tariffA.Id, ptr(2)
		require.NoError(t, s.CreateCdrCorrection(ctx, credit, next))
		// a CDR that names no tariff: it was rated with a price of its own
		second := archiveCdr(t, s, orgA, stationOfA, "tx-a-2", nil, nil)
		ofB := archiveCdr(t, s, orgB, stationOfB, "tx-b-1", &tariffB.Id, ptr(1))
		// a CDR of org A that names a session and a tariff of org B: whatever a row of the
		// org refers to, the archive of the org never holds a row of another org
		stray := archiveCdr(t, s, orgA, stationOfB, "tx-b-2", &tariffB.Id, ptr(1))

		a := readTenantArchive(t, s, orgA)
		assert.Equal(t, []any{"DEBIT", "CREDIT", "DEBIT", "DEBIT", "DEBIT"}, func() []any {
			// in the order in which they were made, to read the list
			byId := map[string]any{}
			for _, row := range a.rows[store.TenantArchiveCdrs] {
				byId[row["id"].(string)] = row["financial_type"]
			}
			return []any{byId[first.Id], byId[credit.Id], byId[next.Id], byId[second.Id], byId[stray.Id]}
		}(), "the CDR that a correction takes back, the credit CDR and the new CDR are all there")
		ids := sortedStrings(first.Id, credit.Id, next.Id, second.Id, stray.Id)
		assert.Equal(t, []any{ids[0], ids[1], ids[2], ids[3], ids[4]}, a.values(store.TenantArchiveCdrs, "id"), "every CDR of the org, by id")
		assert.EqualValues(t, 5, a.counts[store.TenantArchiveCdrs])
		for _, org := range a.values(store.TenantArchiveCdrs, "org_id") {
			assert.Equal(t, orgA, org)
		}
		assert.Equal(t, []string{stationOfA + "/tx-a-1", stationOfA + "/tx-a-2"}, a.sessions(),
			"the sessions that the CDRs of the org name: not the one without a CDR, not the one of another org")
		assert.Equal(t, []string{tariffA.Id + "/1", tariffA.Id + "/2"}, a.tariffVersions(),
			"the versions that the CDRs of the org name: not version 3, not the unused tariff, not the tariff of another org")
		for _, set := range []store.TenantArchiveSet{store.TenantArchiveSessions, store.TenantArchiveTariffVersions} {
			for _, other := range []string{orgB, stationOfB, tariffB.Id, "UIDB000", "tx-b-"} {
				assert.NotContains(t, a.text(set), other, "the set %s of org A holds nothing of org B", set)
			}
		}
		// the token of a session is in the archive as it is stored: nothing is masked
		assert.Equal(t, []any{"UIDA0001", "UIDA0002"}, a.values(store.TenantArchiveSessions, "token_uid"))
		assert.Equal(t, []any{"04A1B2C3", "04A1B2C3", "04A1B2C3", "04A1B2C3", "04A1B2C3"}, a.values(store.TenantArchiveCdrs, "token_uid"))

		b := readTenantArchive(t, s, orgB)
		assert.Equal(t, []any{ofB.Id}, b.values(store.TenantArchiveCdrs, "id"))
		assert.Equal(t, []string{stationOfB + "/tx-b-1"}, b.sessions(), "not the session that only a CDR of another org names")
		assert.Equal(t, []string{tariffB.Id + "/1"}, b.tariffVersions())
		for i := range store.TenantArchiveSets {
			set := store.TenantArchiveSets[i].Name
			for _, other := range []string{orgA, stationOfA, tariffA.Id, "UIDA000", "tx-a-", stray.Id} {
				assert.NotContains(t, b.text(set), other, "the set %s of org B holds nothing of org A", set)
			}
		}

		// an org that has nothing has empty sets
		c := readTenantArchive(t, s, orgC)
		for i := range store.TenantArchiveSets {
			assert.Empty(t, c.rows[store.TenantArchiveSets[i].Name])
			assert.Zero(t, c.counts[store.TenantArchiveSets[i].Name])
		}
	})

	t.Run("an org without CDRs has an empty archive, whatever sessions and tariffs it has", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, stationOfA, orgA)
		createTariff(t, s, testTariff("Standard A"), testTariffVersion(2500))
		archiveTransaction(t, s, stationOfA, "tx-a-1", "UIDA0001")

		a := readTenantArchive(t, s, orgA)
		for i := range store.TenantArchiveSets {
			assert.Empty(t, a.rows[store.TenantArchiveSets[i].Name], string(store.TenantArchiveSets[i].Name))
		}
	})

	t.Run("a CDR stays in the archive of its org when the charge station belongs to another org now", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, stationOfA, orgA)
		archiveTransaction(t, s, stationOfA, "tx-before", "UIDA0001")
		before := archiveCdr(t, s, orgA, stationOfA, "tx-before", nil, nil)

		_, err := s.TransferChargeStation(ctx, store.TransferParams{StationKey: stationOfA, FromOrgId: orgA, ToOrgId: orgB})
		require.NoError(t, err)
		archiveTransaction(t, s, stationOfA, "tx-after", "UIDB0001")
		after := archiveCdr(t, s, orgB, stationOfA, "tx-after", nil, nil)

		a := readTenantArchive(t, s, orgA)
		assert.Equal(t, []any{before.Id}, a.values(store.TenantArchiveCdrs, "id"))
		assert.Equal(t, []string{stationOfA + "/tx-before"}, a.sessions(), "the session stays with the org that it was made for")
		assert.Equal(t, []any{orgA}, a.values(store.TenantArchiveSessions, "org_id"))

		b := readTenantArchive(t, s, orgB)
		assert.Equal(t, []any{after.Id}, b.values(store.TenantArchiveCdrs, "id"))
		assert.Equal(t, []string{stationOfA + "/tx-after"}, b.sessions())
	})

	t.Run("the session of a CDR is archived when the session was made before the charge station had an org", func(t *testing.T) {
		s := newStore(t)
		// the charge station is not registered yet: the transaction belongs to no org
		archiveTransaction(t, s, stationOfA, "tx-early", "UIDA0001")
		registerStation(t, s, stationOfA, orgA)
		early := archiveCdr(t, s, orgA, stationOfA, "tx-early", nil, nil)

		a := readTenantArchive(t, s, orgA)
		assert.Equal(t, []any{early.Id}, a.values(store.TenantArchiveCdrs, "id"))
		assert.Equal(t, []string{stationOfA + "/tx-early"}, a.sessions())

		b := readTenantArchive(t, s, orgB)
		assert.Empty(t, b.sessions(), "a session of no org is in the archive of the org whose CDR names it, and in no other")
	})

	t.Run("all sets show one moment: what is written while the archive is read is not in it", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, stationOfA, orgA)
		tariff := testTariff("Standard A")
		createTariff(t, s, tariff, testTariffVersion(2500))
		archiveTransaction(t, s, stationOfA, "tx-a-1", "UIDA0001")
		first := archiveCdr(t, s, orgA, stationOfA, "tx-a-1", &tariff.Id, ptr(1))

		var kept store.TenantArchiveSnapshot
		require.NoError(t, s.ReadTenantArchive(ctx, orgA, func(snapshot store.TenantArchiveSnapshot) error {
			kept = snapshot
			var cdrs []string
			count, err := snapshot.ReadSet(ctx, store.TenantArchiveCdrs, func(row json.RawMessage) error {
				cdrs = append(cdrs, string(row))
				return nil
			})
			require.NoError(t, err)
			require.EqualValues(t, 1, count)

			// while the archive is read the tenant goes on: a session ends, a CDR is made
			// for it, a tariff gets a version
			archiveTransaction(t, s, stationOfA, "tx-a-2", "UIDA0002")
			require.NoError(t, s.AddTariffVersion(ctx, tariff.Id, 1, testTariffVersion(2600)))
			archiveCdr(t, s, orgA, stationOfA, "tx-a-2", &tariff.Id, ptr(2))

			sets := readArchiveSets(t, snapshot)
			assert.Equal(t, []any{first.Id}, sets.values(store.TenantArchiveCdrs, "id"), "the CDRs are the same when they are read again")
			assert.Equal(t, []string{stationOfA + "/tx-a-1"}, sets.sessions(), "the sessions are those of the CDRs of the snapshot")
			assert.Equal(t, []string{tariff.Id + "/1"}, sets.tariffVersions())
			return nil
		}))

		// a new snapshot has them
		after := readTenantArchive(t, s, orgA)
		assert.EqualValues(t, 2, after.counts[store.TenantArchiveCdrs])
		assert.Equal(t, []string{stationOfA + "/tx-a-1", stationOfA + "/tx-a-2"}, after.sessions())
		assert.Equal(t, []string{tariff.Id + "/1", tariff.Id + "/2"}, after.tariffVersions())

		// the snapshot is gone when the read that it was made for returned
		_, err := kept.ReadSet(ctx, store.TenantArchiveCdrs, func(json.RawMessage) error { return nil })
		require.Error(t, err)
	})

	t.Run("an error ends the read and is returned", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, stationOfA, orgA)
		for _, tx := range []string{"tx-a-1", "tx-a-2", "tx-a-3"} {
			archiveTransaction(t, s, stationOfA, tx, "UIDA0001")
			archiveCdr(t, s, orgA, stationOfA, tx, nil, nil)
		}
		stop := errors.New("the object store went away")

		// an error of emit
		err := s.ReadTenantArchive(ctx, orgA, func(snapshot store.TenantArchiveSnapshot) error {
			calls := 0
			count, err := snapshot.ReadSet(ctx, store.TenantArchiveCdrs, func(json.RawMessage) error {
				calls++
				if calls == 2 {
					return stop
				}
				return nil
			})
			assert.Equal(t, 2, calls, "no row after the one that failed")
			assert.EqualValues(t, 1, count, "the rows that were taken")
			require.ErrorIs(t, err, stop)

			// the snapshot can still be read
			count, err = snapshot.ReadSet(ctx, store.TenantArchiveSessions, func(json.RawMessage) error { return nil })
			require.NoError(t, err)
			assert.EqualValues(t, 3, count)
			return err
		})
		require.NoError(t, err)

		// an error of read
		require.ErrorIs(t, s.ReadTenantArchive(ctx, orgA, func(store.TenantArchiveSnapshot) error { return stop }), stop)

		// a set that does not exist, and nothing that takes the rows
		require.NoError(t, s.ReadTenantArchive(ctx, orgA, func(snapshot store.TenantArchiveSnapshot) error {
			_, err := snapshot.ReadSet(ctx, "tokens", func(json.RawMessage) error { return nil })
			require.Error(t, err, "only the sets of the archive can be read")
			_, err = snapshot.ReadSet(ctx, store.TenantArchiveCdrs, nil)
			require.Error(t, err)
			return nil
		}))

		// a context that is cancelled
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		// a store may notice before or after it made the snapshot
		err = s.ReadTenantArchive(cancelled, orgA, func(snapshot store.TenantArchiveSnapshot) error {
			_, err := snapshot.ReadSet(cancelled, store.TenantArchiveCdrs, func(json.RawMessage) error { return nil })
			return err
		})
		require.Error(t, err)

		// an org id that is none, and nothing that reads
		require.Error(t, s.ReadTenantArchive(ctx, "not-an-org", func(store.TenantArchiveSnapshot) error { return nil }))
		require.Error(t, s.ReadTenantArchive(ctx, orgA, nil))
	})
}
