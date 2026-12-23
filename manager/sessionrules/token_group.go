// SPDX-License-Identifier: Apache-2.0

package sessionrules

import (
	"context"
	"errors"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/privacy"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TokenGroupFinder finds the token group that a presented token UID belongs to
// (store.TokenGroupStore).
type TokenGroupFinder interface {
	FindTokenGroupForUid(ctx context.Context, orgId, uid string) (*store.TokenGroup, error)
}

// LocalTokenGroups gives the groups for the token of a transaction: the token of an eMSP
// is in none, also when a prefix of a group matches its uid. A nil roaming knows none.
func LocalTokenGroups(groups TokenGroupFinder, roaming store.RoamingTokenFinder, stationKey, transactionId string) TokenGroupFinder {
	if roaming == nil {
		return groups
	}
	return localTokenGroups{groups, roaming, stationKey, transactionId}
}

type localTokenGroups struct {
	TokenGroupFinder
	roaming                   store.RoamingTokenFinder
	stationKey, transactionId string
}

func (g localTokenGroups) FindTokenGroupForUid(ctx context.Context, orgId, uid string) (*store.TokenGroup, error) {
	group, err := g.TokenGroupFinder.FindTokenGroupForUid(ctx, orgId, uid)
	if err != nil || group == nil {
		return group, err
	}
	if g.roaming.FindRoamingToken(ctx, store.RoamingTokenQuery{OrgId: orgId, StationKey: g.stationKey, Uid: uid, TransactionId: g.transactionId}) != nil {
		return nil, nil
	}
	return group, nil
}

// TransactionDetailsWriter writes details of a transaction (store.TransactionStore).
type TransactionDetailsWriter interface {
	UpdateTransactionDetails(ctx context.Context, chargeStationId, transactionId string, details *store.TransactionDetails) error
}

// TokenGroupOf returns the id of the token group of the org that the UID belongs to, by
// the rules of store.TokenGroupStore.FindTokenGroupForUid (the group of the token with
// the UID, else the group of the longest prefix): the lookup of the tariffs and the CDRs
// too. It returns "" when the UID is in no group, for an empty org or UID, and for a
// store without token groups.
func TokenGroupOf(ctx context.Context, groups TokenGroupFinder, orgId, uid string) (string, error) {
	if groups == nil || orgId == "" || uid == "" {
		return "", nil
	}
	group, err := groups.FindTokenGroupForUid(ctx, orgId, uid)
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("token group of %s in org %s: %w", privacy.MaskTokenValue(uid), orgId, err)
	case group == nil:
		return "", nil
	default:
		return group.Id, nil
	}
}

// RecordTokenGroup records on a transaction that starts the token group that its token
// is in (store.Transaction.TokenGroupId), which a shared budget counts its energy for. It
// is called once, when the transaction is created; a token that moves to another group
// later leaves the transaction where it was. It returns the id of the group, "" when the
// token is in none: nothing is written then.
func RecordTokenGroup(ctx context.Context, groups TokenGroupFinder, transactions TransactionDetailsWriter,
	orgId, chargeStationId, transactionId, uid string) (string, error) {
	groupId, err := TokenGroupOf(ctx, groups, orgId, uid)
	if err != nil || groupId == "" {
		return "", err
	}
	err = transactions.UpdateTransactionDetails(ctx, chargeStationId, transactionId, &store.TransactionDetails{TokenGroupId: &groupId})
	if err != nil {
		return "", fmt.Errorf("record token group %s on transaction %s of %s: %w", groupId, transactionId, chargeStationId, err)
	}
	return groupId, nil
}
