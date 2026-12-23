// SPDX-License-Identifier: Apache-2.0

package tokens

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/sessions"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// maxMessageLength and maxLanguageLength are those of an OCPP 2.0.1 MessageContent.
	maxMessageLength  = 512
	maxLanguageLength = 8
)

// Authorizer authorizes the tokens of the eMSPs at the charge stations: with what was
// authorized there a moment ago, with the tokens that the eMSPs sent, and by asking the
// eMSP. It records what it accepts, so that the session goes to the eMSP. The state of
// the tenant plays no part, unless its data is being deleted. It must not be copied after
// first use.
type Authorizer struct {
	Client *peer.Client
	Store  store.Engine
	Clock  clock.PassiveClock
	// TTL is how long after its authorization a token can start a session.
	TTL time.Duration
	// RealtimeTimeout is the most time that an eMSP has for its answer: the charge station
	// waits, and with it every station whose messages the same worker handles.
	RealtimeTimeout time.Duration
	// HubFallback asks the hub of the party about a token that no eMSP sent.
	HubFallback bool

	mu     sync.Mutex
	paused map[string]time.Time // connection id: not asked until then
}

var (
	_ services.RoamingAuthorizer = (*Authorizer)(nil)
	_ sessions.TokenResolver     = (*Authorizer)(nil)
)

// place is where a token is presented.
type place struct {
	loc   *store.AssetLocation
	party *store.OcpiTenantParty // our party of the location; set by authorize only
	evse  *string                // the uid of the EVSE; nil when the station did not name it
	evses []string               // the uids of the EVSEs that it can be
}

// AuthorizeRoaming authorizes a token that the token store does not know. An error of our
// side is logged and the token counts as unknown: it never fails the message.
func (a *Authorizer) AuthorizeRoaming(ctx context.Context, req services.RoamingRequest) *ocpp201.IdTokenInfoType {
	if !isUid(req.Token.IdToken) {
		return nil
	}
	info, err := a.authorize(ctx, req)
	if err != nil {
		slog.Error("ocpi tokens: a token could not be authorized, it counts as unknown", "station_key", req.ChargeStationId, "err", err)
		return nil
	}
	return info
}

func (a *Authorizer) authorize(ctx context.Context, req services.RoamingRequest) (*ocpp201.IdTokenInfoType, error) {
	asks := req.Stage != "" && req.TransactionId == ""
	if !asks {
		token, err := a.ofTransaction(ctx, req)
		if token != nil || err != nil {
			return a.accepted(token, nil), err
		}
	}

	p, err := a.place(ctx, req.OrgId, req.ChargeStationId, req.EvseId)
	if p == nil || err != nil {
		return nil, err
	}
	tenant, err := a.Store.GetTenant(ctx, req.OrgId)
	if tenant == nil || tenant.Status.Purged() || err != nil {
		return nil, err
	}
	p.party, err = a.Store.GetOcpiTenantParty(ctx, p.loc.PartyRef)
	if p.party == nil || p.party.OrgId != req.OrgId || p.party.Status != store.OcpiTenantPartyStatusActive || err != nil {
		return nil, err
	}

	if asks {
		pending, connectionId, err := a.recorded(ctx, store.RoamingTokenQuery{OrgId: req.OrgId, StationKey: req.ChargeStationId, Uid: req.Token.IdToken})
		if err != nil {
			return nil, err
		}
		if pending != nil {
			conn, err := a.connected(ctx, connectionId)
			if err != nil {
				return nil, err
			}
			if conn != nil && conn.PartyRef == p.party.Id {
				return a.accepted(pending, nil), nil
			}
		}
	}

	stored, conn, err := a.sent(ctx, p.party.Id, req.Token.IdToken)
	switch {
	case err != nil:
		return nil, err
	case stored != nil:
		return a.known(ctx, req, p, stored, conn, asks)
	case asks && a.HubFallback && !req.AnyTokenAccepted:
		return a.unknown(ctx, req, p)
	}
	return nil, nil
}

// ofTransaction is the token of a session that runs, or of an authorization that was
// valid when it started; nil when nobody authorized it.
func (a *Authorizer) ofTransaction(ctx context.Context, req services.RoamingRequest) (*v221.Token, error) {
	q := store.RoamingTokenQuery{OrgId: req.OrgId, StationKey: req.ChargeStationId, Uid: req.Token.IdToken, TransactionId: req.TransactionId}
	if q.TransactionId != "" {
		tx, err := a.Store.FindTransactionSummary(ctx, q.StationKey, q.TransactionId)
		if err != nil {
			return nil, fmt.Errorf("read the transaction %s: %w", q.TransactionId, err)
		}
		if tx != nil && tx.StartedAt != nil {
			q.At = *tx.StartedAt
		}
	}
	token, _, err := a.recorded(ctx, q)
	return token, err
}

// known answers for a token that an eMSP sent.
func (a *Authorizer) known(ctx context.Context, req services.RoamingRequest, p *place, stored *store.OcpiToken,
	conn *store.OcpiConnection, asks bool) (*ocpp201.IdTokenInfoType, error) {
	token, err := ToOcpi(stored)
	if err != nil {
		return nil, err
	}
	listed := token.Whitelist == v221.WhitelistAlways || token.Whitelist == v221.WhitelistAllowed
	switch {
	case !token.Valid:
		return a.answer(ocpp201.AuthorizationStatusEnumTypeInvalid, nil), nil
	case !render.Visible(conn, p.loc):
		// its eMSP does not know the location, and may refuse the CDR
		return a.answer(ocpp201.AuthorizationStatusEnumTypeNotAtThisLocation, nil), nil
	case !asks && !listed:
		return a.answer(ocpp201.AuthorizationStatusEnumTypeInvalid, nil), nil
	case !asks:
		return a.accepted(token, nil), nil
	case !listed:
		to := &store.OcpiPartyCode{CountryCode: token.CountryCode, PartyId: token.PartyId}
		info, answered := a.ask(ctx, conn, p, to, token.Uid, token.Type)
		if answered {
			return a.realtime(ctx, req, p, conn, token, info), nil
		}
		if token.Whitelist != v221.WhitelistAllowedOffline {
			return a.answer(ocpp201.AuthorizationStatusEnumTypeInvalid, nil), nil
		}
	}
	// the attribution finds a token on a whitelist without the authorization too
	if err := a.record(ctx, req, p, conn, token, store.OcpiAuthMethodWhitelist, nil); err != nil {
		slog.Error("ocpi tokens: the authorization of a whitelisted token was not stored", "station_key", req.ChargeStationId,
			"connection_id", conn.Id, "err", err)
	}
	return a.accepted(token, nil), nil
}

// unknown asks the hub of the party about a token that no eMSP sent; nil without a hub.
func (a *Authorizer) unknown(ctx context.Context, req services.RoamingRequest, p *place) (*ocpp201.IdTokenInfoType, error) {
	conns, err := a.Store.ListOcpiConnections(ctx, store.OcpiConnectionFilter{OrgId: req.OrgId, PartyRef: &p.party.Id,
		Statuses: []store.OcpiConnectionStatus{store.OcpiConnectionStatusConnected}})
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(conns, func(c *store.OcpiConnection) bool {
		return c.Kind == store.OcpiConnectionKindHub && Offered(c) && render.Visible(c, p.loc)
	})
	if i < 0 {
		return nil, nil
	}
	// without a recipient: the hub finds the eMSP of the token
	info, answered := a.ask(ctx, conns[i], p, nil, req.Token.IdToken, tokenType(req.Token.Type))
	if !answered {
		return a.answer(ocpp201.AuthorizationStatusEnumTypeInvalid, nil), nil
	}
	return a.realtime(ctx, req, p, conns[i], nil, info), nil
}

// realtime is the answer of the eMSP for the charge station; info is nil for a token that
// it does not know, and stored for one that no eMSP sent. A token that may charge is
// accepted only once its authorization is stored: nobody would get the session without.
func (a *Authorizer) realtime(ctx context.Context, req services.RoamingRequest, p *place, conn *store.OcpiConnection,
	stored *v221.Token, info *v221.AuthorizationInfo) *ocpp201.IdTokenInfoType {
	if info == nil {
		return a.answer(ocpp201.AuthorizationStatusEnumTypeInvalid, nil)
	}
	switch info.Allowed {
	case v221.AllowedTypeAllowed:
	case v221.AllowedTypeBlocked:
		return a.answer(ocpp201.AuthorizationStatusEnumTypeBlocked, info.Info)
	case v221.AllowedTypeExpired:
		return a.answer(ocpp201.AuthorizationStatusEnumTypeExpired, info.Info)
	case v221.AllowedTypeNoCredit:
		return a.answer(ocpp201.AuthorizationStatusEnumTypeNoCredit, info.Info)
	case v221.AllowedTypeNotAllowed:
		return a.answer(ocpp201.AuthorizationStatusEnumTypeNotAtThisLocation, info.Info)
	default:
		return a.answer(ocpp201.AuthorizationStatusEnumTypeInvalid, info.Info)
	}
	if at := info.Location; at != nil && len(at.EvseUids) > 0 && !slices.ContainsFunc(at.EvseUids, func(uid string) bool {
		return slices.ContainsFunc(p.evses, func(own string) bool { return strings.EqualFold(own, uid) })
	}) {
		return a.answer(ocpp201.AuthorizationStatusEnumTypeNotAtThisLocation, info.Info)
	}

	token := returnedToken(conn, req.Token.IdToken, stored, &info.Token)
	if token == nil {
		slog.Warn("ocpi tokens: a hub allowed a token without saying whose it is, it is refused", "station_key", req.ChargeStationId,
			"connection_id", conn.Id)
		return a.answer(ocpp201.AuthorizationStatusEnumTypeInvalid, nil)
	}
	reference := info.AuthorizationReference
	if reference != nil && *reference == "" {
		reference = nil
	}
	if err := a.record(ctx, req, p, conn, token, store.OcpiAuthMethodAuthRequest, reference); err != nil {
		slog.Error("ocpi tokens: the authorization of an eMSP was not stored, the token is refused", "station_key", req.ChargeStationId,
			"connection_id", conn.Id, "emsp", token.CountryCode+token.PartyId, "err", err)
		return a.answer(ocpp201.AuthorizationStatusEnumTypeInvalid, nil)
	}
	return a.accepted(token, info.Info)
}

// returnedToken is the token that an eMSP allowed: the one of its answer when that is the
// token that was asked about, else the one that it sent before.
func returnedToken(conn *store.OcpiConnection, uid string, stored, returned *v221.Token) *v221.Token {
	valid, err := FromPeer(conn, returned)
	if err != nil || !strings.EqualFold(returned.Uid, uid) ||
		(stored != nil && (valid.CountryCode != stored.CountryCode || valid.PartyId != stored.PartyId)) {
		return stored
	}
	token := *returned
	token.CountryCode, token.PartyId = valid.CountryCode, valid.PartyId
	return &token
}

// record stores the authorization of the token at the place.
func (a *Authorizer) record(ctx context.Context, req services.RoamingRequest, p *place, conn *store.OcpiConnection, token *v221.Token,
	method store.OcpiAuthMethod, reference *string) error {
	data, err := json.Marshal(token)
	if err != nil {
		return err
	}
	return a.Store.CreateOcpiAuthorization(ctx, &store.OcpiAuthorization{
		Id: uuid.NewString(), OrgId: req.OrgId, PartyRef: p.party.Id, ConnectionId: conn.Id,
		AuthMethod: method, AuthorizationReference: reference, Token: data, TokenUid: req.Token.IdToken,
		EmspCountryCode: token.CountryCode, EmspPartyId: token.PartyId,
		StationKey: req.ChargeStationId, LocationId: p.loc.OcpiId, EvseUid: p.evse, ExpiresAt: a.Clock.Now().Add(a.TTL),
	})
}

// answer is the status for the charge station, which must not keep it, with the text of
// the eMSP for the driver.
func (a *Authorizer) answer(status ocpp201.AuthorizationStatusEnumType, text *v221.DisplayText) *ocpp201.IdTokenInfoType {
	now := a.Clock.Now().UTC().Format(time.RFC3339)
	info := &ocpp201.IdTokenInfoType{Status: status, CacheExpiryDateTime: &now}
	if text != nil && text.Text != "" {
		content := []rune(text.Text)
		message := &ocpp201.MessageContentType{Content: string(content[:min(len(content), maxMessageLength)]), Format: ocpp201.MessageFormatEnumTypeUTF8}
		if language := text.Language; language != "" && len(language) <= maxLanguageLength {
			message.Language = &language
		}
		info.PersonalMessage = message
	}
	return info
}

// accepted is the answer for a token that may charge; nil for no token. A charge station
// may keep only a token that is always allowed.
func (a *Authorizer) accepted(token *v221.Token, text *v221.DisplayText) *ocpp201.IdTokenInfoType {
	if token == nil {
		return nil
	}
	info := a.answer(ocpp201.AuthorizationStatusEnumTypeAccepted, text)
	if token.Whitelist == v221.WhitelistAlways {
		info.CacheExpiryDateTime = nil
	}
	if token.GroupId != nil && *token.GroupId != "" {
		info.GroupIdToken = &ocpp201.IdTokenType{IdToken: *token.GroupId, Type: ocpp201.IdTokenEnumTypeCentral}
	}
	return info
}

// FindRoamingToken finds the token of a session of an eMSP (store.RoamingTokenFinder):
// the one that its session or its authorization has, else the one that attributes it.
func (a *Authorizer) FindRoamingToken(ctx context.Context, q store.RoamingTokenQuery) *store.RoamingToken {
	if q.OrgId == "" || !isUid(q.Uid) {
		return nil
	}
	token, conn, err := a.find(ctx, q)
	if err != nil {
		slog.Error("ocpi tokens: a token could not be looked up, it counts as unknown", "station_key", q.StationKey, "err", err)
		return nil
	}
	if token == nil {
		return nil
	}
	return &store.RoamingToken{
		Uid: token.Uid, Type: string(token.Type), ContractId: token.ContractId, CountryCode: token.CountryCode, PartyId: token.PartyId,
		Language: token.Language, AdHoc: conn != nil && render.Adhoc(conn),
	}
}

func (a *Authorizer) find(ctx context.Context, q store.RoamingTokenQuery) (*v221.Token, *store.OcpiConnection, error) {
	if local, err := a.Store.LookupTokenForOrg(ctx, q.OrgId, q.Uid); local != nil || err != nil {
		return nil, nil, err
	}
	token, connectionId, err := a.recorded(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	if token != nil {
		conn, err := a.Store.GetOcpiConnection(ctx, connectionId)
		return token, conn, err
	}
	p, err := a.place(ctx, q.OrgId, q.StationKey, nil)
	if p == nil || err != nil {
		return nil, nil, err
	}
	token, conn, err := a.vouched(ctx, p.loc.PartyRef, q.Uid)
	if token == nil || err != nil || !render.Visible(conn, p.loc) {
		return nil, nil, err
	}
	return token, conn, nil
}

// ResolveOcpiToken is the token that attributes a session without an authorization to its
// eMSP (sessions.TokenResolver): one that the eMSP sent for the party, that is valid, and
// that the eMSP does not want to be asked about every time.
func (a *Authorizer) ResolveOcpiToken(ctx context.Context, partyRef, uid string) (*v221.Token, *store.OcpiConnection, error) {
	if !isUid(uid) {
		return nil, nil, nil
	}
	token, conn, err := a.vouched(ctx, partyRef, uid)
	if token == nil || err != nil {
		return nil, nil, err
	}
	if local, err := a.Store.LookupTokenForOrg(ctx, conn.OrgId, uid); local != nil || err != nil {
		return nil, nil, err
	}
	return token, conn, nil
}

func (a *Authorizer) vouched(ctx context.Context, partyRef, uid string) (*v221.Token, *store.OcpiConnection, error) {
	stored, conn, err := a.sent(ctx, partyRef, uid)
	if stored == nil || err != nil || !stored.Valid || stored.Whitelist == string(v221.WhitelistNever) {
		return nil, nil, err
	}
	token, err := ToOcpi(stored)
	return token, conn, err
}

// recorded is the token of the session of the transaction, else of the authorization that
// was valid at the time, with its connection. It reads from the primary: the charge
// station starts a transaction right after its Authorize.
func (a *Authorizer) recorded(ctx context.Context, q store.RoamingTokenQuery) (token *v221.Token, connectionId string, err error) {
	at := a.Clock.Now()
	if !q.At.IsZero() && q.At.Before(at) {
		at = q.At
	}
	err = a.Store.RunInTx(ctx, func(ctx context.Context) error {
		token, connectionId = nil, ""
		if q.TransactionId != "" {
			rec, err := a.Store.LookupOcpiSessionByTransaction(ctx, q.StationKey, q.TransactionId)
			if err != nil {
				return err
			}
			if rec != nil && rec.OrgId == q.OrgId {
				var session v221.Session
				if err := json.Unmarshal(rec.Data, &session); err != nil {
					return fmt.Errorf("decode the OCPI session %s: %w", rec.Id, err)
				}
				// a station that got the idTag from a command may only know the alias of the uid
				if t := session.CdrToken; strings.EqualFold(t.Uid, q.Uid) || strings.EqualFold(IdTag(t.Uid), q.Uid) {
					token = &v221.Token{CountryCode: t.CountryCode, PartyId: t.PartyId, Uid: t.Uid, Type: t.Type, ContractId: t.ContractId}
					connectionId = rec.ConnectionId
					return nil
				}
			}
		}
		auth, err := a.Store.FindOcpiAuthorization(ctx, q.OrgId, q.StationKey, q.Uid, at)
		if auth == nil || err != nil {
			return err
		}
		token, err = sessions.AuthorizedToken(auth)
		connectionId = auth.ConnectionId
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return token, connectionId, nil
}

// sent is the newest token with the uid that an eMSP sent for the party on a connection
// that is connected, with the connection.
func (a *Authorizer) sent(ctx context.Context, partyRef, uid string) (*store.OcpiToken, *store.OcpiConnection, error) {
	stored, err := a.Store.FindOcpiTokensByUid(ctx, partyRef, uid)
	if err != nil {
		return nil, nil, err
	}
	for _, token := range stored {
		if conn, err := a.connected(ctx, token.ConnectionId); conn != nil || err != nil {
			return token, conn, err
		}
	}
	return nil, nil, nil
}

// connected is the connection; nil unless its registration is done and not suspended.
func (a *Authorizer) connected(ctx context.Context, id string) (*store.OcpiConnection, error) {
	conn, err := a.Store.GetOcpiConnection(ctx, id)
	if conn == nil || err != nil || conn.Status != store.OcpiConnectionStatusConnected {
		return nil, err
	}
	return conn, nil
}

// place is the location of the EVSE, or of the charge station (its EVSEs are at one
// location); nil when the EVSE is not at a location of the org, whose sessions no eMSP
// gets.
func (a *Authorizer) place(ctx context.Context, orgId, stationKey string, evseId *int) (*place, error) {
	evses, err := a.Store.ListAssetEvsesForStation(ctx, stationKey)
	if err != nil {
		return nil, err
	}
	p := &place{}
	locationId := ""
	for _, evse := range evses {
		if evse.OrgId != orgId || len(evse.Connectors) == 0 || (evseId != nil && evse.OcppEvseId != *evseId) {
			continue
		}
		if locationId == "" {
			locationId = evse.LocationId
		}
		p.evses = append(p.evses, evse.Id)
	}
	if locationId == "" {
		return nil, nil
	}
	if evseId != nil {
		p.evse = &p.evses[0]
	}
	p.loc, err = a.Store.LookupAssetLocation(ctx, locationId)
	if p.loc == nil || p.loc.OrgId != orgId || err != nil {
		return nil, err
	}
	return p, nil
}

// isUid reports whether the token has a uid that an OCPI token can have, and that names
// one in a URL.
func isUid(uid string) bool {
	return uid != "" && uid != "." && uid != ".." && utf8.ValidString(uid) && utf8.RuneCountInString(uid) <= store.MaxOcpiTokenUidLength
}

// tokenType is the OCPI type of a token of a charge station that no eMSP sent.
func tokenType(t ocpp201.IdTokenEnumType) v221.TokenType {
	switch t {
	case ocpp201.IdTokenEnumTypeISO14443, ocpp201.IdTokenEnumTypeISO15693:
		return v221.TokenTypeRFID
	case ocpp201.IdTokenEnumTypeCentral:
		return v221.TokenTypeAppUser
	}
	return v221.TokenTypeOther
}
