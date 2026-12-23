// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

func ocpiCommandId(n int) string {
	return fmt.Sprintf("0193b2c4-0000-7000-8000-00000000f%03d", n)
}

func newOcpiCommand(n int, command string, deadline time.Time) *store.OcpiCommand {
	return &store.OcpiCommand{
		Id: ocpiCommandId(n), OrgId: ocpiOrg, PartyRef: "party-a", ConnectionId: ocpiConnectionId(1),
		EmspCountryCode: "NL", EmspPartyId: "EMS", Command: command,
		ResponseUrl: "https://emsp.example.com/commands/" + ocpiCommandId(n), StationKey: "cs-1", DeadlineAt: deadline,
	}
}

func newOcpiReservation(ocppId int, reservationId string) *store.OcpiReservation {
	evse := "EVSE-1"
	return &store.OcpiReservation{
		OrgId: ocpiOrg, PartyRef: "party-a", ConnectionId: ocpiConnectionId(1), EmspCountryCode: "NL", EmspPartyId: "EMS",
		ReservationId: reservationId, OcppReservationId: ocppId, StationKey: "cs-1", EvseUid: &evse,
		ExpiryDate: ocpiAt.Add(time.Hour),
	}
}

func ocpiCommandIds(commands []*store.OcpiCommand) []string {
	ids := make([]string, len(commands))
	for i, c := range commands {
		ids[i] = c.Id
	}
	return ids
}

// TestOcpiCommandStore checks the store of the commands and the reservations of the eMSPs.
func TestOcpiCommandStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("a command is stored without a result and read again", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		c := newOcpiCommand(1, "RESERVE_NOW", ocpiAt)
		reservation := store.MinOcppReservationId
		c.OcppReservationId = &reservation
		require.NoError(t, s.CreateOcpiCommand(ctx, c))
		assert.False(t, c.CreatedAt.IsZero())
		got, err := s.GetOcpiCommand(ctx, strings.ToUpper(c.Id))
		require.NoError(t, err)
		assert.Equal(t, c, got)
		assert.ErrorIs(t, s.CreateOcpiCommand(ctx, newOcpiCommand(1, "STOP_SESSION", ocpiAt)), store.ErrAlreadyExists)

		for _, id := range []string{ocpiCommandId(2), "not-a-uuid"} {
			none, err := s.GetOcpiCommand(ctx, id)
			require.NoError(t, err)
			assert.Nil(t, none)
		}
	})

	t.Run("a command that is not valid or of another org is not stored", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		syncOcpiParties(t, s, ocpiOtherOrg, ocpiParty("party-b", "FR", "BBB"))
		createOcpiConnection(t, s, newOcpiConnection(3, ocpiOtherOrg, "party-b"))
		for name, tc := range map[string]struct {
			change   func(c *store.OcpiCommand)
			notFound bool
		}{
			"connection of another org": {func(c *store.OcpiCommand) { c.ConnectionId = ocpiConnectionId(3) }, true},
			"party of another org":      {func(c *store.OcpiCommand) { c.PartyRef = "party-b" }, true},
			"unknown command":           {func(c *store.OcpiCommand) { c.Command = "SET_CHARGING_PROFILE" }, false},
			"long response url":         {func(c *store.OcpiCommand) { c.ResponseUrl = strings.Repeat("a", 256) }, false},
			"no station":                {func(c *store.OcpiCommand) { c.StationKey = "" }, false},
			"no deadline":               {func(c *store.OcpiCommand) { c.DeadlineAt = time.Time{} }, false},
			"no eMSP":                   {func(c *store.OcpiCommand) { c.EmspPartyId = "" }, false},
			"reservation id of the API": {func(c *store.OcpiCommand) { id := 17; c.OcppReservationId = &id }, false},
		} {
			c := newOcpiCommand(1, "START_SESSION", ocpiAt)
			tc.change(c)
			err := s.CreateOcpiCommand(ctx, c)
			require.Error(t, err, name)
			if tc.notFound {
				assert.ErrorIs(t, err, store.ErrNotFound, name)
			}
		}
		got, err := s.GetOcpiCommand(ctx, ocpiCommandId(1))
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("the first result of a command wins, whoever sets it", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		require.NoError(t, s.CreateOcpiCommand(ctx, newOcpiCommand(1, "START_SESSION", ocpiAt)))
		message := "the first"
		var wg sync.WaitGroup
		set := make([]bool, 8)
		errs := make([]error, len(set))
		for i := range set {
			wg.Go(func() {
				errs[i] = s.RunInTx(ctx, func(ctx context.Context) error {
					var err error
					set[i], err = s.SetOcpiCommandResult(ctx, ocpiCommandId(1), fmt.Sprintf("RESULT_%d", i), &message, ocpiAt.Add(time.Minute))
					return err
				})
			})
		}
		wg.Wait()
		winner := -1
		for i := range set {
			require.NoError(t, errs[i])
			if set[i] {
				assert.Equal(t, -1, winner, "only one sets it")
				winner = i
			}
		}
		require.NotEqual(t, -1, winner)
		got, err := s.GetOcpiCommand(ctx, ocpiCommandId(1))
		require.NoError(t, err)
		require.NotNil(t, got.Result)
		assert.Equal(t, fmt.Sprintf("RESULT_%d", winner), *got.Result)
		assert.Equal(t, message, *got.ResultMessage)
		assert.Equal(t, ocpiAt.Add(time.Minute), got.UpdatedAt)
		assert.Nil(t, got.DeliveredAt)

		require.NoError(t, s.MarkOcpiCommandDelivered(ctx, ocpiCommandId(1), ocpiAt.Add(2*time.Minute)))
		got, err = s.GetOcpiCommand(ctx, ocpiCommandId(1))
		require.NoError(t, err)
		require.NotNil(t, got.DeliveredAt)
		assert.Equal(t, ocpiAt.Add(2*time.Minute), *got.DeliveredAt)

		none, err := s.SetOcpiCommandResult(ctx, ocpiCommandId(2), "ACCEPTED", nil, ocpiAt)
		require.NoError(t, err)
		assert.False(t, none)
		_, err = s.SetOcpiCommandResult(ctx, ocpiCommandId(1), "", nil, ocpiAt)
		assert.Error(t, err)
		assert.ErrorIs(t, s.MarkOcpiCommandDelivered(ctx, ocpiCommandId(2), ocpiAt), store.ErrNotFound)
	})

	t.Run("the commands past their deadline without a result are listed", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		for i, deadline := range []time.Duration{0, -time.Minute, -2 * time.Minute, -3 * time.Minute, time.Minute} {
			require.NoError(t, s.CreateOcpiCommand(ctx, newOcpiCommand(i+1, "START_SESSION", ocpiAt.Add(deadline))))
		}
		_, err := s.SetOcpiCommandResult(ctx, ocpiCommandId(3), "ACCEPTED", nil, ocpiAt)
		require.NoError(t, err)
		overdue, err := s.ListOverdueOcpiCommands(ctx, ocpiAt, 10)
		require.NoError(t, err)
		assert.Equal(t, []string{ocpiCommandId(4), ocpiCommandId(2)}, ocpiCommandIds(overdue))
		overdue, err = s.ListOverdueOcpiCommands(ctx, ocpiAt, 1)
		require.NoError(t, err)
		assert.Equal(t, []string{ocpiCommandId(4)}, ocpiCommandIds(overdue))
	})

	t.Run("the RESERVE_NOW commands of an OCPP reservation are listed, the newest first", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		id, other := store.MinOcppReservationId, store.MinOcppReservationId+1
		for i, c := range []struct {
			command string
			id      *int
		}{{"RESERVE_NOW", &id}, {"RESERVE_NOW", &other}, {"CANCEL_RESERVATION", &id}, {"RESERVE_NOW", &id}, {"START_SESSION", nil}} {
			command := newOcpiCommand(i+1, c.command, ocpiAt)
			command.OcppReservationId = c.id
			require.NoError(t, s.CreateOcpiCommand(ctx, command))
			time.Sleep(2 * time.Millisecond)
		}
		commands, err := s.ListOcpiReserveCommands(ctx, ocpiOrg, id)
		require.NoError(t, err)
		assert.Equal(t, []string{ocpiCommandId(4), ocpiCommandId(1)}, ocpiCommandIds(commands))
		commands, err = s.ListOcpiReserveCommands(ctx, ocpiOtherOrg, id)
		require.NoError(t, err)
		assert.Empty(t, commands)
	})

	t.Run("the OCPP reservation ids are above those of the API, new each time and never taken", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		first, err := s.NextOcppReservationId(ctx)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, first, store.MinOcppReservationId)
		// a caller of the API took the next one, and an eMSP the one after it
		require.NoError(t, s.CreateReservation(ctx, testReservation("cs-9", first+1)))
		require.NoError(t, s.SaveOcpiReservation(ctx, newOcpiReservation(first+2, "R-1")))
		next, err := s.NextOcppReservationId(ctx)
		require.NoError(t, err)
		assert.Equal(t, first+3, next)
	})

	t.Run("a reservation is found by its id in any case and only for its party and eMSP", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		r := newOcpiReservation(store.MinOcppReservationId, "Res-1")
		require.NoError(t, s.SaveOcpiReservation(ctx, r))
		for _, id := range []string{"Res-1", "RES-1", "res-1"} {
			got, err := s.GetOcpiReservation(ctx, "party-a", "NL", "EMS", id)
			require.NoError(t, err)
			assert.Equal(t, r, got)
		}
		for name, key := range map[string][4]string{
			"other party": {"party-b", "NL", "EMS", "Res-1"}, "other eMSP": {"party-a", "NL", "OTH", "Res-1"},
			"other country": {"party-a", "DE", "EMS", "Res-1"}, "other id": {"party-a", "NL", "EMS", "Res-2"},
		} {
			got, err := s.GetOcpiReservation(ctx, key[0], key[1], key[2], key[3])
			require.NoError(t, err, name)
			assert.Nil(t, got, name)
		}

		theirs := newOcpiReservation(store.MinOcppReservationId+1, "Res-1")
		theirs.EmspPartyId = "OTH"
		require.NoError(t, s.SaveOcpiReservation(ctx, theirs), "two eMSPs may use the same id")
		taken := newOcpiReservation(store.MinOcppReservationId, "Res-2")
		assert.ErrorIs(t, s.SaveOcpiReservation(ctx, taken), store.ErrAlreadyExists)
		missing := newOcpiReservation(store.MinOcppReservationId+2, "Res-3")
		missing.ConnectionId = ocpiConnectionId(9)
		assert.ErrorIs(t, s.SaveOcpiReservation(ctx, missing), store.ErrNotFound)
		wrong := newOcpiReservation(17, "Res-3")
		assert.Error(t, s.SaveOcpiReservation(ctx, wrong))
	})

	t.Run("a reservation is replaced only by who read it as it is", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		r := newOcpiReservation(store.MinOcppReservationId, "Res-1")
		require.NoError(t, s.SaveOcpiReservation(ctx, r))
		assert.ErrorIs(t, s.SaveOcpiReservation(ctx, newOcpiReservation(store.MinOcppReservationId+1, "RES-1")), store.ErrVersionConflict)

		replaced, late := *r, *r
		replaced.ReservationId, replaced.StationKey, replaced.EvseUid = "RES-1", "cs-2", nil
		replaced.OcppReservationId, replaced.ConnectionId = store.MinOcppReservationId+2, ocpiConnectionId(2)
		require.NoError(t, s.SaveOcpiReservation(ctx, &replaced))
		assert.True(t, replaced.UpdatedAt.After(r.UpdatedAt))
		assert.ErrorIs(t, s.SaveOcpiReservation(ctx, &late), store.ErrVersionConflict)
		got, err := s.GetOcpiReservation(ctx, "party-a", "NL", "EMS", "res-1")
		require.NoError(t, err)
		assert.Equal(t, &replaced, got)
		assert.Equal(t, r.CreatedAt, got.CreatedAt)
	})

	t.Run("the purge deletes the old commands and the reservations that expired long ago", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		c := newOcpiCommand(1, "START_SESSION", ocpiAt)
		require.NoError(t, s.CreateOcpiCommand(ctx, c))
		old, running := newOcpiReservation(store.MinOcppReservationId, "Res-1"), newOcpiReservation(store.MinOcppReservationId+1, "Res-2")
		old.ExpiryDate, running.ExpiryDate = c.CreatedAt.Add(-time.Hour), c.CreatedAt.Add(time.Hour)
		require.NoError(t, s.SaveOcpiReservation(ctx, old))
		require.NoError(t, s.SaveOcpiReservation(ctx, running))

		n, err := s.PurgeOcpiCommands(ctx, c.CreatedAt.Add(-time.Minute))
		require.NoError(t, err)
		assert.Equal(t, int64(1), n, "the reservation")
		n, err = s.PurgeOcpiCommands(ctx, c.CreatedAt.Add(time.Minute))
		require.NoError(t, err)
		assert.Equal(t, int64(1), n, "the command")
		got, err := s.GetOcpiReservation(ctx, "party-a", "NL", "EMS", "Res-2")
		require.NoError(t, err)
		assert.NotNil(t, got)
	})

	t.Run("an authorization that ended is found only for a session that started before", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		a := newOcpiAuthorization(1, ocpiConnectionId(1), "TOKEN-1", ocpiAt.Add(time.Hour))
		require.NoError(t, s.CreateOcpiAuthorization(ctx, a))
		require.NoError(t, s.EndOcpiAuthorization(ctx, a.Id, ocpiAt.Add(time.Minute)))
		require.NoError(t, s.EndOcpiAuthorization(ctx, a.Id, ocpiAt.Add(2*time.Minute)), "it does not live again")
		for at, found := range map[time.Duration]bool{30 * time.Second: true, 90 * time.Second: false} {
			got, err := s.FindOcpiAuthorization(ctx, ocpiOrg, "cs-1", "TOKEN-1", ocpiAt.Add(at))
			require.NoError(t, err)
			assert.Equal(t, found, got != nil, at)
		}

		consumed := newOcpiAuthorization(2, ocpiConnectionId(1), "TOKEN-2", ocpiAt.Add(time.Hour))
		require.NoError(t, s.CreateOcpiAuthorization(ctx, consumed))
		rec := newOcpiSessionRecord(1, ocpiConnectionId(1), "NL", "EMS", ocpiAt)
		rec.AuthorizationId = &consumed.Id
		require.NoError(t, s.UpsertOcpiSession(ctx, rec))
		require.NoError(t, s.EndOcpiAuthorization(ctx, consumed.Id, ocpiAt))
		got, err := s.GetOcpiAuthorization(ctx, consumed.Id)
		require.NoError(t, err)
		assert.Equal(t, ocpiAt.Add(time.Hour), got.ExpiresAt, "the session that has it keeps it as it was")
		for _, id := range []string{ocpiAuthorizationId(9), "not-a-uuid"} {
			require.NoError(t, s.EndOcpiAuthorization(ctx, id, ocpiAt))
		}
	})

	t.Run("a reservation is replaced at its charge station and never at another one", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.CreateReservation(ctx, testReservation("cs-1", 7)))
		require.NoError(t, s.UpdateReservationStatus(ctx, 7, store.ReservationStatusCancelled))
		again := testReservation("cs-1", 7)
		again.IdTag, again.ConnectorId = "TAG-2", 2
		require.NoError(t, s.CreateReservation(ctx, again))
		assert.ErrorIs(t, s.CreateReservation(ctx, testReservation("cs-2", 7)), store.ErrAlreadyExists)
		got, err := s.GetReservation(ctx, 7)
		require.NoError(t, err)
		assert.Equal(t, "cs-1", got.ChargeStationId)
		assert.Equal(t, "TAG-2", got.IdTag)
		assert.Equal(t, 2, got.ConnectorId)
		assert.Equal(t, again.Status, got.Status)
	})
}
