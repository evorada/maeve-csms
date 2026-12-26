// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/tokens"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// mountTokens serves the tokens module as RECEIVER.
func (s *Server) mountTokens(r chi.Router) {
	const path = "/" + string(v221.ModuleTokens) + "/{countryCode}/{partyId}/{tokenUid}"
	r.Get(path, s.getToken)
	r.Put(path, s.putToken)
	r.Patch(path, s.patchToken)
}

// tokenPath is the token that the URL of a request names.
type tokenPath struct {
	countryCode, partyId string // in capital letters
	uid                  string
	tokenType            v221.TokenType
	// owned says whether the token is one of the peer (hubs.Parties.OwnsParty).
	owned bool
}

// tokenPathOf reads the URL of a request; it answers and returns false when the module is
// disabled, the URL is not one of a token or the owner cannot be checked.
func (s *Server) tokenPathOf(w http.ResponseWriter, r *http.Request) (tokenPath, bool) {
	ctx := r.Context()
	conn := ConnectionFrom(ctx)
	if !s.moduleEnabled(w, conn, v221.ModuleTokens) {
		return tokenPath{}, false
	}
	p := tokenPath{countryCode: strings.ToUpper(chi.URLParam(r, "countryCode")), partyId: strings.ToUpper(chi.URLParam(r, "partyId")),
		uid: chi.URLParam(r, "tokenUid"), tokenType: v221.TokenType(r.URL.Query().Get("type"))}
	if r.URL.RawPath != "" {
		// chi matched the path as it was sent, so the uid is still escaped
		uid, err := url.PathUnescape(p.uid)
		if err != nil {
			v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "the token uid of the URL cannot be read")
			return tokenPath{}, false
		}
		p.uid = uid
	}
	switch p.tokenType {
	case "":
		p.tokenType = v221.TokenTypeRFID
	case v221.TokenTypeAdHocUser, v221.TokenTypeAppUser, v221.TokenTypeOther, v221.TokenTypeRFID:
	default:
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "unknown token type")
		return tokenPath{}, false
	}
	country, party := PeerPartyFrom(ctx)
	var err error
	p.owned, err = s.hubs.OwnsParty(ctx, conn, store.OcpiPartyCode{CountryCode: country, PartyId: party},
		store.OcpiPartyCode{CountryCode: p.countryCode, PartyId: p.partyId})
	if err != nil {
		s.internalError(w, r, "check the party of a token", err)
		return tokenPath{}, false
	}
	return p, true
}

func (s *Server) unknownToken(w http.ResponseWriter) {
	v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusUnknownToken, "Unknown token")
}

// getToken answers a token as the peer sent it.
func (s *Server) getToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := s.tokenPathOf(w, r)
	if !ok {
		return
	}
	if !p.owned {
		s.unknownToken(w)
		return
	}
	stored, err := s.deps.Tokens.GetOcpiToken(ctx, PartyFrom(ctx).Id, p.countryCode, p.partyId, p.uid, string(p.tokenType))
	if err != nil {
		s.internalError(w, r, "read a token", err)
		return
	}
	if stored == nil {
		s.unknownToken(w)
		return
	}
	token, err := tokens.ToOcpi(stored)
	if err != nil {
		s.internalError(w, r, "read a token", err)
		return
	}
	v221.WriteData(w, s.now(), token)
	s.recordServed(ctx, ConnectionFrom(ctx), v221.ModuleTokens)
}

// putToken stores a token of the peer. One that is older than the stored one changes
// nothing and is answered as a success: the peer has nothing to send again.
func (s *Server) putToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := s.tokenPathOf(w, r)
	if !ok {
		return
	}
	if !p.owned {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "the token is not one of this party")
		return
	}
	var body json.RawMessage
	if !s.decodeJSON(w, r, &body) {
		return
	}
	token, err := tokens.Decode(body)
	if err != nil {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "the body: "+err.Error())
		return
	}
	if !p.names(token.CountryCode, token.PartyId, token.Uid, token.Type) {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "country_code, party_id, uid and type must be those of the URL (type is RFID when the URL has none)")
		return
	}
	stored, err := tokens.FromPeer(ConnectionFrom(ctx), token)
	if err != nil {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, err.Error())
		return
	}
	if _, err := s.deps.Tokens.UpsertOcpiToken(ctx, stored); err != nil {
		s.internalError(w, r, "store a token", err)
		return
	}
	v221.WriteData(w, s.now(), nil)
	s.recordServed(ctx, ConnectionFrom(ctx), v221.ModuleTokens)
}

// names reports whether the token is the one of the URL; OCPI ids are compared without
// regard to case.
func (p tokenPath) names(countryCode, partyId, uid string, tokenType v221.TokenType) bool {
	return strings.EqualFold(countryCode, p.countryCode) && strings.EqualFold(partyId, p.partyId) &&
		strings.EqualFold(uid, p.uid) && tokenType == p.tokenType
}

// errUnknownToken and invalidPatch end the store transaction of a PATCH.
var errUnknownToken = errors.New("unknown token")

type invalidPatch struct{ message string }

func (e invalidPatch) Error() string { return e.message }

// patchToken changes the fields of the body in a stored token. A body that is not valid
// changes nothing.
func (s *Server) patchToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := s.tokenPathOf(w, r)
	if !ok {
		return
	}
	if !p.owned {
		s.unknownToken(w)
		return
	}
	var fields map[string]json.RawMessage
	if !s.decodeJSON(w, r, &fields) {
		return
	}
	conn := ConnectionFrom(ctx)
	err := s.deps.Tx.RunInTx(ctx, func(ctx context.Context) error {
		stored, err := s.deps.Tokens.LockOcpiToken(ctx, conn.Id, conn.PartyRef, p.countryCode, p.partyId, p.uid, string(p.tokenType))
		if err != nil {
			return err
		}
		if stored == nil {
			return errUnknownToken
		}
		token, err := tokens.ToOcpi(stored)
		if err != nil {
			return err
		}
		if err := patchToken(token, fields); err != nil {
			return invalidPatch{err.Error()}
		}
		patched, err := tokens.FromPeer(conn, token)
		if err != nil {
			return invalidPatch{err.Error()}
		}
		_, err = s.deps.Tokens.UpsertOcpiToken(ctx, patched)
		return err
	})
	var invalid invalidPatch
	switch {
	case errors.Is(err, errUnknownToken):
		s.unknownToken(w)
	case errors.As(err, &invalid):
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, invalid.message)
	case err != nil:
		s.internalError(w, r, "change a token", err)
	default:
		v221.WriteData(w, s.now(), nil)
		s.recordServed(ctx, conn, v221.ModuleTokens)
	}
}

// patchToken sets the fields in the token. The error names a field, never its value.
func patchToken(token *v221.Token, fields map[string]json.RawMessage) error {
	required := map[string]any{
		"contract_id": &token.ContractId, "issuer": &token.Issuer, "valid": &token.Valid, "whitelist": &token.Whitelist,
		"last_updated": &token.LastUpdated,
	}
	optional := map[string]any{
		"visual_number": &token.VisualNumber, "group_id": &token.GroupId, "language": &token.Language,
		"default_profile_type": &token.DefaultProfileType, "energy_contract": &token.EnergyContract,
	}
	key := map[string]string{
		"country_code": token.CountryCode, "party_id": token.PartyId, "uid": token.Uid, "type": string(token.Type),
	}
	if _, ok := fields["last_updated"]; !ok {
		return errors.New("last_updated is missing")
	}
	// an object replaces the old one, it is not merged into it
	if _, ok := fields["energy_contract"]; ok {
		token.EnergyContract = nil
	}
	for name, raw := range fields {
		isNull := string(raw) == "null"
		if into, ok := required[name]; ok {
			if isNull || json.Unmarshal(raw, into) != nil {
				return errors.New(name + " is not valid")
			}
			continue
		}
		if into, ok := optional[name]; ok {
			if json.Unmarshal(raw, into) != nil {
				return errors.New(name + " is not valid")
			}
			continue
		}
		want, ok := key[name]
		var value string
		switch {
		case !ok:
			return errors.New("a Token has no field " + name)
		case isNull, json.Unmarshal(raw, &value) != nil, !strings.EqualFold(value, want):
			return errors.New(name + " cannot be changed")
		}
	}
	return nil
}
