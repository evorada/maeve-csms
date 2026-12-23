// SPDX-License-Identifier: Apache-2.0

package tokens

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// realtimePause is how long a peer that did not answer is not asked again: every charge
// station that asks it waits for the timeout.
const realtimePause = 30 * time.Second

// ask asks the eMSP to authorize a token at the place now (POST .../authorize); to is nil
// when the hub is to find it. answered is false when there is no answer to go by: the
// peer cannot be asked, does not answer or fails. The answer is nil for a token that the
// eMSP does not know or does not want to be asked about.
func (a *Authorizer) ask(ctx context.Context, conn *store.OcpiConnection, p *place, to *store.OcpiPartyCode, uid string,
	tokenType v221.TokenType) (info *v221.AuthorizationInfo, answered bool) {
	base, ok := endpoint(conn)
	if !ok || a.isPaused(conn.Id) {
		return nil, false
	}
	req := peer.Request{Connection: conn, From: p.party, Module: v221.ModuleTokens, Method: http.MethodPost,
		URL:  strings.TrimSuffix(base, "/") + "/" + url.PathEscape(uid) + "/authorize?type=" + url.QueryEscape(string(tokenType)),
		Body: v221.LocationReferences{LocationId: p.loc.OcpiId}}
	if p.evse != nil {
		req.Body = v221.LocationReferences{LocationId: p.loc.OcpiId, EvseUids: []string{*p.evse}}
	}
	if to != nil {
		req.ToCountryCode, req.ToPartyId = to.CountryCode, to.PartyId
	}
	callCtx, cancel := context.WithTimeout(ctx, a.RealtimeTimeout)
	defer cancel()
	resp, err := a.Client.Do(callCtx, req)
	if err != nil && ctx.Err() != nil {
		// the manager stops: not a failure of the peer
		return nil, false
	}

	outcome := peer.Classify(resp, err)
	failure := ""
	switch outcome {
	case peer.Success:
		info = new(v221.AuthorizationInfo)
		if json.Unmarshal(resp.Envelope.Data, info) != nil || info.Allowed == "" {
			info, outcome, failure = nil, peer.Retryable, "the answer has no AuthorizationInfo object"
		}
	case peer.Unknown:
	default:
		failure = statusOf(resp, err)
	}
	if noAnswer(resp, err) {
		a.pause(conn.Id)
	}

	attrs := []any{"connection_id", conn.Id, "location_id", p.loc.Id, "outcome", outcome.String()}
	if to != nil {
		attrs = append(attrs, "emsp", to.CountryCode+to.PartyId)
	}
	var syncErr *string
	if failure != "" {
		text := "a real-time authorization failed: " + failure
		syncErr = &text
		slog.Warn("ocpi tokens: a real-time authorization failed", append(attrs, "err", failure)...)
	} else {
		allowed := v221.AllowedType("")
		if info != nil {
			allowed = info.Allowed
		}
		slog.Info("ocpi tokens: asked for a real-time authorization", append(attrs, "allowed", string(allowed))...)
	}
	if _, err := a.Store.RecordOcpiModuleSync(ctx, conn.Id, string(v221.ModuleTokens), store.OcpiSyncPush, a.Clock.Now(), syncErr); err != nil {
		slog.Error("ocpi tokens: record a real-time authorization", "connection_id", conn.Id, "err", err)
	}
	return info, outcome != peer.Retryable
}

// noAnswer reports whether the peer is down: it did not answer in time, or with HTTP 5xx.
func noAnswer(resp *peer.Response, err error) bool {
	var transport *peer.TransportError
	var protocol *peer.ProtocolError
	return errors.As(err, &transport) || (errors.As(err, &protocol) && protocol.HTTPStatus >= 500) ||
		(resp != nil && resp.HTTPStatus >= 500)
}

// statusOf says why a call failed without the message of the peer, which can name the
// token.
func statusOf(resp *peer.Response, err error) string {
	switch {
	case err != nil:
		return err.Error()
	case resp.Envelope != nil:
		return fmt.Sprintf("the peer answered HTTP %d with the OCPI status %d", resp.HTTPStatus, resp.Envelope.StatusCode)
	}
	return fmt.Sprintf("the peer answered HTTP %d without an OCPI answer", resp.HTTPStatus)
}

func (a *Authorizer) pause(connectionId string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.paused == nil {
		a.paused = map[string]time.Time{}
	}
	a.paused[connectionId] = a.Clock.Now().Add(realtimePause)
}

func (a *Authorizer) isPaused(connectionId string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	until, ok := a.paused[connectionId]
	if ok && !a.Clock.Now().Before(until) {
		delete(a.paused, connectionId)
		return false
	}
	return ok
}
