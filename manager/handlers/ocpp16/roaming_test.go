// SPDX-License-Identifier: Apache-2.0

package ocpp16_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const roamingIdTag = "04C1D2E3"

// roamingStub knows the idTag roamingIdTag of an eMSP and records what it is asked.
type roamingStub struct {
	info  ocpp201.IdTokenInfoType
	asked []services.RoamingRequest
}

func (r *roamingStub) AuthorizeRoaming(_ context.Context, req services.RoamingRequest) *ocpp201.IdTokenInfoType {
	r.asked = append(r.asked, req)
	info := r.info
	return &info
}

func (r *roamingStub) FindRoamingToken(_ context.Context, q store.RoamingTokenQuery) *store.RoamingToken {
	if q.Uid != roamingIdTag {
		return nil
	}
	return &store.RoamingToken{Uid: q.Uid}
}

// The transaction of an idTag that its eMSP refuses is stored as the one of any other
// idTag that is refused: the charge station started it.
func TestStartTransactionOfAnIdTagOfAnEmsp(t *testing.T) {
	expiry := string(rulesNow)
	for name, tc := range map[string]struct {
		info  ocpp201.IdTokenInfoType
		want  types.StartTransactionResponseJsonIdTagInfoStatus
		group *string
	}{
		"accepted": {ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeAccepted, CacheExpiryDateTime: &expiry,
			GroupIdToken: &ocpp201.IdTokenType{IdToken: "FLEET-6789-123456789"}}, types.StartTransactionResponseJsonIdTagInfoStatusAccepted, ptr("FLEET-6789-123456789")},
		"accepted, with a group that does not fit": {ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeAccepted, CacheExpiryDateTime: &expiry,
			GroupIdToken: &ocpp201.IdTokenType{IdToken: "FLEET-6789-1234567890"}}, types.StartTransactionResponseJsonIdTagInfoStatusAccepted, nil},
		"blocked": {ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeBlocked, CacheExpiryDateTime: &expiry},
			types.StartTransactionResponseJsonIdTagInfoStatusBlocked, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRulesFixture(t)
			// a group of the org whose prefix is that of the idTag
			prefixes := &store.TokenGroup{OrgId: rulesOrg, Name: "Prefixes", PrefixMatch: true}
			require.NoError(t, f.engine.CreateTokenGroup(f.ctx, prefixes))
			tok := rfidToken("04C1")
			tok.OrgId = rulesOrg
			require.NoError(t, f.engine.SetToken(f.ctx, tok))
			require.NoError(t, f.engine.SetTokenGroup(f.ctx, rulesOrg, "04C1", &prefixes.Id))
			stub := &roamingStub{info: tc.info}
			f.start.Roaming = stub

			resp := f.startTransaction(roamingIdTag, 0)

			assert.Equal(t, tc.want, resp.IdTagInfo.Status)
			assert.Equal(t, &expiry, resp.IdTagInfo.ExpiryDate)
			assert.Equal(t, tc.group, resp.IdTagInfo.ParentIdTag)
			require.Len(t, stub.asked, 1)
			assert.Equal(t, sessionrules.StageStartTransaction, stub.asked[0].Stage)
			assert.Equal(t, ptr(1), stub.asked[0].EvseId)
			tx, err := f.engine.FindTransaction(f.ctx, rulesStation, types.ConvertToUUID(resp.TransactionId))
			require.NoError(t, err)
			require.NotNil(t, tx)
			assert.Nil(t, tx.TokenGroupId, "the idTag of an eMSP is in no token group")
		})
	}
}
