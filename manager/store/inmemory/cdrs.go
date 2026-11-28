// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The CDR store keeps the rules of the PostgreSQL table: a CDR is stored once and never
// changed, its id and its OCPI id are unique, a transaction has one debit and one credit
// CDR per revision, a credit CDR takes back a CDR that exists, and a CDR is taken back
// once.

// cdrTransactionKey is the key of the CDRs of a transaction of a charge station.
func cdrTransactionKey(stationKey, transactionId string) string {
	return stationKey + "\x00" + transactionId
}

// copyCdr returns a deep copy of the CDR as PostgreSQL reads it back: the times are in
// UTC, to the microsecond, and the parts that PostgreSQL holds as JSON documents are what
// their JSON says. A CDR that cannot be written as JSON is an error.
func copyCdr(cdr *store.Cdr) (*store.Cdr, error) {
	document, err := json.Marshal(cdr)
	if err != nil {
		return nil, err
	}
	c := &store.Cdr{}
	if err := json.Unmarshal(document, c); err != nil {
		return nil, err
	}
	c.StartDateTime = tariffTime(cdr.StartDateTime)
	c.EndDateTime = tariffTime(cdr.EndDateTime)
	c.CreatedAt = tariffTime(cdr.CreatedAt)
	if c.Correction != nil {
		c.Correction.At = c.Correction.At.UTC()
	}
	return c, nil
}

func (s *Store) CreateCdr(_ context.Context, cdr *store.Cdr) error {
	if err := store.CheckCdr(cdr); err != nil {
		return fmt.Errorf("create CDR: %w", err)
	}
	what := fmt.Sprintf("create the CDR of transaction %s/%s", cdr.StationKey, cdr.TransactionId)
	id, err := newAssetKey(cdr.Id)
	if err != nil {
		return fmt.Errorf("%s: invalid id %q: %w", what, cdr.Id, err)
	}
	stored, err := copyCdr(cdr)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	stored.Id = id
	if stored.OcpiId == "" {
		stored.OcpiId = strings.ReplaceAll(id, "-", "")
	}
	// the ids are kept in their canonical form
	stored.OrgId = uuid.MustParse(cdr.OrgId).String()
	for name, ref := range map[string]**string{
		"credit reference id": &stored.CreditReferenceId, "location id": &stored.LocationId, "EVSE uid": &stored.EvseUid,
		"connector uid": &stored.ConnectorUid, "tariff id": &stored.TariffId,
	} {
		if *ref == nil {
			continue
		}
		key, ok := assetKey(**ref)
		if !ok {
			return fmt.Errorf("%s: invalid %s %q", what, name, **ref)
		}
		*ref = &key
	}

	s.Lock()
	defer s.Unlock()
	if _, taken := s.cdrs[id]; taken {
		return fmt.Errorf("%s: id %s: %w", what, id, store.ErrAlreadyExists)
	}
	for _, other := range s.cdrs {
		switch {
		case other.OcpiId == stored.OcpiId:
			return fmt.Errorf("%s: OCPI id %s: %w", what, stored.OcpiId, store.ErrAlreadyExists)
		case other.StationKey == stored.StationKey && other.TransactionId == stored.TransactionId &&
			other.Revision == stored.Revision && other.FinancialType == stored.FinancialType:
			return fmt.Errorf("%s: revision %d, %s: %w", what, stored.Revision, stored.FinancialType, store.ErrAlreadyExists)
		case stored.CreditReferenceId != nil && other.CreditReferenceId != nil && *other.CreditReferenceId == *stored.CreditReferenceId:
			return fmt.Errorf("%s: CDR %s has a credit CDR: %w", what, *stored.CreditReferenceId, store.ErrAlreadyExists)
		}
	}
	if stored.CreditReferenceId != nil {
		if _, exists := s.cdrs[*stored.CreditReferenceId]; !exists {
			return fmt.Errorf("%s: CDR %s: %w", what, *stored.CreditReferenceId, store.ErrNotFound)
		}
	}
	stored.CreatedAt = tariffTime(s.clock.Now())
	s.cdrs[id] = stored

	result, err := copyCdr(stored)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	*cdr = *result
	return nil
}

func (s *Store) LookupCdr(_ context.Context, cdrId string) (*store.Cdr, error) {
	id, ok := assetKey(cdrId)
	if !ok {
		return nil, nil
	}
	s.Lock()
	defer s.Unlock()
	cdr, ok := s.cdrs[id]
	if !ok {
		return nil, nil
	}
	return copyCdr(cdr)
}

func (s *Store) LookupCdrByOcpiId(_ context.Context, ocpiId string) (*store.Cdr, error) {
	s.Lock()
	defer s.Unlock()
	for _, cdr := range s.cdrs {
		if cdr.OcpiId == ocpiId {
			return copyCdr(cdr)
		}
	}
	return nil, nil
}

func (s *Store) ListCdrs(_ context.Context, filter store.CdrFilter) ([]*store.Cdr, string, error) {
	afterStart, afterId, first, err := store.DecodeCdrCursor(filter.Page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list CDRs: %w", err)
	}
	orgIds := make([]string, len(filter.OrgIds))
	for i, orgId := range filter.OrgIds {
		parsed, err := uuid.Parse(orgId)
		if err != nil {
			return nil, "", fmt.Errorf("list CDRs: invalid org id %q: %w", orgId, err)
		}
		orgIds[i] = parsed.String()
	}
	locationId := ""
	if filter.LocationId != nil {
		key, ok := assetKey(*filter.LocationId)
		if !ok {
			// an id that is not a UUID names no location
			return []*store.Cdr{}, "", nil
		}
		locationId = key
	}

	s.Lock()
	defer s.Unlock()
	var matching []*store.Cdr
	for _, cdr := range s.cdrs {
		// a CDR without an issuer is found by no filter on the issuer
		countryCode, partyId, hasIssuer := cdr.Issuer()
		switch {
		case !slices.Contains(orgIds, cdr.OrgId),
			filter.PartyRef != nil && (cdr.PartyRef == nil || *cdr.PartyRef != *filter.PartyRef),
			filter.EmspCountryCode != nil && (!hasIssuer || countryCode != strings.ToUpper(*filter.EmspCountryCode)),
			filter.EmspPartyId != nil && (!hasIssuer || partyId != strings.ToUpper(*filter.EmspPartyId)),
			filter.LocationId != nil && (cdr.LocationId == nil || *cdr.LocationId != locationId),
			filter.StationKey != nil && cdr.StationKey != *filter.StationKey,
			filter.TransactionId != nil && cdr.TransactionId != *filter.TransactionId,
			filter.From != nil && cdr.StartDateTime.Before(*filter.From),
			filter.To != nil && !cdr.StartDateTime.Before(*filter.To),
			filter.FinancialType != nil && cdr.FinancialType != *filter.FinancialType,
			!filter.IncludeFree && cdr.TotalCost.ExclVat == 0,
			filter.ContractIdPrefix != nil && !hasPrefixFold(cdr.Token.ContractId, *filter.ContractIdPrefix),
			!first && compareCdrPosition(cdr.StartDateTime, cdr.Id, afterStart, afterId) <= 0:
			continue
		}
		matching = append(matching, cdr)
	}
	slices.SortFunc(matching, func(a, b *store.Cdr) int {
		return compareCdrPosition(a.StartDateTime, a.Id, b.StartDateTime, b.Id)
	})

	limit := filter.Page.EffectiveLimit()
	nextCursor := ""
	if len(matching) > limit {
		matching = matching[:limit]
		nextCursor = store.EncodeCdrCursor(matching[limit-1].StartDateTime, matching[limit-1].Id)
	}
	cdrs := make([]*store.Cdr, len(matching))
	for i, cdr := range matching {
		if cdrs[i], err = copyCdr(cdr); err != nil {
			return nil, "", err
		}
	}
	return cdrs, nextCursor, nil
}

// compareCdrPosition orders two CDRs of a list by their start and then by their id, as
// PostgreSQL orders the UUIDs: by their bytes, which is the order of their canonical text.
func compareCdrPosition(start time.Time, id string, otherStart time.Time, otherId string) int {
	if c := start.Compare(otherStart); c != 0 {
		return c
	}
	return strings.Compare(id, otherId)
}

// hasPrefixFold reports whether s starts with prefix, without regard to case. A contract
// id that is not there starts with nothing, not even with the empty prefix.
func hasPrefixFold(s, prefix string) bool {
	return s != "" && len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func (s *Store) ListCdrsForTransaction(_ context.Context, stationKey, transactionId string) ([]*store.Cdr, error) {
	s.Lock()
	defer s.Unlock()
	var matching []*store.Cdr
	for _, cdr := range s.cdrs {
		if cdr.StationKey == stationKey && cdr.TransactionId == transactionId {
			matching = append(matching, cdr)
		}
	}
	slices.SortFunc(matching, func(a, b *store.Cdr) int {
		return cmp.Or(
			cmp.Compare(a.Revision, b.Revision),
			// the debit CDR of a revision before its credit CDR
			cmp.Compare(creditRank(a), creditRank(b)),
			strings.Compare(a.Id, b.Id),
		)
	})
	cdrs := make([]*store.Cdr, len(matching))
	for i, cdr := range matching {
		copied, err := copyCdr(cdr)
		if err != nil {
			return nil, err
		}
		cdrs[i] = copied
	}
	return cdrs, nil
}

func creditRank(cdr *store.Cdr) int {
	if cdr.FinancialType == store.CdrFinancialTypeCredit {
		return 1
	}
	return 0
}

func (s *Store) ListEndedTransactionsWithoutCdr(_ context.Context, endedBefore time.Time, offset, limit int) ([]*store.Transaction, error) {
	s.Lock()
	defer s.Unlock()

	withCdr := make(map[string]struct{}, len(s.cdrs))
	for _, cdr := range s.cdrs {
		withCdr[cdrTransactionKey(cdr.StationKey, cdr.TransactionId)] = struct{}{}
	}
	type ended struct {
		transaction *store.Transaction
		at          time.Time
	}
	var matching []ended
	for _, transaction := range s.transactions {
		at, hasEnded := transactionEnd(transaction)
		if !hasEnded || !at.Before(endedBefore) {
			continue
		}
		if _, has := withCdr[cdrTransactionKey(transaction.ChargeStationId, transaction.TransactionId)]; has {
			continue
		}
		matching = append(matching, ended{transaction: transaction, at: at})
	}
	slices.SortFunc(matching, func(a, b ended) int {
		return cmp.Or(
			a.at.Compare(b.at),
			strings.Compare(a.transaction.ChargeStationId, b.transaction.ChargeStationId),
			strings.Compare(a.transaction.TransactionId, b.transaction.TransactionId),
		)
	})

	offset, limit = max(offset, 0), max(limit, 0)
	if offset > len(matching) {
		offset = len(matching)
	}
	matching = matching[offset:]
	if len(matching) > limit {
		matching = matching[:limit]
	}
	transactions := make([]*store.Transaction, len(matching))
	for i, m := range matching {
		summary := *m.transaction
		summary.MeterValues = nil
		transactions[i] = &summary
	}
	return transactions, nil
}

// transactionEnd returns when a transaction ended: its stored stop or, for a transaction
// that was ended without one, the time of its last meter value. ended is false for a
// transaction that runs, and for one that was ended without a time and has no meter value
// to tell it from.
func transactionEnd(transaction *store.Transaction) (at time.Time, ended bool) {
	switch {
	case transaction.StoppedAt != nil:
		return *transaction.StoppedAt, true
	case transaction.EndedSeqNo <= 0:
		return time.Time{}, false
	}
	for _, meterValue := range transaction.MeterValues {
		sampledAt, err := time.Parse(time.RFC3339, meterValue.Timestamp)
		if err == nil && (!ended || sampledAt.After(at)) {
			at, ended = sampledAt, true
		}
	}
	return at, ended
}
