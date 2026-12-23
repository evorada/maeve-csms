// SPDX-License-Identifier: Apache-2.0

package sessions

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The kinds of the session events (OnSessionEvent).
const (
	KindStarted   = "started"
	KindUpdated   = "updated"
	KindCompleted = "completed"
)

// Config is how the sessions are projected.
type Config struct {
	// PushMinInterval is the least time between two pushes of a session that runs.
	PushMinInterval time.Duration
	// DefaultCurrency is the currency of a session without a price.
	DefaultCurrency string
}

// Rater works out the cost so far of a transaction that runs, or with final the cost of
// one that ended; nil when it has no price (sessions.Service).
type Rater interface {
	Rate(ctx context.Context, chargeStationId, transactionId string, final bool) (*rating.Result, *rating.Session, error)
}

// Projector keeps the OCPI sessions and CDRs of the transactions of roaming tokens and
// enqueues their pushes. It runs from the consumer of the domain events: an error makes
// the event come again later, and the transaction and the charge station are never
// touched. Nothing is projected for a tenant whose data is being deleted; the status of
// the billing of a tenant does not matter.
type Projector struct {
	Tx           store.Transactor
	Tenants      store.TenantStore
	Transactions store.TransactionStore
	Assets       store.AssetStore
	Parties      store.OcpiPartyStore
	// Rater may be nil: then the sessions have no price.
	Rater      Rater
	Tariffs    store.TariffStore
	Cdrs       store.CdrStore
	Sessions   store.OcpiSessionStore
	OcpiCdrs   store.OcpiCdrStore
	Pushes     store.OcpiPushStore
	Attributor *Attributor
	Clock      clock.PassiveClock
	Config     Config
}

// active reports whether things are projected for the org: it has a tenant that is not
// being deleted.
func (p *Projector) active(ctx context.Context, orgId string) (bool, error) {
	tenant, err := p.Tenants.GetTenant(ctx, orgId)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the tenant %s: %w", orgId, err)
	}
	return tenant != nil && !tenant.Status.Purged(), nil
}

// OnSessionEvent projects the transaction after a session event of the kind (started,
// updated or completed). A transaction of a local token, or at a station without a
// location of an OCPI party, is not projected.
func (p *Projector) OnSessionEvent(ctx context.Context, orgId, stationKey, transactionId, kind string) error {
	tx, err := p.Transactions.FindTransaction(ctx, stationKey, transactionId)
	if err != nil {
		return fmt.Errorf("read the transaction %s/%s: %w", stationKey, transactionId, err)
	}
	if tx == nil {
		slog.DebugContext(ctx, "ocpi sessions: no transaction of a session event", "station_key", stationKey, "transaction_id", transactionId)
		return nil
	}
	if tx.OrgId != "" {
		// the session stays with the org of its transaction
		orgId = tx.OrgId
	}
	if active, err := p.active(ctx, orgId); !active || err != nil {
		return err
	}

	rec, err := p.Sessions.LookupOcpiSessionByTransaction(ctx, stationKey, transactionId)
	if err != nil {
		return fmt.Errorf("look up the OCPI session of %s/%s: %w", stationKey, transactionId, err)
	}
	var in render.SessionInput
	isNew := rec == nil
	if isNew {
		rec, in, err = p.attribute(ctx, orgId, tx)
		if rec == nil || err != nil {
			return err
		}
	} else {
		if in, err = p.inputOf(ctx, rec); err != nil || in.Party == nil {
			return err
		}
	}
	in.Transaction = tx
	in.DefaultCurrency = p.Config.DefaultCurrency
	if in.Rating, err = p.rate(ctx, tx); err != nil {
		return err
	}
	if in.TariffOcpiId, err = p.sessionTariff(ctx, rec.ConnectionId, in.Rating); err != nil {
		return err
	}

	now := p.Clock.Now()
	in.LastUpdated = now
	session := render.Session(in)
	if !isNew && sameSession(rec.Data, session) {
		return nil
	}
	data, err := json.Marshal(session)
	if err != nil {
		return fmt.Errorf("encode the OCPI session %s: %w", rec.Id, err)
	}
	rec.Data, rec.LastUpdated = data, now
	rec.Status = string(session.Status)

	item := &store.OcpiPushItem{ConnectionId: rec.ConnectionId, Module: string(v221.ModuleSessions), ObjectKey: rec.Id,
		Operation: store.OcpiPushPut, NextAttemptAt: now, ToCountryCode: &rec.EmspCountryCode, ToPartyId: &rec.EmspPartyId}
	if !isNew && kind == KindUpdated && session.Status == v221.SessionStatusActive {
		item.Operation = store.OcpiPushPatch
		if rec.LastPushedAt != nil {
			item.NextAttemptAt = later(now, rec.LastPushedAt.Add(p.Config.PushMinInterval))
		}
	}
	err = p.Tx.RunInTx(ctx, func(ctx context.Context) error {
		// Both or none: once the session is stored, the event that comes again finds it
		// unchanged and enqueues nothing. The push goes first because the in-memory store
		// does not roll back, and a push without its session sends nothing.
		if err := p.Pushes.EnqueueOcpiPush(ctx, item); err != nil {
			return fmt.Errorf("enqueue the OCPI session %s: %w", rec.Id, err)
		}
		if err := p.Sessions.UpsertOcpiSession(ctx, rec); err != nil {
			return fmt.Errorf("store the OCPI session %s of %s/%s: %w", rec.Id, stationKey, transactionId, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	slog.DebugContext(ctx, "ocpi sessions: projected a session", "session_id", rec.Id, "transaction_id", transactionId,
		"connection_id", rec.ConnectionId, "status", rec.Status)
	return nil
}

// attribute makes the record of a transaction that has none yet, when its token is a
// roaming token at a location of an OCPI party of the org of the transaction; nil when
// the transaction is not one to project.
func (p *Projector) attribute(ctx context.Context, orgId string, tx *store.Transaction) (*store.OcpiSessionRecord, render.SessionInput, error) {
	var in render.SessionInput
	place, loc, party, err := p.place(ctx, orgId, tx)
	if party == nil || err != nil {
		return nil, in, err
	}
	start, _, known := rating.TransactionTimes(tx)
	if now := p.Clock.Now(); !known || start.After(now) {
		// the clock of a station that is fast must not outrun the authorization
		start = now
	}
	attribution, err := p.Attributor.Attribute(ctx, orgId, party.Id, tx.ChargeStationId, tx.IdToken, start)
	if attribution == nil || err != nil {
		return nil, in, err
	}
	conn := attribution.Connection
	if conn.OrgId != orgId || conn.PartyRef != party.Id {
		slog.WarnContext(ctx, "ocpi sessions: the eMSP of a session is on a connection of another party; it is not sent",
			"transaction_id", tx.TransactionId, "connection_id", conn.Id)
		return nil, in, nil
	}
	if attribution.AuthorizationId == nil && !render.Visible(conn, loc) {
		// nobody authorized the token here: its eMSP does not know the location
		return nil, in, nil
	}
	token := attribution.Token.CdrToken()
	rec := &store.OcpiSessionRecord{
		Id: uuid.NewString(), OrgId: orgId, PartyRef: party.Id, ConnectionId: conn.Id,
		EmspCountryCode: token.CountryCode, EmspPartyId: token.PartyId, StationKey: tx.ChargeStationId,
		TransactionId: tx.TransactionId, AuthorizationId: attribution.AuthorizationId,
	}
	in = render.SessionInput{Party: party, Id: rec.Id, Place: *place, Token: token, AuthMethod: attribution.AuthMethod,
		AuthorizationReference: attribution.AuthorizationReference}
	return rec, in, nil
}

// place is where the transaction takes place, with its location and the party of that; a
// nil party when the place is not known or not one of an OCPI party of the org.
func (p *Projector) place(ctx context.Context, orgId string, tx *store.Transaction) (*render.SessionPlace, *store.AssetLocation, *store.OcpiTenantParty, error) {
	evseId := tx.EvseId
	if evseId == nil {
		evseId = tx.ConnectorId
	}
	if evseId == nil {
		return nil, nil, nil, nil
	}
	evse, err := p.Assets.LookupAssetEvseByOcpp(ctx, tx.ChargeStationId, *evseId)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("look up the EVSE %s/%d: %w", tx.ChargeStationId, *evseId, err)
	}
	if evse == nil || evse.OrgId != orgId || len(evse.Connectors) == 0 {
		return nil, nil, nil, nil
	}
	loc, err := p.Assets.GetAssetLocation(ctx, evse.LocationId)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read the location %s: %w", evse.LocationId, err)
	}
	if loc == nil || loc.OrgId != orgId {
		return nil, nil, nil, nil
	}
	party, err := p.Parties.GetOcpiTenantParty(ctx, loc.PartyRef)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil, fmt.Errorf("read the party %s: %w", loc.PartyRef, err)
	}
	if party == nil || party.OrgId != orgId {
		return nil, nil, nil, nil
	}
	connector := evse.Connectors[0]
	if tx.ConnectorId != nil && len(evse.Connectors) > 1 {
		for _, c := range evse.Connectors {
			if c.OcppConnectorId == *tx.ConnectorId {
				connector = c
			}
		}
	}
	connectorId := connector.OcpiId
	if connectorId == "" {
		connectorId = strconv.Itoa(connector.OcppConnectorId)
	}
	return &render.SessionPlace{LocationId: loc.OcpiId, EvseUid: evse.Id, ConnectorId: connectorId}, loc, party, nil
}

// inputOf is what the session was rendered from, read back from the record: the
// authorization of a session may be gone by now. A nil party when the party is gone.
func (p *Projector) inputOf(ctx context.Context, rec *store.OcpiSessionRecord) (render.SessionInput, error) {
	var in render.SessionInput
	var stored v221.Session
	if err := json.Unmarshal(rec.Data, &stored); err != nil {
		return in, fmt.Errorf("decode the OCPI session %s: %w", rec.Id, err)
	}
	party, err := p.Parties.GetOcpiTenantParty(ctx, rec.PartyRef)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return in, fmt.Errorf("read the party %s: %w", rec.PartyRef, err)
	}
	if party == nil || party.OrgId != rec.OrgId {
		return in, nil
	}
	return render.SessionInput{
		Party: party, Id: rec.Id, Token: stored.CdrToken, AuthMethod: stored.AuthMethod,
		AuthorizationReference: stored.AuthorizationReference,
		Place:                  render.SessionPlace{LocationId: stored.LocationId, EvseUid: stored.EvseUid, ConnectorId: stored.ConnectorId},
	}, nil
}

// rate is the cost so far of the transaction, or its final cost once it ended; nil when
// it has no price, or when its rating has nothing to work with.
func (p *Projector) rate(ctx context.Context, tx *store.Transaction) (*rating.Result, error) {
	if p.Rater == nil {
		return nil, nil
	}
	result, _, err := p.Rater.Rate(ctx, tx.ChargeStationId, tx.TransactionId, render.Ended(tx))
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidState) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("rate the transaction %s/%s: %w", tx.ChargeStationId, tx.TransactionId, err)
	}
	return result, nil
}

// sessionTariff is the OCPI id of the tariff of the rating for the charging periods of the
// session, "" when the peer of the connection cannot read that tariff.
func (p *Projector) sessionTariff(ctx context.Context, connectionId string, r *rating.Result) (string, error) {
	if r == nil || r.TariffId == "" {
		return "", nil
	}
	tariff, err := p.Tariffs.LookupTariff(ctx, r.TariffId)
	if err != nil {
		return "", fmt.Errorf("read the tariff %s: %w", r.TariffId, err)
	}
	conn, err := p.Attributor.Connections.GetOcpiConnection(ctx, connectionId)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("read the connection %s: %w", connectionId, err)
	}
	if tariff == nil || conn == nil || !render.VisibleTariff(conn, tariff) {
		return "", nil
	}
	return tariff.OcpiId, nil
}

// sameSession reports whether the stored session is the rendered one but for the time of
// its last update.
func sameSession(stored []byte, rendered *v221.Session) bool {
	var old v221.Session
	if err := json.Unmarshal(stored, &old); err != nil {
		return false
	}
	old.LastUpdated = rendered.LastUpdated
	a, errA := json.Marshal(old)
	b, errB := json.Marshal(rendered)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// OnCdrCreated projects a CDR of a transaction that has an OCPI session as an OCPI CDR
// and enqueues its POST; the CDR of a local session is not projected. A CDR that is
// projected already is enqueued again until it is delivered.
func (p *Projector) OnCdrCreated(ctx context.Context, orgId, cdrId string) error {
	cdr, err := p.Cdrs.LookupCdr(ctx, cdrId)
	if err != nil {
		return fmt.Errorf("read the CDR %s: %w", cdrId, err)
	}
	if cdr == nil {
		return nil
	}
	rec, err := p.Sessions.LookupOcpiSessionByTransaction(ctx, cdr.StationKey, cdr.TransactionId)
	if err != nil {
		return fmt.Errorf("look up the OCPI session of the CDR %s: %w", cdrId, err)
	}
	if rec == nil {
		// the events of the session may come later than the CDR: the session first
		if err := p.OnSessionEvent(ctx, cmp.Or(cdr.OrgId, orgId), cdr.StationKey, cdr.TransactionId, KindCompleted); err != nil {
			return err
		}
		if rec, err = p.Sessions.LookupOcpiSessionByTransaction(ctx, cdr.StationKey, cdr.TransactionId); rec == nil || err != nil {
			return err
		}
	}
	if active, err := p.active(ctx, rec.OrgId); !active || err != nil {
		return err
	}
	stored, err := p.OcpiCdrs.GetOcpiCdr(ctx, cdr.Id)
	if err != nil {
		return fmt.Errorf("read the OCPI CDR %s: %w", cdr.Id, err)
	}
	if stored != nil && stored.DeliveredAt != nil {
		return nil
	}
	if stored == nil {
		if stored, err = p.projectCdr(ctx, rec, cdr); stored == nil || err != nil {
			return err
		}
	}
	err = p.Pushes.EnqueueOcpiPush(ctx, &store.OcpiPushItem{ConnectionId: stored.ConnectionId, Module: string(v221.ModuleCdrs),
		ObjectKey: stored.Id, Operation: store.OcpiPushPost, NextAttemptAt: p.Clock.Now(),
		ToCountryCode: &stored.EmspCountryCode, ToPartyId: &stored.EmspPartyId})
	if err != nil {
		return fmt.Errorf("enqueue the OCPI CDR %s: %w", stored.Id, err)
	}
	slog.DebugContext(ctx, "ocpi sessions: projected a CDR", "cdr_id", cdr.Id, "session_id", rec.Id,
		"transaction_id", cdr.TransactionId, "connection_id", stored.ConnectionId)
	return nil
}

// projectCdr renders and stores the OCPI CDR of the CDR; nil when the party of the session
// is gone.
func (p *Projector) projectCdr(ctx context.Context, rec *store.OcpiSessionRecord, cdr *store.Cdr) (*store.OcpiCdrRecord, error) {
	var session v221.Session
	if err := json.Unmarshal(rec.Data, &session); err != nil {
		return nil, fmt.Errorf("decode the OCPI session %s: %w", rec.Id, err)
	}
	party, err := p.Parties.GetOcpiTenantParty(ctx, rec.PartyRef)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("read the party %s: %w", rec.PartyRef, err)
	}
	if party == nil || party.OrgId != rec.OrgId {
		return nil, nil
	}
	in := render.CdrInput{Party: party, Cdr: cdr, Session: &session}
	if cdr.CreditReferenceId != nil {
		original, err := p.Cdrs.LookupCdr(ctx, *cdr.CreditReferenceId)
		if err != nil {
			return nil, fmt.Errorf("read the CDR %s that the credit CDR %s takes back: %w", *cdr.CreditReferenceId, cdr.Id, err)
		}
		if original != nil {
			in.CreditReferenceId = &original.OcpiId
		}
	}
	if cdr.TariffId != nil {
		// a deleted tariff is found too; a CDR that was priced without a tariff sends none
		if in.Tariff, err = p.Tariffs.LookupTariff(ctx, *cdr.TariffId); err != nil {
			return nil, fmt.Errorf("read the tariff %s of the CDR %s: %w", *cdr.TariffId, cdr.Id, err)
		}
	}
	rendered, err := render.CDR(in)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(rendered)
	if err != nil {
		return nil, fmt.Errorf("encode the OCPI CDR %s: %w", cdr.Id, err)
	}
	stored := &store.OcpiCdrRecord{Id: cdr.Id, OrgId: rec.OrgId, PartyRef: rec.PartyRef, ConnectionId: rec.ConnectionId,
		EmspCountryCode: rec.EmspCountryCode, EmspPartyId: rec.EmspPartyId, SessionId: &rec.Id,
		Credit: cdr.FinancialType == store.CdrFinancialTypeCredit, Data: data, LastUpdated: cdr.CreatedAt}
	if err := p.OcpiCdrs.CreateOcpiCdr(ctx, stored); err != nil {
		return nil, fmt.Errorf("store the OCPI CDR %s: %w", cdr.Id, err)
	}
	// another replica may have stored it first: the stored one is the one that is sent
	return p.OcpiCdrs.GetOcpiCdr(ctx, cdr.Id)
}
