// SPDX-License-Identifier: Apache-2.0

package cdrs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/stations"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// DefaultCurrency is the currency of the CDR of a transaction without a price when the
// Generator names none.
const DefaultCurrency = "EUR"

// The remarks of a CDR that lacks something.
const (
	// RemarkNoAssetMapping is the remark of a CDR of a session at a charge station that
	// the asset model has no place for: the CDR has no location and no party.
	RemarkNoAssetMapping = "no asset mapping"
	// RemarkNoEvse is the remark of a CDR whose location is that of the charge station,
	// because the asset model has no EVSE for the session: the CDR has no EVSE and no
	// connector.
	RemarkNoEvse = "no EVSE in the asset model"
	// RemarkOtherOrg is the remark of a CDR of a session at a charge station that belongs
	// to another org by now: its location, its EVSE and its connector are records of that
	// org, and the CDR has no location and no party.
	RemarkOtherOrg = "the charge station belongs to another org now: no location"
	// RemarkNotRated starts the remark of a CDR of a transaction that could not be rated;
	// the reason follows it.
	RemarkNotRated = "not rated: "
)

// ErrNoCdr is the error of GenerateForTransaction for a transaction that gets no CDR
// (store.Transaction.NoCdr): it had already ended when the storage was upgraded to keep
// CDRs, and CDRs are made for the transactions that end after that.
var ErrNoCdr = errors.New("no CDR is made for the transaction: it had ended before CDRs were made")

// ErrTenantPurged is the error of a CDR that is not made because the tenant that it
// would belong to is being purged or is purged: nothing is stored for such a tenant.
var ErrTenantPurged = errors.New("no CDR is made for the transaction: its tenant is being purged or is purged")

// TenantGate says whether an org is a tenant that is being purged or is purged
// (*tenancy.Resolver).
type TenantGate interface {
	OrgPurged(ctx context.Context, orgId string) (bool, error)
}

// The token types of a CDR (OCPI TokenType).
const (
	tokenTypeAppUser = "APP_USER"
	tokenTypeOther   = "OTHER"
	tokenTypeRfid    = "RFID"
)

// Generator makes the CDR of an ended transaction: the debit CDR with revision 0, which
// is stored once and never changed, with the cdr.created event in the same database
// transaction. It also corrects a CDR (Correct), which adds CDRs to those of the
// transaction and changes none.
//
// CDRs are made for the transactions that end after the storage was upgraded to keep
// CDRs. A transaction that had already ended then is marked (store.Transaction.NoCdr),
// and the Generator makes no CDR and no event for it, whoever asks: the Sweeper, or the
// session service when its charge station reports its stop once more. What decides is
// that mark, not the time of the stop: a charge station that was offline may report,
// after the upgrade, a stop from before it, and that transaction gets its CDR.
//
// A CDR belongs to the org of its transaction (store.Transaction.OrgId), which stays the
// same when the charge station moves to another org; a transaction of the legacy org
// belongs to the org of its charge station, as its events do. The CDR records the session
// as it can be read when the CDR is made:
//
//   - the price, the charging periods and the totals of the final rating of the
//     transaction (sessions.FinalRating), with the tariff version that the transaction was
//     rated with. A transaction without a price has a CDR with what happened at no cost,
//     marked unpriced; one that could not be rated has a CDR without costs, marked
//     unpriced, with the reason as its remark;
//   - the location, the EVSE and the connector of the asset model, and the party of the
//     location, when they belong to the org of the CDR. A charge station without an EVSE
//     for the session has the location of the charge station; one without a place has
//     none (RemarkNoAssetMapping); and one that belongs to another org by now has none
//     either (RemarkOtherOrg);
//   - the token of the org with the UID of the transaction and its token group, or the
//     token of the eMSP whose session it is, which is in no token group. Any other token
//     that the token store does not have is recorded by its UID, with a type that follows
//     from its OCPP type;
//   - the serial number of the meter that the charge station reported, which is a
//     property of the hardware, whatever org owns it.
//
// Every store but Cdrs and those of Sessions may be nil, or may not be implemented by the
// storage backend: what it holds is then not known. Any other error of a store fails the
// generation, and no CDR is made: a CDR is not written with something missing that could
// not be read. The transaction then has no CDR until the Sweeper tries again. A storage
// backend without CDRs gives an error wrapping store.ErrNotImplemented.
type Generator struct {
	// Sessions works out the final rating of a transaction.
	Sessions *sessions.Service
	Cdrs     store.CdrStore
	Tokens   store.TokenStore
	Groups   store.TokenGroupStore
	Assets   store.AssetStore
	Registry store.ChargeStationRegistryStore
	// Commands holds the remote starts, which say that a command started a session.
	Commands store.CommandStore
	Parties  assets.PartyResolver
	// Orgs gives the org of the charge station of a transaction that the store gave the
	// legacy org.
	Orgs tenancy.StationOrgResolver
	// Tx gives the database transaction that the CDR and its event are stored in. Nil:
	// none.
	Tx store.Transactor
	// Events gets the cdr.created event. Nil: none is emitted.
	Events events.Emitter
	// Currency is the currency of the CDR of a transaction without a price (ISO 4217).
	// Empty is DefaultCurrency.
	Currency string
	// FinalizeDelay is how long after its end a transaction gets its CDR. With a delay
	// GenerateAtEnd makes no CDR: the Sweeper makes it once the delay has passed, with
	// the meter values that came in until then.
	FinalizeDelay time.Duration
	// Tenants gives the parties of ad hoc payment of the tenant of a CDR that is
	// corrected, for the cdr.corrected event. Nil: no tenant has such parties.
	Tenants tariffs.TenantConfigs
	// Roaming knows the tokens of the eMSPs. Nil: there are none.
	Roaming store.RoamingTokenFinder
	// Clock gives the time of a correction. Nil is the real clock.
	Clock clock.PassiveClock
	// Purges says for which orgs no CDR is made any more: the tenants that are being
	// purged or are purged. Nil: none. A tenant that is active, suspended or cancelled
	// gets its CDRs.
	Purges TenantGate
}

// refused returns ErrTenantPurged for an org that gets no CDR any more. When the status
// of the tenant cannot be read no CDR is made either.
func (g *Generator) refused(ctx context.Context, orgId string) error {
	if g.Purges == nil {
		return nil
	}
	purged, err := g.Purges.OrgPurged(ctx, orgId)
	if err != nil {
		return fmt.Errorf("status of the tenant %s: %w", orgId, err)
	}
	if purged {
		return ErrTenantPurged
	}
	return nil
}

var _ sessions.CdrGenerator = (*Generator)(nil)

// GenerateForTransaction makes the CDR of an ended transaction and returns it. It does
// nothing twice: when the transaction has its first CDR already, that CDR is returned as
// it is. A transaction that was not analysed gets its analysis first (how long it charged
// and how long it was idle), so that the transaction and its CDR say the same.
//
// A transaction that does not exist is store.ErrNotFound, one that has not ended is
// store.ErrInvalidState, and one that gets no CDR (store.Transaction.NoCdr) and has none
// is ErrNoCdr: nothing is stored for it.
func (g *Generator) GenerateForTransaction(ctx context.Context, stationKey, transactionId string) (cdr *store.Cdr, err error) {
	what := fmt.Sprintf("generate the CDR of transaction %s/%s", stationKey, transactionId)
	defer func() {
		if r := recover(); r != nil {
			cdr, err = nil, fmt.Errorf("%s: panic: %v", what, r)
		}
	}()

	existing, err := g.existing(ctx, stationKey, transactionId)
	if err != nil || existing != nil {
		return existing, wrap(what, err)
	}
	if err := g.prepare(ctx, stationKey, transactionId); err != nil {
		return nil, wrap(what, err)
	}
	final, err := g.Sessions.RateFinal(ctx, stationKey, transactionId)
	if err != nil {
		return nil, wrap(what, err)
	}
	cdr, err = g.generate(ctx, final)
	return cdr, wrap(what, err)
}

// GenerateAtEnd makes the CDR of a transaction that has just ended, for the session
// service, which has worked out its final rating: nothing is rated twice. final is nil
// for a transaction without a price, which the session service does not read: it is rated
// here, for what happened in it. With a FinalizeDelay nothing is done, and nothing is
// done for a transaction that gets no CDR (store.Transaction.NoCdr), whose stop its
// charge station sent once more: that is not an error.
//
// It takes the time that ctx leaves it, and gives an error when that is not enough: the
// Sweeper makes the CDR later.
func (g *Generator) GenerateAtEnd(ctx context.Context, stationKey, transactionId string, final *sessions.FinalRating) (err error) {
	if g.FinalizeDelay > 0 {
		return nil
	}
	what := fmt.Sprintf("generate the CDR of transaction %s/%s", stationKey, transactionId)
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s: panic: %v", what, r)
		}
	}()

	existing, err := g.existing(ctx, stationKey, transactionId)
	if err != nil || existing != nil {
		return wrap(what, err)
	}
	if final == nil {
		if final, err = g.Sessions.RateFinal(ctx, stationKey, transactionId); err != nil {
			return wrap(what, err)
		}
	}
	_, err = g.generate(ctx, final)
	if errors.Is(err, ErrNoCdr) {
		return nil
	}
	return wrap(what, err)
}

func wrap(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}

// existing returns the first CDR of the transaction: its debit CDR with revision 0; nil
// when it has none.
func (g *Generator) existing(ctx context.Context, stationKey, transactionId string) (*store.Cdr, error) {
	cdrs, err := g.Cdrs.ListCdrsForTransaction(ctx, stationKey, transactionId)
	if err != nil {
		return nil, err
	}
	for _, cdr := range cdrs {
		if cdr.Revision == 0 && cdr.FinancialType == store.CdrFinancialTypeDebit {
			return cdr, nil
		}
	}
	return nil, nil
}

// prepare reads the transaction before its CDR is made. A transaction that gets no CDR
// is refused (ErrNoCdr), before anything is worked out or stored for it. An ended
// transaction that has no analysis gets it; one that cannot be analysed (it has no start)
// is left without one.
func (g *Generator) prepare(ctx context.Context, stationKey, transactionId string) error {
	summary, err := g.Sessions.Transactions.FindTransactionSummary(ctx, stationKey, transactionId)
	if err != nil {
		return err
	}
	if summary == nil {
		return store.ErrNotFound
	}
	if summary.NoCdr {
		return ErrNoCdr
	}
	analyzer := g.Sessions.Analyzer
	if analyzer == nil || summary.Analysis != nil {
		return nil
	}
	_, err = analyzer.AnalyseAndStore(ctx, stationKey, transactionId)
	if errors.Is(err, store.ErrInvalidState) {
		// the rating says what is wrong with the transaction
		return nil
	}
	return err
}

// generate builds the CDR of a final rating and stores it with its event. A transaction
// that gets no CDR is refused (ErrNoCdr): every CDR of an ended transaction is made
// here, at its end and by the Sweeper alike, so no path makes one for it.
func (g *Generator) generate(ctx context.Context, final *sessions.FinalRating) (*store.Cdr, error) {
	tx := final.Transaction
	if tx.NoCdr {
		return nil, ErrNoCdr
	}
	orgId, err := g.orgId(ctx, tx)
	if err != nil {
		return nil, err
	}
	place, err := g.place(ctx, tx, orgId)
	if err != nil {
		return nil, err
	}
	token, err := g.token(ctx, tx, orgId)
	if err != nil {
		return nil, err
	}
	authMethod, err := g.authMethod(ctx, tx)
	if err != nil {
		return nil, err
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("new CDR id: %w", err)
	}
	result, session := final.Result, final.Session
	cdr := &store.Cdr{
		Id:            id.String(),
		OrgId:         orgId,
		PartyRef:      place.partyRef,
		CountryCode:   place.countryCode,
		PartyId:       place.partyId,
		OcpiId:        strings.ReplaceAll(id.String(), "-", ""),
		StationKey:    tx.ChargeStationId,
		TransactionId: tx.TransactionId,
		FinancialType: store.CdrFinancialTypeDebit,
		// to the microsecond, which is what the store keeps
		StartDateTime:    session.Start.UTC().Truncate(time.Microsecond),
		EndDateTime:      session.Stop.UTC().Truncate(time.Microsecond),
		AuthMethod:       authMethod,
		Token:            token,
		Location:         place.location,
		LocationId:       place.locationId,
		EvseUid:          place.evseUid,
		ConnectorUid:     place.connectorUid,
		MeterId:          place.meterId,
		MeterStartWh:     tx.MeterStartWh,
		MeterStopWh:      tx.MeterStopWh,
		Currency:         result.Currency,
		TariffSource:     tx.TariffSource,
		Tariff:           final.Tariff,
		TotalEnergyWh:    result.TotalEnergyWh,
		TotalTimeS:       result.TotalTimeS,
		TotalChargingS:   result.ChargingTimeS,
		TotalParkingS:    result.ParkingTimeS,
		TotalCost:        result.Breakdown.Total,
		TotalFixedCost:   result.Breakdown.Flat,
		TotalEnergyCost:  result.Breakdown.Energy.Cost,
		TotalTimeCost:    result.Breakdown.Time.Cost,
		TotalParkingCost: result.Breakdown.Parking.Cost,
		Unpriced:         final.Unpriced || final.NotRated != "",
	}
	if cdr.Currency == "" {
		// a transaction without a price has no tariff to take the currency from
		cdr.Currency = g.currency()
	}
	if result.TariffId != "" {
		tariffId, version := result.TariffId, result.TariffVersion
		cdr.TariffId, cdr.TariffVersion = &tariffId, &version
	}
	var remarks []string
	if place.remark != "" {
		remarks = append(remarks, place.remark)
	}
	if final.NotRated != "" {
		remarks = append(remarks, RemarkNotRated+final.NotRated)
	}
	if len(remarks) > 0 {
		remark := strings.Join(remarks, "; ")
		cdr.Remark = &remark
	}

	periods := result.ChargingPeriods
	if periods == nil {
		periods = []rating.ChargingPeriod{}
	}
	if cdr.ChargingPeriods, err = json.Marshal(periods); err != nil {
		return nil, fmt.Errorf("charging periods: %w", err)
	}
	if cdr.PriceBreakdown, err = json.Marshal(result.Breakdown); err != nil {
		return nil, fmt.Errorf("price breakdown: %w", err)
	}
	if cdr.RatingInput, err = json.Marshal(session); err != nil {
		return nil, fmt.Errorf("rating input: %w", err)
	}
	return g.store(ctx, cdr)
}

// store writes the CDR and its cdr.created event in one database transaction. When the
// transaction got its CDR in the meantime (the end of the transaction and the Sweeper
// can meet), nothing is written and that CDR is returned.
func (g *Generator) store(ctx context.Context, cdr *store.Cdr) (*store.Cdr, error) {
	// every CDR of an ended transaction is written here: a tenant that is being purged
	// gets none, and no event
	if err := g.refused(ctx, cdr.OrgId); err != nil {
		return nil, err
	}
	write := func(ctx context.Context) error {
		// the event first: a store whose transactions hold back nothing but the events
		// (the in-memory store) then keeps neither when the CDR is refused
		if g.Events != nil {
			if err := g.Events.Emit(ctx, createdEvent(cdr)); err != nil {
				return err
			}
		}
		return g.Cdrs.CreateCdr(ctx, cdr)
	}
	err := g.inTx(ctx, write)
	if !errors.Is(err, store.ErrAlreadyExists) {
		if err != nil {
			return nil, err
		}
		return cdr, nil
	}

	// in a database transaction the read is on the primary, which has the other CDR
	var existing *store.Cdr
	lookupErr := g.inTx(ctx, func(ctx context.Context) (err error) {
		existing, err = g.existing(ctx, cdr.StationKey, cdr.TransactionId)
		return err
	})
	switch {
	case lookupErr != nil:
		return nil, lookupErr
	case existing == nil:
		// not the revision of the transaction that was taken: an id
		return nil, err
	}
	return existing, nil
}

func (g *Generator) inTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if g.Tx == nil {
		return fn(ctx)
	}
	return g.Tx.RunInTx(ctx, fn)
}

// orgId returns the org of the CDR of a transaction: the org of the transaction. A
// transaction of the legacy org, which is not an org of its own, belongs to the org of
// its charge station.
func (g *Generator) orgId(ctx context.Context, tx *store.Transaction) (string, error) {
	if tx.OrgId != "" && tx.OrgId != store.LegacyOrgId {
		return tx.OrgId, nil
	}
	if g.Orgs != nil {
		orgId, err := g.Orgs.OrgIdForStation(ctx, tx.ChargeStationId)
		if errors.Is(err, tenancy.ErrTenantPurged) {
			return "", ErrTenantPurged
		}
		if err != nil {
			return "", fmt.Errorf("org of charge station %s: %w", tx.ChargeStationId, err)
		}
		if orgId != "" {
			return orgId, nil
		}
	}
	return store.LegacyOrgId, nil
}

// place is where a session took place, as far as the asset model says and the org of the
// CDR owns it.
type place struct {
	location     *store.CdrLocation
	locationId   *string
	evseUid      *string
	connectorUid *string
	partyRef     *string
	countryCode  *string
	partyId      *string
	meterId      *string
	// remark says what is missing; empty when nothing is
	remark string
}

// ownedBy reports whether a record of the asset model belongs to the org of a CDR. A
// record of the legacy org, or of a store that keeps no org, has no org of its own.
func ownedBy(recordOrgId, orgId string) bool {
	return recordOrgId == "" || recordOrgId == store.LegacyOrgId || recordOrgId == orgId
}

// place returns the place of the transaction for a CDR of the org.
func (g *Generator) place(ctx context.Context, tx *store.Transaction, orgId string) (*place, error) {
	p := &place{}
	station := &store.ChargeStation{StationKey: tx.ChargeStationId}
	if g.Registry != nil {
		var err error
		if station, err = stations.Lookup(ctx, g.Registry, tx.ChargeStationId); err != nil {
			return nil, err
		}
	}
	if station.Runtime != nil {
		p.meterId = station.Runtime.MeterSerialNumber
	}
	if g.Assets == nil {
		p.remark = RemarkNoAssetMapping
		return p, nil
	}
	evse, connector, err := g.evse(ctx, tx, station)
	if err != nil {
		return nil, err
	}
	// the place is made of records of an org: when the charge station has moved to another
	// org since the session, they are not records of the org of the CDR any more
	if !ownedBy(station.OrgId, orgId) || (evse != nil && !ownedBy(evse.OrgId, orgId)) {
		p.remark = RemarkOtherOrg
		return p, nil
	}

	locationId := ""
	switch {
	case evse != nil:
		locationId = evse.LocationId
	case station.LocationId != nil:
		locationId = *station.LocationId
	}
	if locationId == "" {
		p.remark = RemarkNoAssetMapping
		return p, nil
	}
	location, err := g.Assets.LookupAssetLocation(ctx, locationId)
	switch {
	case errors.Is(err, store.ErrNotImplemented), err == nil && location == nil:
		p.remark = RemarkNoAssetMapping
		return p, nil
	case err != nil:
		return nil, fmt.Errorf("location %s: %w", locationId, err)
	case !ownedBy(location.OrgId, orgId):
		p.remark = RemarkOtherOrg
		return p, nil
	}

	p.locationId = &location.Id
	p.location = &store.CdrLocation{
		Id:           location.OcpiId,
		Name:         location.Name,
		Address:      location.Address,
		City:         location.City,
		PostalCode:   location.PostalCode,
		State:        location.State,
		Country:      location.Country,
		Latitude:     location.Latitude,
		Longitude:    location.Longitude,
		TimeZone:     location.TimeZone,
		StationId:    events.StationId(tx.ChargeStationId),
		ExternalRefs: location.ExternalRefs,
	}
	if evse == nil {
		p.remark = RemarkNoEvse
	} else {
		p.evseUid = &evse.Id
		p.location.EvseUid = evse.Id
		if evse.EvseId != nil {
			p.location.EvseId = *evse.EvseId
		}
	}
	if connector != nil {
		p.connectorUid = &connector.Id
		p.location.ConnectorId = connector.OcpiId
		p.location.ConnectorStandard = connector.Standard
		p.location.ConnectorFormat = connector.Format
		p.location.ConnectorPowerType = connector.PowerType
	}

	if location.PartyRef != "" {
		p.partyRef = &location.PartyRef
		if err := g.party(ctx, p, orgId, location.PartyRef); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// party fills in the OCPI ids of the party of the location, when the org has such a
// party.
func (g *Generator) party(ctx context.Context, p *place, orgId, partyRef string) error {
	if g.Parties == nil {
		return nil
	}
	countryCode, partyId, err := g.Parties.ResolveParty(ctx, orgId, partyRef)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrNotImplemented):
		// an org without tenant record, or without the party any more
		return nil
	case err != nil:
		return err
	case len(countryCode) != 2 || partyId == "" || len(partyId) > 3:
		// not the ids of an OCPI party
		return nil
	}
	p.countryCode, p.partyId = &countryCode, &partyId
	return nil
}

// evse returns the EVSE of the transaction in the asset model and its connector there;
// nil for what the asset model does not have. The EVSE id of a transaction is the id of
// the EVSE in the asset model for every OCPP version (for OCPP 1.6 it is the connector
// id). Which connector of the EVSE the transaction names depends on the OCPP version of
// the charge station (assets.ResolveConnector): without a known version the connector is
// not known.
func (g *Generator) evse(ctx context.Context, tx *store.Transaction, station *store.ChargeStation) (*store.AssetEvse, *store.AssetConnector, error) {
	if tx.EvseId == nil {
		return nil, nil, nil
	}
	var (
		evse      *store.AssetEvse
		connector *store.AssetConnector
		err       error
	)
	if version, known := ocppVersion(station); known && tx.ConnectorId != nil {
		connector, evse, err = assets.ResolveConnector(ctx, g.Assets, tx.ChargeStationId, version, *tx.EvseId, *tx.ConnectorId)
	} else {
		evse, err = g.Assets.LookupAssetEvseByOcpp(ctx, tx.ChargeStationId, *tx.EvseId)
	}
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		return nil, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("EVSE %d of %s: %w", *tx.EvseId, tx.ChargeStationId, err)
	}
	return evse, connector, nil
}

// ocppVersion returns the OCPP version that the charge station reported when it booted.
func ocppVersion(station *store.ChargeStation) (string, bool) {
	if station.Runtime == nil {
		return "", false
	}
	switch station.Runtime.OcppVersion {
	case "1.6":
		return string(transport.OcppVersion16), true
	case "2.0.1":
		return string(transport.OcppVersion201), true
	}
	return "", false
}

// token returns the token of the transaction as the CDR records it: the token of the org
// with the UID of the transaction or, when the token store has none (a charge station
// that accepts any token, or one that charged while it was offline), the UID with the
// type that follows from its OCPP type. The token group is the group of the org that the
// UID belongs to, also by its prefix. The token of an eMSP is recorded as the eMSP knows
// it, without a group.
func (g *Generator) token(ctx context.Context, tx *store.Transaction, orgId string) (store.CdrToken, error) {
	uid := tx.IdToken
	snapshot := store.CdrToken{Uid: uid, Type: unknownTokenType(tx.TokenType), ContractId: uid}
	if uid == "" {
		return snapshot, nil
	}
	if g.Tokens != nil {
		token, err := g.Tokens.LookupTokenForOrg(ctx, orgId, uid)
		switch {
		case errors.Is(err, store.ErrNotImplemented):
		case err != nil:
			return snapshot, fmt.Errorf("token %s: %w", uid, err)
		case token != nil:
			snapshot = store.CdrToken{
				Uid:         token.Uid,
				Type:        token.Type,
				ContractId:  token.ContractId,
				CountryCode: token.CountryCode,
				PartyId:     token.PartyId,
			}
			if snapshot.Type == "" {
				snapshot.Type = unknownTokenType(tx.TokenType)
			}
		case g.Roaming != nil:
			q := store.RoamingTokenQuery{OrgId: orgId, StationKey: tx.ChargeStationId, Uid: uid, TransactionId: tx.TransactionId}
			if tx.StartedAt != nil {
				q.At = *tx.StartedAt
			}
			if token := g.Roaming.FindRoamingToken(ctx, q); token != nil {
				return store.CdrToken{Uid: token.Uid, Type: token.Type, ContractId: token.ContractId,
					CountryCode: token.CountryCode, PartyId: token.PartyId}, nil
			}
		}
	}
	if g.Groups != nil {
		group, err := g.Groups.FindTokenGroupForUid(ctx, orgId, uid)
		switch {
		case errors.Is(err, store.ErrNotImplemented):
		case err != nil:
			return snapshot, fmt.Errorf("token group of %s: %w", uid, err)
		case group != nil:
			snapshot.TokenGroupId = &group.Id
		}
	}
	return snapshot, nil
}

// unknownTokenType returns the OCPI type of a token that the token store does not have,
// from the OCPP type that its transaction was stored with (the id tags of OCPP 1.6 are
// stored as ISO14443): what a driver holds against a reader is RFID, what the CSMS
// issued for an app is APP_USER, and anything else (an eMAID, a MAC address, no
// authorization) is OTHER.
func unknownTokenType(ocppType string) string {
	switch ocppType {
	case "ISO14443", "ISO15693", "KeyCode", "Local":
		return tokenTypeRfid
	case "Central":
		return tokenTypeAppUser
	}
	return tokenTypeOther
}

// authMethod returns how the session was authorised: by the charge station on its own
// when the transaction was reported as one that took place offline, by a command when a
// remote start began the transaction, and by asking the CSMS otherwise.
func (g *Generator) authMethod(ctx context.Context, tx *store.Transaction) (string, error) {
	if tx.Offline {
		return store.CdrAuthMethodWhitelist, nil
	}
	if g.Commands != nil {
		command, err := commands.RemoteStartOf(ctx, g.Commands, tx.ChargeStationId, tx.TransactionId)
		switch {
		case errors.Is(err, store.ErrNotImplemented):
		case err != nil:
			return "", err
		case command != nil:
			return store.CdrAuthMethodCommand, nil
		}
	}
	return store.CdrAuthMethodAuthRequest, nil
}

func (g *Generator) currency() string {
	if g.Currency != "" {
		return g.Currency
	}
	return DefaultCurrency
}

// createdEvent is the cdr.created event of a CDR, in the org of the CDR. Its actor is the
// actor of the context, else the manager: a CDR is not made by its charge station. Its
// time is the time at which it is emitted.
func createdEvent(cdr *store.Cdr) events.Event {
	return events.Event{
		Type:         events.TypeCdrCreated,
		OrgId:        cdr.OrgId,
		ResourceType: events.ResourceCdr,
		ResourceId:   cdr.Id,
		Data: events.CdrCreatedData{
			CdrId:             cdr.Id,
			OcpiId:            cdr.OcpiId,
			Revision:          cdr.Revision,
			FinancialType:     string(cdr.FinancialType),
			CreditReferenceId: cdr.CreditReferenceId,
			PartyRef:          cdr.PartyRef,
			CountryCode:       cdr.CountryCode,
			PartyId:           cdr.PartyId,
			StationKey:        cdr.StationKey,
			StationId:         events.StationId(cdr.StationKey),
			TransactionId:     cdr.TransactionId,
			LocationId:        cdr.LocationId,
			EvseUid:           cdr.EvseUid,
			StartDateTime:     cdr.StartDateTime.UTC(),
			EndDateTime:       cdr.EndDateTime.UTC(),
			Token: events.CdrToken{
				Uid:         cdr.Token.Uid,
				Type:        cdr.Token.Type,
				ContractId:  cdr.Token.ContractId,
				CountryCode: cdr.Token.CountryCode,
				PartyId:     cdr.Token.PartyId,
			},
			Currency:          cdr.Currency,
			TotalCost:         cdr.TotalCost,
			TotalEnergyKwh:    float64(cdr.TotalEnergyWh) / 1000,
			TotalParkingTimeH: math.Round(float64(cdr.TotalParkingS)/3600*10000) / 10000,
			Unpriced:          cdr.Unpriced,
		},
	}
}
