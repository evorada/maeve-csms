// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const roamingUid = "04C1D2E3"

// roamingStub knows the token roamingUid of an eMSP and records what it is asked.
type roamingStub struct {
	status types.AuthorizationStatusEnumType
	asked  []services.RoamingRequest
}

func (r *roamingStub) AuthorizeRoaming(_ context.Context, req services.RoamingRequest) *types.IdTokenInfoType {
	r.asked = append(r.asked, req)
	return &types.IdTokenInfoType{Status: r.status, PersonalMessage: utf8Message("from the eMSP", nil)}
}

func (r *roamingStub) FindRoamingToken(_ context.Context, q store.RoamingTokenQuery) *store.RoamingToken {
	if !strings.EqualFold(q.Uid, roamingUid) {
		return nil
	}
	return &store.RoamingToken{Uid: roamingUid, Language: makePtr("nl")}
}

func withRoaming(f *tariffFixture, status types.AuthorizationStatusEnumType) *roamingStub {
	stub := &roamingStub{status: status}
	f.handler.TokenAuthService.(*services.OcppTokenAuthService).Roaming = stub
	f.handler.Roaming = stub
	return stub
}

// Only a token that is presented to charge is one to ask the eMSP about: not one that the
// station sends again with a later event, in an event that it sends again, or to stop.
func TestTheEmspIsAskedOnceForATransaction(t *testing.T) {
	f := newTariffFixture(t)
	stub := withRoaming(f, types.AuthorizationStatusEnumTypeAccepted)
	send := func(kind types.TransactionEventEnumType, uid string, seqNo int) services.RoamingRequest {
		t.Helper()
		stub.asked = nil
		event := transactionEvent(kind, "tx-1", uid, 1, 1)
		event.SeqNo = seqNo
		resp, err := f.handler.HandleCall(context.Background(), tariffStation, event)
		require.NoError(t, err)
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, resp.(*types.TransactionEventResponseJson).IdTokenInfo.Status)
		require.Len(t, stub.asked, 1)
		return stub.asked[0]
	}

	first := send(types.TransactionEventEnumTypeStarted, roamingUid, 0)
	assert.Equal(t, sessionrules.StageStartTransaction, first.Stage)
	assert.Equal(t, makePtr(1), first.EvseId)
	assert.Empty(t, first.TransactionId, "the token is to start a transaction")

	assert.Equal(t, "tx-1", send(types.TransactionEventEnumTypeStarted, roamingUid, 0).TransactionId, "the event again")
	assert.Equal(t, "tx-1", send(types.TransactionEventEnumTypeUpdated, strings.ToLower(roamingUid), 1).TransactionId, "the token again")
	assert.Empty(t, send(types.TransactionEventEnumTypeUpdated, "04FFFFFF", 2).TransactionId, "another token")
	last := send(types.TransactionEventEnumTypeEnded, "04FFFFFF", 3)
	assert.Equal(t, "tx-1", last.TransactionId, "a token that stops")
	assert.Empty(t, last.Stage)
}

// The driver sees why the eMSP refused the token, and the tariff in its language when the
// token is accepted.
func TestTheTextsForATokenOfAnEmsp(t *testing.T) {
	f := newTariffFixture(t)
	display := withTariffDisplay(f)
	v := tariffVersion(3000)
	v.AltText = []store.DisplayText{{Language: "en", Text: "30 cents a kWh"}, {Language: "nl", Text: "30 cent per kWh"}}
	require.NoError(t, f.engine.AddTariffVersion(context.Background(), f.regular.Id, 1, v))

	stub := withRoaming(f, types.AuthorizationStatusEnumTypeNoCredit)
	display.Roaming = stub
	info := f.authorize(t, roamingUid)
	assert.Equal(t, types.AuthorizationStatusEnumTypeNoCredit, info.Status)
	assert.Equal(t, "from the eMSP", info.PersonalMessage.Content)

	stub.status = types.AuthorizationStatusEnumTypeAccepted
	info = f.authorize(t, roamingUid)
	assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, info.Status)
	assert.Equal(t, utf8Message("30 cent per kWh", makePtr("nl")), info.PersonalMessage)
}
