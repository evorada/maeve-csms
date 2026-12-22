// SPDX-License-Identifier: Apache-2.0

package v221_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

func TestDateTimeIsWrittenInUTCWithoutFractions(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 30, 15, 987654321, time.FixedZone("CET", 3600))
	text, err := json.Marshal(v221.DateTime{Time: at})
	require.NoError(t, err)
	assert.Equal(t, `"2026-12-01T09:30:15Z"`, string(text))
}

func TestDateTimeIsReadWithAndWithoutFractionsAndZone(t *testing.T) {
	want := time.Date(2026, 12, 1, 9, 30, 15, 0, time.UTC)
	for text, expected := range map[string]time.Time{
		`"2026-12-01T09:30:15Z"`:        want,
		`"2026-12-01T09:30:15.250Z"`:    want.Add(250 * time.Millisecond),
		`"2026-12-01T10:30:15+01:00"`:   want,
		`"2026-12-01T09:30:15"`:         want,
		`"2026-12-01T09:30:15.5"`:       want.Add(500 * time.Millisecond),
		`"2026-12-01T10:30:15.1+01:00"`: want.Add(100 * time.Millisecond),
	} {
		var got v221.DateTime
		require.NoError(t, json.Unmarshal([]byte(text), &got), text)
		assert.True(t, expected.Equal(got.Time), "%s: %s", text, got.Time)

		// and written again in UTC with a Z
		again, err := json.Marshal(got)
		require.NoError(t, err)
		assert.Equal(t, `"`+expected.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05")+`Z"`, string(again))
	}
	for _, bad := range []string{`"yesterday"`, `"2026-12-01"`, `12`} {
		var got v221.DateTime
		assert.Error(t, json.Unmarshal([]byte(bad), &got), bad)
	}
}

func TestHTTPStatusOfTheStatusCodes(t *testing.T) {
	for code, status := range map[int]int{
		1000: 200,
		2000: 400, 2001: 400, 2002: 400, 2003: 404, 2004: 404,
		3000: 500, 3001: 200, 3002: 200, 3003: 200,
		4000: 502, 4001: 502, 4002: 502, 4003: 502,
	} {
		assert.Equal(t, status, v221.HTTPStatus(code), code)
	}
}

func TestWriteErrorAnswersTheEnvelope(t *testing.T) {
	rec := httptest.NewRecorder()
	v221.WriteError(rec, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), v221.StatusUnknownLocation, "unknown location")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"status_code":2003,"status_message":"unknown location","timestamp":"2026-12-01T09:00:00Z"}`, rec.Body.String())

	rec = httptest.NewRecorder()
	v221.WriteData(rec, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), []string{})
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"data":[],"status_code":1000,"timestamp":"2026-12-01T09:00:00Z"}`, rec.Body.String())
}

func pageRequest(t *testing.T, query string) (v221.PageRequest, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/DEABC/cpo/2.2.1/locations?"+query, nil)
	return v221.ParsePageRequest(r, 50, 100)
}

func TestParsePageRequest(t *testing.T) {
	req, err := pageRequest(t, "")
	require.NoError(t, err)
	assert.Equal(t, v221.PageRequest{Limit: 50}, req, "the default limit")

	req, err = pageRequest(t, "offset=20&limit=500&date_from=2026-12-01T09:00:00Z&date_to=2026-12-02T09:00:00")
	require.NoError(t, err)
	assert.Equal(t, 20, req.Offset)
	assert.Equal(t, 100, req.Limit, "capped at the maximum")
	require.NotNil(t, req.DateFrom)
	require.NotNil(t, req.DateTo)
	assert.True(t, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Equal(*req.DateFrom))
	assert.True(t, time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC).Equal(*req.DateTo))

	req, err = pageRequest(t, "limit=0")
	require.NoError(t, err)
	assert.Equal(t, 50, req.Limit, "a limit of 0 is the default")

	for _, bad := range []string{"offset=-1", "limit=-5", "offset=x", "limit=1.5", "date_from=yesterday", "date_to=2026-13-01T00:00:00Z"} {
		_, err := pageRequest(t, bad)
		assert.Error(t, err, bad)
	}
}

func TestWritePageHeaders(t *testing.T) {
	self, err := url.Parse("https://acme.ocpi.example.com/DEABC/cpo/2.2.1/locations?date_from=2026-12-01T09:00:00Z&limit=10")
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	v221.WritePageHeaders(rec, self, v221.PageRequest{Offset: 10, Limit: 10}, 35, 10)
	assert.Equal(t, "35", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "10", rec.Header().Get("X-Limit"))
	link := rec.Header().Get("Link")
	require.NotEmpty(t, link)
	assert.Equal(t, `<https://acme.ocpi.example.com/DEABC/cpo/2.2.1/locations?date_from=2026-12-01T09%3A00%3A00Z&limit=10&offset=20>; rel="next"`, link)

	// the last page has no link
	rec = httptest.NewRecorder()
	v221.WritePageHeaders(rec, self, v221.PageRequest{Offset: 30, Limit: 10}, 35, 5)
	assert.Equal(t, "35", rec.Header().Get("X-Total-Count"))
	assert.Empty(t, rec.Header().Get("Link"))
}
