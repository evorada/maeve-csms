// SPDX-License-Identifier: Apache-2.0

package peer_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

func TestHandshakeCalls(t *testing.T) {
	ctx := context.Background()
	p := &recordingPeer{}
	srv := httptest.NewServer(p)
	defer srv.Close()
	client := newTestClient(t, peer.ClientConfig{AllowHTTP: true})

	t.Run("versions", func(t *testing.T) {
		p.status, p.body = http.StatusOK, `{"data":[{"version":"2.1.1","url":"https://emsp.example.com/2.1.1"},`+
			`{"version":"2.2.1","url":"https://emsp.example.com/2.2.1"}],"status_code":1000,"timestamp":"2026-12-01T09:00:00Z"}`
		versions, err := client.FetchVersions(ctx, srv.URL+"/versions", "token-a")
		require.NoError(t, err)
		require.Len(t, versions, 2)
		v, ok := peer.SelectVersion(versions, "2.2.1")
		require.True(t, ok)
		assert.Equal(t, "https://emsp.example.com/2.2.1", v.Url)
		_, ok = peer.SelectVersion(versions, "2.2")
		assert.False(t, ok)

		req := p.last(t)
		assert.Equal(t, http.MethodGet, req.Method)
		assert.Equal(t, peer.EncodeAuthorization("token-a"), req.Header.Get("Authorization"))
		assert.Empty(t, req.Header.Get(peer.HeaderFromCountryCode), "a configuration module carries no routing headers")
	})

	t.Run("version details", func(t *testing.T) {
		p.body = `{"data":{"version":"2.2.1","endpoints":[{"identifier":"credentials","role":"RECEIVER","url":"https://emsp.example.com/2.2.1/credentials"}]},` +
			`"status_code":1000,"timestamp":"2026-12-01T09:00:00Z"}`
		detail, err := client.FetchVersionDetails(ctx, srv.URL+"/2.2.1", "token-a")
		require.NoError(t, err)
		assert.Equal(t, []v221.Endpoint{{Identifier: v221.ModuleCredentials, Role: v221.InterfaceRoleReceiver,
			Url: "https://emsp.example.com/2.2.1/credentials"}}, detail.Endpoints)
	})

	t.Run("any 2xx with 1000 is a success", func(t *testing.T) {
		p.status, p.body = http.StatusCreated, `{"data":{"token":"token-c","url":"https://emsp.example.com/versions","roles":[]},`+
			`"status_code":1000,"timestamp":"2026-12-01T09:00:00Z"}`
		ours := v221.Credentials{Token: "token-b", Url: "https://acme.ocpi.example.com/DEACM/cpo/versions"}
		answer, err := client.PostCredentials(ctx, srv.URL+"/credentials", "token-a", ours)
		require.NoError(t, err)
		assert.Equal(t, "token-c", answer.Token)
		assert.Equal(t, http.MethodPost, p.last(t).Method)

		p.status = http.StatusOK
		answer, err = client.PutCredentials(ctx, srv.URL+"/credentials", "token-c", ours)
		require.NoError(t, err)
		assert.Equal(t, "token-c", answer.Token)
		assert.Equal(t, http.MethodPut, p.last(t).Method)

		p.body = `{"status_code":1000,"timestamp":"2026-12-01T09:00:00Z"}`
		require.NoError(t, client.DeleteCredentials(ctx, srv.URL+"/credentials", "token-c"))
		assert.Equal(t, http.MethodDelete, p.last(t).Method)
	})

	for name, tc := range map[string]struct {
		status int
		body   string
		want   peer.AnswerError
	}{
		"another status code": {http.StatusOK, `{"status_code":2001,"status_message":"token-x is bad","timestamp":"2026-12-01T09:00:00Z"}`,
			peer.AnswerError{HTTPStatus: 200, StatusCode: 2001}},
		"an HTTP error":  {http.StatusMethodNotAllowed, `{"status_code":1000,"timestamp":"2026-12-01T09:00:00Z"}`, peer.AnswerError{HTTPStatus: 405, StatusCode: 1000}},
		"no OCPI answer": {http.StatusOK, `<html></html>`, peer.AnswerError{HTTPStatus: 200}},
		"a server error": {http.StatusBadGateway, ``, peer.AnswerError{HTTPStatus: 502}},
	} {
		t.Run(name, func(t *testing.T) {
			p.status, p.body = tc.status, tc.body
			_, err := client.FetchVersions(ctx, srv.URL+"/versions", "token-a")
			var answer *peer.AnswerError
			require.ErrorAs(t, err, &answer)
			assert.Equal(t, tc.want, *answer)
			assert.NotContains(t, err.Error(), "token-x", "the message of the peer is not kept")
		})
	}

	t.Run("data of another shape", func(t *testing.T) {
		p.status, p.body = http.StatusOK, `{"data":{"version":"2.2.1"},"status_code":1000,"timestamp":"2026-12-01T09:00:00Z"}`
		_, err := client.FetchVersions(ctx, srv.URL+"/versions", "token-a")
		require.Error(t, err)
	})

	t.Run("no token", func(t *testing.T) {
		_, err := client.FetchVersions(ctx, srv.URL+"/versions", "")
		require.Error(t, err)
	})
}
