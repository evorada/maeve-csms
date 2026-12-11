// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/gateway/server"
)

func TestParseAssertionKeys(t *testing.T) {
	signer := newAssertionSigner(t, "key-1")
	other := newAssertionSigner(t, "key-2")
	privateJWK := signer.JWK()
	privateJWK["kid"] = "private"
	privateJWK["d"] = base64.RawURLEncoding.EncodeToString(signer.key.Seed())
	ecJWK := map[string]any{"kty": "EC", "crv": "P-256", "kid": "ec",
		"x": "f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU", "y": "x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0"}
	noKid := signer.JWK()
	delete(noKid, "kid")
	single, err := json.Marshal(signer.JWK())
	require.NoError(t, err)

	t.Run("a key set", func(t *testing.T) {
		keys, err := server.ParseAssertionKeys(keySet(t, signer.JWK(), other.JWK()))
		require.NoError(t, err)
		key, err := keys.PublicKey(context.Background(), "key-2")
		require.NoError(t, err)
		assert.Equal(t, other.key.Public(), key)
	})

	t.Run("one key", func(t *testing.T) {
		keys, err := server.ParseAssertionKeys(single)
		require.NoError(t, err)
		_, err = keys.PublicKey(context.Background(), "key-1")
		assert.NoError(t, err)
	})

	t.Run("keys that cannot be used are left out, with their reason", func(t *testing.T) {
		duplicate := other.JWK()
		duplicate["kid"] = "dup"
		duplicate2 := signer.JWK()
		duplicate2["kid"] = "dup"
		keys, err := server.ParseAssertionKeys(keySet(t, signer.JWK(), ecJWK, noKid, duplicate, duplicate2))
		require.NoError(t, err)
		_, err = keys.PublicKey(context.Background(), "ec")
		assert.ErrorContains(t, err, "not an OKP key")
		_, err = keys.PublicKey(context.Background(), "dup")
		assert.ErrorContains(t, err, "more than once")
		_, err = keys.PublicKey(context.Background(), "nope")
		assert.ErrorContains(t, err, "unknown key id")
		assert.ErrorIs(t, err, server.ErrAssertionInvalid)
	})

	refused := map[string][]byte{
		"not JSON":                 []byte("-----BEGIN PUBLIC KEY-----"),
		"an empty set":             keySet(t),
		"only an EC key":           keySet(t, ecJWK),
		"only a key without a kid": keySet(t, noKid),
		"a private key":            keySet(t, signer.JWK(), privateJWK),
		"a shared secret":          keySet(t, signer.JWK(), map[string]any{"kty": "oct", "kid": "hmac", "k": "c2VjcmV0"}),
		"a key for RS256 only": keySet(t, func() map[string]any {
			k := signer.JWK()
			k["alg"] = "RS256"
			return k
		}()),
	}
	for name, data := range refused {
		t.Run(name, func(t *testing.T) {
			_, err := server.ParseAssertionKeys(data)
			assert.Error(t, err)
		})
	}
}

func TestOpenAssertionKeys(t *testing.T) {
	dir := t.TempDir()
	signer := newAssertionSigner(t, "key-1")
	good := filepath.Join(dir, "jwks.json")
	require.NoError(t, os.WriteFile(good, keySet(t, signer.JWK()), 0o600))
	big := filepath.Join(dir, "big.json")
	require.NoError(t, os.WriteFile(big, []byte(`{"keys":[],"padding":"`+strings.Repeat("x", 1<<20)+`"}`), 0o600))
	notJSON := filepath.Join(dir, "keys.pem")
	require.NoError(t, os.WriteFile(notJSON, []byte("-----BEGIN PUBLIC KEY-----\n"), 0o600))

	keys, err := server.OpenAssertionKeys(context.Background(), "file://"+good)
	require.NoError(t, err)
	_, err = keys.PublicKey(context.Background(), "key-1")
	assert.NoError(t, err)

	for _, location := range []string{
		"",
		good,
		"file://" + filepath.Join(dir, "missing.json"),
		"file://" + big,
		"file://" + notJSON,
		"file://relative/jwks.json",
		"file://host" + good,
		"http://keys.example.com/jwks.json",
		"https://user:secret@keys.example.com/jwks.json",
		"https:///jwks.json",
		"ftp://keys.example.com/jwks.json",
	} {
		t.Run(location, func(t *testing.T) {
			_, err := server.OpenAssertionKeys(context.Background(), location)
			assert.Error(t, err)
		})
	}
}

// keySetServer serves a key set over TLS, counts the requests, and can be made to fail.
type keySetServer struct {
	*httptest.Server
	mu       sync.Mutex
	body     []byte
	status   int
	requests atomic.Int64
}

func newKeySetServer(t *testing.T, keys ...map[string]any) *keySetServer {
	t.Helper()
	s := &keySetServer{body: keySet(t, keys...), status: http.StatusOK}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		s.mu.Lock()
		status, body := s.status, s.body
		s.mu.Unlock()
		if status == http.StatusFound {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *keySetServer) serve(t *testing.T, status int, keys ...map[string]any) {
	t.Helper()
	body := keySet(t, keys...)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body = status, body
}

func (s *keySetServer) serveBody(status int, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body = status, body
}

func newRemoteKeys(t *testing.T, srv *keySetServer, clock *testClock) *server.RemoteAssertionKeys {
	t.Helper()
	keys, err := server.NewRemoteAssertionKeys(context.Background(), server.RemoteAssertionKeysConfig{
		URL:        srv.URL + "/jwks.json",
		HTTPClient: srv.Client(),
		Now:        clock.Now,
	})
	require.NoError(t, err)
	return keys
}

// An assertion with a key id that the key set does not have makes the verifier fetch the
// key set once: a key that the routers added is then accepted. A flood of unknown key
// ids sends at most one request in the unknown-key interval.
func TestRemoteAssertionKeysRefreshOnceForAnUnknownKey(t *testing.T) {
	clock := newTestClock()
	first := newAssertionSigner(t, "key-1")
	rotated := newAssertionSigner(t, "key-2")
	srv := newKeySetServer(t, first.JWK())
	keys := newRemoteKeys(t, srv, clock)
	assert.Equal(t, int64(1), srv.requests.Load(), "the key set is fetched when the keys are made")

	verifier, err := server.NewAssertionVerifier(server.AssertionVerifierConfig{Keys: keys, Issuers: []string{"router-1"}, Now: clock.Now})
	require.NoError(t, err)
	ctx := context.Background()

	_, err = verifier.Verify(ctx, first.Sign(t, assertionClaims(t, clock.Now())))
	require.NoError(t, err)
	assert.Equal(t, int64(1), srv.requests.Load(), "a known key needs no request")

	// the routers publish a new key and sign with it
	clock.Advance(time.Minute)
	srv.serve(t, http.StatusOK, first.JWK(), rotated.JWK())
	_, err = verifier.Verify(ctx, rotated.Sign(t, assertionClaims(t, clock.Now())))
	require.NoError(t, err)
	assert.Equal(t, int64(2), srv.requests.Load(), "one refresh for the unknown key")

	// a flood of unknown key ids: no request within the interval, and one after it
	flood := func() {
		t.Helper()
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				unknown := newAssertionSigner(t, fmt.Sprintf("unknown-%d", i))
				_, err := verifier.Verify(ctx, unknown.Sign(t, assertionClaims(t, clock.Now())))
				assert.ErrorContains(t, err, "unknown key id")
			}()
		}
		wg.Wait()
	}
	flood()
	assert.Equal(t, int64(2), srv.requests.Load(), "unknown key ids right after a fetch send no request")
	clock.Advance(30 * time.Second)
	flood()
	assert.Equal(t, int64(3), srv.requests.Load(), "50 unknown key ids at the same time send one request")

	clock.Advance(29 * time.Second)
	_, err = verifier.Verify(ctx, newAssertionSigner(t, "unknown").Sign(t, assertionClaims(t, clock.Now())))
	assert.ErrorContains(t, err, "unknown key id")
	assert.Equal(t, int64(3), srv.requests.Load(), "unknown key ids within 30 s of a fetch send no request")

	// after the interval one more request
	clock.Advance(time.Second)
	_, err = verifier.Verify(ctx, newAssertionSigner(t, "unknown").Sign(t, assertionClaims(t, clock.Now())))
	assert.ErrorContains(t, err, "unknown key id")
	assert.Equal(t, int64(4), srv.requests.Load())
}

// The key set is fetched again when it is older than the refresh interval: a key that the
// routers no longer publish is no longer accepted.
func TestRemoteAssertionKeysDropAKeyThatIsNoLongerPublished(t *testing.T) {
	clock := newTestClock()
	old := newAssertionSigner(t, "key-1")
	current := newAssertionSigner(t, "key-2")
	srv := newKeySetServer(t, old.JWK(), current.JWK())
	keys := newRemoteKeys(t, srv, clock)
	ctx := context.Background()

	_, err := keys.PublicKey(ctx, "key-1")
	require.NoError(t, err)

	srv.serve(t, http.StatusOK, current.JWK())
	clock.Advance(4*time.Minute + 59*time.Second)
	_, err = keys.PublicKey(ctx, "key-1")
	assert.NoError(t, err, "the key set is not old yet")
	assert.Equal(t, int64(1), srv.requests.Load())

	clock.Advance(time.Second)
	_, err = keys.PublicKey(ctx, "key-1")
	assert.ErrorContains(t, err, "unknown key id")
	assert.Equal(t, int64(2), srv.requests.Load(), "one fetch for the old key set, none more for the unknown key")
	_, err = keys.PublicKey(ctx, "key-2")
	assert.NoError(t, err)
}

// When the key set cannot be fetched the keys of the last answer stay in use; before the
// first answer nothing is accepted. A failed fetch is retried at most every 5 seconds.
func TestRemoteAssertionKeysWhenTheURLFails(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	srv := newKeySetServer(t, signer.JWK())
	srv.serve(t, http.StatusServiceUnavailable)
	logged := captureLog(t)

	keys := newRemoteKeys(t, srv, clock)
	assert.Contains(t, logged.String(), "could not load the keys of the routers")
	ctx := context.Background()

	_, err := keys.PublicKey(ctx, "key-1")
	assert.ErrorIs(t, err, server.ErrAssertionKeysUnavailable)
	assert.Equal(t, int64(1), srv.requests.Load(), "no request within 5 s of a failure")

	// the URL works again
	srv.serve(t, http.StatusOK, signer.JWK())
	clock.Advance(4 * time.Second)
	_, err = keys.PublicKey(ctx, "key-1")
	assert.ErrorIs(t, err, server.ErrAssertionKeysUnavailable)
	clock.Advance(time.Second)
	_, err = keys.PublicKey(ctx, "key-1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), srv.requests.Load())

	// it fails again: the keys stay
	srv.serve(t, http.StatusInternalServerError)
	clock.Advance(10 * time.Minute)
	_, err = keys.PublicKey(ctx, "key-1")
	assert.NoError(t, err)
	assert.Equal(t, int64(3), srv.requests.Load())
	_, err = keys.PublicKey(ctx, "key-1")
	assert.NoError(t, err)
	assert.Equal(t, int64(3), srv.requests.Load(), "the retry waits 5 s")
}

// Answers that are not a key set with a usable key are failures.
func TestRemoteAssertionKeysRefuseBadAnswers(t *testing.T) {
	signer := newAssertionSigner(t, "key-1")
	privateJWK := signer.JWK()
	privateJWK["d"] = base64.RawURLEncoding.EncodeToString(signer.key.Seed())
	cases := map[string]func(*keySetServer){
		"a redirect":       func(s *keySetServer) { s.serveBody(http.StatusFound, nil) },
		"not found":        func(s *keySetServer) { s.serveBody(http.StatusNotFound, nil) },
		"not JSON":         func(s *keySetServer) { s.serveBody(http.StatusOK, []byte("<html>")) },
		"an empty set":     func(s *keySetServer) { s.serveBody(http.StatusOK, []byte(`{"keys":[]}`)) },
		"only private key": func(s *keySetServer) { s.serveBody(http.StatusOK, keySet(t, privateJWK)) },
		"more than 1 MiB": func(s *keySetServer) {
			s.serveBody(http.StatusOK, []byte(`{"keys":[`+string(mustJSON(t, signer.JWK()))+`],"padding":"`+strings.Repeat("x", 1<<20)+`"}`))
		},
	}
	for name, setUp := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newKeySetServer(t)
			setUp(srv)
			keys := newRemoteKeys(t, srv, newTestClock())
			_, err := keys.PublicKey(context.Background(), "key-1")
			assert.ErrorIs(t, err, server.ErrAssertionKeysUnavailable)
		})
	}
}

// Without a client of its own the key set URL must have a certificate that the system
// trusts: the certificate of a test server is not.
func TestRemoteAssertionKeysUseTheCAsOfTheSystem(t *testing.T) {
	signer := newAssertionSigner(t, "key-1")
	srv := newKeySetServer(t, signer.JWK())
	keys, err := server.NewRemoteAssertionKeys(context.Background(), server.RemoteAssertionKeysConfig{URL: srv.URL + "/jwks.json"})
	require.NoError(t, err)
	_, err = keys.PublicKey(context.Background(), "key-1")
	assert.ErrorIs(t, err, server.ErrAssertionKeysUnavailable)
}

func TestNewRemoteAssertionKeysRefusesABadURL(t *testing.T) {
	for _, location := range []string{"", "http://keys.example.com/jwks.json", "https://user@keys.example.com/", "https://", "file:///jwks.json"} {
		_, err := server.NewRemoteAssertionKeys(context.Background(), server.RemoteAssertionKeysConfig{URL: location})
		assert.Error(t, err, location)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return data
}
