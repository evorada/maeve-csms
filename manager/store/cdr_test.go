// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestCdrCursor(t *testing.T) {
	const id = "0193b2c6-0000-7000-8000-0000000000c1"
	start := time.Date(2026, 10, 1, 12, 0, 0, 123456000, time.FixedZone("CEST", 7200))

	gotStart, gotId, first, err := store.DecodeCdrCursor(store.EncodeCdrCursor(start, id))
	require.NoError(t, err)
	assert.False(t, first)
	assert.Equal(t, time.Date(2026, 10, 1, 10, 0, 0, 123456000, time.UTC), gotStart, "the instant, in UTC")
	assert.Equal(t, id, gotId)

	// the first page
	gotStart, gotId, first, err = store.DecodeCdrCursor("")
	require.NoError(t, err)
	assert.True(t, first)
	assert.True(t, gotStart.IsZero())
	assert.Empty(t, gotId)

	for _, cursor := range []string{
		"not a cursor",
		store.EncodeCursor(id),
		store.EncodeKeyCursor("2026-10-01T10:00:00Z"),
		store.EncodeKeyCursor("2026-10-01T10:00:00Z|"),
		store.EncodeKeyCursor("2026-10-01T10:00:00Z|cdr-1"),
		store.EncodeKeyCursor("2026-10-01 10:00:00|" + id),
		store.EncodeKeyCursor("|" + id),
	} {
		_, _, _, err := store.DecodeCdrCursor(cursor)
		assert.ErrorIs(t, err, store.ErrInvalidCursor, cursor)
	}
}

func TestCdrIssuer(t *testing.T) {
	for name, tc := range map[string]struct {
		countryCode, partyId         string
		wantCountryCode, wantPartyId string
		wantOk                       bool
	}{
		"an OCPI party":                  {"ES", "ABC", "ES", "ABC", true},
		"in small letters":               {"es", "abc", "ES", "ABC", true},
		"a party id of one character":    {"NL", "x", "NL", "X", true},
		"no issuer":                      {"", "", "", "", false},
		"no party id":                    {"ES", "", "", "", false},
		"no country code":                {"", "ABC", "", "", false},
		"a country code of 3 characters": {"ESP", "ABC", "", "", false},
		"a party id of 4 characters":     {"ES", "ABCD", "", "", false},
	} {
		cdr := &store.Cdr{Token: store.CdrToken{CountryCode: tc.countryCode, PartyId: tc.partyId}}
		countryCode, partyId, ok := cdr.Issuer()
		assert.Equal(t, tc.wantOk, ok, name)
		assert.Equal(t, tc.wantCountryCode, countryCode, name)
		assert.Equal(t, tc.wantPartyId, partyId, name)
	}
}
