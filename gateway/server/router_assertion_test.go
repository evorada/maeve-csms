// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/gateway/server"
)

// testClock is a clock that a test sets.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Unix(1_800_000_000, 0)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// assertionSigner signs station assertions as a router does, with an Ed25519 key. It signs
// without jwx, so that the tests do not share the code of the verifier.
type assertionSigner struct {
	kid string
	key ed25519.PrivateKey
}

func newAssertionSigner(t testing.TB, kid string) *assertionSigner {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return &assertionSigner{kid: kid, key: key}
}

// JWK returns the public key as a JWK.
func (s *assertionSigner) JWK() map[string]any {
	return map[string]any{
		"kty": "OKP",
		"crv": "Ed25519",
		"kid": s.kid,
		"alg": "EdDSA",
		"use": "sig",
		"x":   base64.RawURLEncoding.EncodeToString(s.key.Public().(ed25519.PublicKey)),
	}
}

// Sign returns the claims as a compact JWS with the header {"alg":"EdDSA","kid":…}.
func (s *assertionSigner) Sign(t testing.TB, claims any) string {
	t.Helper()
	return s.SignWithHeader(t, map[string]any{"alg": "EdDSA", "kid": s.kid, "typ": "JWT"}, claims)
}

// SignWithHeader returns the claims as a compact JWS with the header, signed with the key.
func (s *assertionSigner) SignWithHeader(t testing.TB, header map[string]any, claims any) string {
	t.Helper()
	return signCompact(t, header, claims, func(input []byte) []byte { return ed25519.Sign(s.key, input) })
}

// signCompact returns the compact JWS of the header and the claims (a value that is
// marshalled, or json.RawMessage) with the signature of sign.
func signCompact(t testing.TB, header map[string]any, claims any, sign func(input []byte) []byte) string {
	t.Helper()
	headerJSON, err := json.Marshal(header)
	require.NoError(t, err)
	payload, ok := claims.(json.RawMessage)
	if !ok {
		payload, err = json.Marshal(claims)
		require.NoError(t, err)
	}
	input := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(payload)
	return input + "." + base64.RawURLEncoding.EncodeToString(sign([]byte(input)))
}

// keySet returns a JWK set of the keys.
func keySet(t testing.TB, keys ...map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"keys": keys})
	require.NoError(t, err)
	return data
}

// newJti returns a random assertion id.
func newJti(t testing.TB) string {
	t.Helper()
	id := make([]byte, 16)
	_, err := rand.Read(id)
	require.NoError(t, err)
	return hex.EncodeToString(id)
}

// assertionClaims returns the claims of a valid assertion at the time now for the station
// CP001 of the host a.example, with security profile 2 and basic auth.
func assertionClaims(t testing.TB, now time.Time) map[string]any {
	t.Helper()
	return map[string]any{
		"iss":     "router-1",
		"aud":     "maeve-gateway",
		"sub":     "CP001",
		"host":    "a.example",
		"ocpp_sp": 2,
		"auth":    "basic",
		"iat":     now.Unix(),
		"exp":     now.Add(30 * time.Second).Unix(),
		"jti":     newJti(t),
	}
}

// x5c returns the certificates as the x5c claim.
func x5c(certs ...*x509.Certificate) []string {
	encoded := make([]string, 0, len(certs))
	for _, cert := range certs {
		encoded = append(encoded, base64.StdEncoding.EncodeToString(cert.Raw))
	}
	return encoded
}

// newTestVerifier returns a verifier that accepts the assertions of the signers with the
// issuer router-1, on the clock.
func newTestVerifier(t testing.TB, clock *testClock, signers ...*assertionSigner) *server.AssertionVerifier {
	t.Helper()
	jwks := make([]map[string]any, 0, len(signers))
	for _, signer := range signers {
		jwks = append(jwks, signer.JWK())
	}
	keys, err := server.ParseAssertionKeys(keySet(t, jwks...))
	require.NoError(t, err)
	verifier, err := server.NewAssertionVerifier(server.AssertionVerifierConfig{
		Keys:    keys,
		Issuers: []string{"router-1", "router-2"},
		Now:     clock.Now,
	})
	require.NoError(t, err)
	return verifier
}

func TestAssertionVerifierAcceptsAValidAssertion(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	verifier := newTestVerifier(t, clock, signer)
	now := clock.Now()

	t.Run("basic auth", func(t *testing.T) {
		claims := assertionClaims(t, now)
		claims["host"] = "A.Example.:443"
		claims["aud"] = []string{"other", "maeve-gateway"}
		got, err := verifier.Verify(context.Background(), signer.Sign(t, claims))
		require.NoError(t, err)
		assert.Equal(t, &server.StationAssertion{
			Issuer:          "router-1",
			KeyId:           "key-1",
			Subject:         "CP001",
			Host:            "a.example",
			SecurityProfile: 2,
			Auth:            "basic",
			Jti:             claims["jti"].(string),
			IssuedAt:        now,
			ExpiresAt:       now.Add(30 * time.Second),
		}, got)
	})

	t.Run("client certificate", func(t *testing.T) {
		pki := newStationPKI(t)
		leaf, _ := pki.tenantA.NewLeaf(t, server.CertSpec{CommonName: "CP001"})
		claims := assertionClaims(t, now)
		claims["ocpp_sp"] = 3
		claims["auth"] = "cert"
		claims["x5c"] = x5c(leaf, pki.tenantA.Cert, pki.issuing.Cert)
		got, err := verifier.Verify(context.Background(), signer.Sign(t, claims))
		require.NoError(t, err)
		assert.Equal(t, 3, got.SecurityProfile)
		assert.Equal(t, "cert", got.Auth)
		require.Len(t, got.Chain, 3)
		assert.True(t, got.Chain[0].Equal(leaf))
		assert.True(t, got.Chain[1].Equal(pki.tenantA.Cert))
		assert.True(t, got.Chain[2].Equal(pki.issuing.Cert))
	})

	t.Run("the second issuer, security profile 1, a not-before in the past", func(t *testing.T) {
		claims := assertionClaims(t, now)
		claims["iss"] = "router-2"
		claims["ocpp_sp"] = 1
		claims["nbf"] = now.Add(-time.Second).Unix()
		got, err := verifier.Verify(context.Background(), signer.Sign(t, claims))
		require.NoError(t, err)
		assert.Equal(t, "router-2", got.Issuer)
		assert.Equal(t, 1, got.SecurityProfile)
	})
}

// The time claims, with the leeway of 5 seconds.
func TestAssertionVerifierChecksTheTime(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	verifier := newTestVerifier(t, clock, signer)
	now := clock.Now()

	cases := []struct {
		name     string
		iat, exp time.Time
		nbf      *time.Time
		wantErr  string // "" when accepted
	}{
		{"valid", now, now.Add(30 * time.Second), nil, ""},
		{"lifetime of exactly 60 s", now, now.Add(60 * time.Second), nil, ""},
		{"lifetime of 61 s", now, now.Add(61 * time.Second), nil, "lifetime"},
		{"lifetime of 10 min", now, now.Add(10 * time.Minute), nil, "lifetime"},
		{"exp equal to iat", now, now, nil, "lifetime"},
		{"exp before iat", now, now.Add(-time.Second), nil, "lifetime"},
		{"expired 6 s ago", now.Add(-36 * time.Second), now.Add(-6 * time.Second), nil, "expired"},
		{"expired exactly 5 s ago", now.Add(-35 * time.Second), now.Add(-5 * time.Second), nil, "expired"},
		{"expired 4 s ago, within the skew", now.Add(-34 * time.Second), now.Add(-4 * time.Second), nil, ""},
		{"issued 6 s in the future", now.Add(6 * time.Second), now.Add(36 * time.Second), nil, "future"},
		{"issued 5 s in the future, within the skew", now.Add(5 * time.Second), now.Add(35 * time.Second), nil, ""},
		{"not valid for 6 s", now, now.Add(30 * time.Second), timeRef(now.Add(6 * time.Second)), "not valid yet"},
		{"not valid for 4 s, within the skew", now, now.Add(30 * time.Second), timeRef(now.Add(4 * time.Second)), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := assertionClaims(t, now)
			claims["iat"] = tc.iat.Unix()
			claims["exp"] = tc.exp.Unix()
			if tc.nbf != nil {
				claims["nbf"] = tc.nbf.Unix()
			}
			_, err := verifier.Verify(context.Background(), signer.Sign(t, claims))
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, server.ErrAssertionInvalid)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// Every claim is checked, with its type: an assertion is accepted only when it is proven
// to be valid.
func TestAssertionVerifierRefusesBadClaims(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	verifier := newTestVerifier(t, clock, signer)
	now := clock.Now()
	pki := newStationPKI(t)
	leaf, _ := pki.tenantA.NewLeaf(t, server.CertSpec{CommonName: "CP001"})

	nineCerts := make([]*x509.Certificate, 9)
	for i := range nineCerts {
		nineCerts[i] = pki.tenantA.Cert
	}

	set := func(name string, value any) func(map[string]any) {
		return func(claims map[string]any) { claims[name] = value }
	}
	remove := func(name string) func(map[string]any) {
		return func(claims map[string]any) { delete(claims, name) }
	}
	withCert := func(chain any) func(map[string]any) {
		return func(claims map[string]any) {
			claims["ocpp_sp"] = 3
			claims["auth"] = "cert"
			claims["x5c"] = chain
		}
	}
	urlSafe := strings.NewReplacer("+", "-", "/", "_").Replace(base64.StdEncoding.EncodeToString(leaf.Raw))
	if !strings.ContainsAny(urlSafe, "-_") {
		t.Fatal("the URL-safe encoding of the certificate needs a - or a _ for this test")
	}
	withNewline := base64.StdEncoding.EncodeToString(leaf.Raw)
	withNewline = withNewline[:64] + "\n" + withNewline[64:]
	// DER whose base64 needs padding, encoded without it
	unpadded := leaf.Raw
	for len(unpadded)%3 == 0 {
		unpadded = unpadded[:len(unpadded)-1]
	}

	cases := []struct {
		name    string
		change  func(map[string]any)
		wantErr string
	}{
		{"no iss", remove("iss"), "issuer"},
		{"unknown iss", set("iss", "router-3"), "issuer"},
		{"iss in another case", set("iss", "Router-1"), "issuer"},
		{"iss not a string", set("iss", 1), "issuer"},
		{"no aud", remove("aud"), "audience"},
		{"wrong aud", set("aud", "maeve"), "audience"},
		{"aud list without the gateway", set("aud", []string{"maeve", "other"}), "audience"},
		{"aud not a string", set("aud", 7), "audience"},
		{"no exp", remove("exp"), "exp"},
		{"exp as a string", set("exp", "1800000030"), "exp"},
		{"exp with a fraction", set("exp", 1800000030.5), "exp"},
		{"exp null", set("exp", nil), "exp"},
		{"exp far in the future", set("exp", int64(1)<<62), "exp"},
		{"no iat", remove("iat"), "iat"},
		{"iat zero", set("iat", 0), "iat"},
		{"iat negative", set("iat", int64(-9_000_000_000_000_000_000)), "iat"},
		{"nbf as a string", set("nbf", "now"), "nbf"},
		{"no jti", remove("jti"), "jti"},
		{"empty jti", set("jti", ""), "jti"},
		{"jti not a string", set("jti", 12), "jti"},
		{"jti of 129 bytes", set("jti", strings.Repeat("a", 129)), "jti is too long"},
		{"no sub", remove("sub"), "subject"},
		{"empty sub", set("sub", ""), "subject"},
		{"sub not a string", set("sub", []string{"CP001"}), "subject"},
		{"no host", remove("host"), "host"},
		{"empty host", set("host", ""), "host"},
		{"host of a port only", set("host", ":443"), "host"},
		{"host with a path", set("host", "a.example/ws"), "host"},
		{"host with a space", set("host", "a example"), "host"},
		{"host of 254 bytes", set("host", strings.Repeat("a", 254)), "host"},
		{"host not a string", set("host", true), "host"},
		{"no ocpp_sp", remove("ocpp_sp"), "ocpp_sp"},
		{"ocpp_sp 0", set("ocpp_sp", 0), "ocpp_sp"},
		{"ocpp_sp 4", set("ocpp_sp", 4), "ocpp_sp"},
		{"ocpp_sp as a string", set("ocpp_sp", "2"), "ocpp_sp"},
		{"ocpp_sp with a fraction", set("ocpp_sp", 2.5), "ocpp_sp"},
		{"ocpp_sp null", set("ocpp_sp", nil), "ocpp_sp"},
		{"no auth", remove("auth"), "auth"},
		{"auth router_verified", set("auth", "router_verified"), "auth"},
		{"auth in upper case", set("auth", "BASIC"), "auth"},
		{"auth empty", set("auth", ""), "auth"},
		{"x5c with basic auth", set("x5c", x5c(leaf)), "x5c with auth basic"},
		{"empty x5c with basic auth", set("x5c", []string{}), "x5c with auth basic"},
		{"cert without x5c", withCert(nil), "x5c"},
		{"cert with an empty x5c", withCert([]string{}), "x5c"},
		{"cert with x5c not a list", withCert(base64.StdEncoding.EncodeToString(leaf.Raw)), "x5c"},
		{"cert with a number in x5c", withCert([]any{1}), "x5c"},
		{"cert with 9 certificates", withCert(x5c(nineCerts...)), "more than 8"},
		{"cert with URL-safe base64", withCert([]string{urlSafe}), "standard base64"},
		{"cert with a line break in the base64", withCert([]string{withNewline}), "standard base64"},
		{"cert with base64 without padding", withCert([]string{base64.RawStdEncoding.EncodeToString(unpadded)}), "standard base64"},
		{"cert with what is not DER", withCert([]string{base64.StdEncoding.EncodeToString([]byte("not a certificate"))}), "not a certificate"},
		{"cert with PEM", withCert([]string{base64.StdEncoding.EncodeToString([]byte(server.PEMOf(leaf)))}), "not a certificate"},
		{"cert with an empty entry", withCert([]string{""}), "standard base64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := assertionClaims(t, now)
			tc.change(claims)
			if claims["x5c"] == nil && claims["auth"] == "cert" {
				delete(claims, "x5c")
			}
			_, err := verifier.Verify(context.Background(), signer.Sign(t, claims))
			assert.ErrorIs(t, err, server.ErrAssertionInvalid)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("8 certificates are accepted", func(t *testing.T) {
		claims := assertionClaims(t, now)
		withCert(x5c(append([]*x509.Certificate{leaf}, nineCerts[:7]...)...))(claims)
		got, err := verifier.Verify(context.Background(), signer.Sign(t, claims))
		require.NoError(t, err)
		assert.Len(t, got.Chain, 8)
	})

	t.Run("claims that are not an object", func(t *testing.T) {
		for _, payload := range []string{`[]`, `"claims"`, `null`, `{"iss":`} {
			_, err := verifier.Verify(context.Background(), signer.Sign(t, json.RawMessage(payload)))
			assert.ErrorIs(t, err, server.ErrAssertionInvalid, payload)
		}
	})
}

// The algorithm is EdDSA, the key one of the configured set that the key id names: an
// assertion cannot choose another algorithm or bring its own key.
func TestAssertionVerifierPinsTheAlgorithmAndTheKey(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	now := clock.Now()

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecJWK := map[string]any{
		"kty": "EC", "crv": "P-256", "kid": "ec-key", "alg": "ES256",
		"x": base64.RawURLEncoding.EncodeToString(ecKey.X.FillBytes(make([]byte, 32))),
		"y": base64.RawURLEncoding.EncodeToString(ecKey.Y.FillBytes(make([]byte, 32))),
	}
	rsJWK := signer.JWK()
	rsJWK["kid"], rsJWK["alg"] = "for-rs256", "RS256"
	encJWK := signer.JWK()
	encJWK["kid"], encJWK["use"] = "for-enc", "enc"
	keys, err := server.ParseAssertionKeys(keySet(t, signer.JWK(), ecJWK, rsJWK, encJWK))
	require.NoError(t, err)
	verifier, err := server.NewAssertionVerifier(server.AssertionVerifierConfig{Keys: keys, Issuers: []string{"router-1"}, Now: clock.Now})
	require.NoError(t, err)

	attacker := newAssertionSigner(t, "key-1")
	publicKey := []byte(signer.key.Public().(ed25519.PublicKey))
	hs256 := func(input []byte) []byte {
		mac := hmac.New(sha256.New, publicKey)
		mac.Write(input)
		return mac.Sum(nil)
	}
	es256 := func(input []byte) []byte {
		digest := sha256.Sum256(input)
		r, s, err := ecdsa.Sign(rand.Reader, ecKey, digest[:])
		require.NoError(t, err)
		return append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	}
	edSign := func(input []byte) []byte { return ed25519.Sign(signer.key, input) }
	header := func(fields ...any) map[string]any {
		h := map[string]any{"alg": "EdDSA", "kid": "key-1"}
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i+1] == nil {
				delete(h, fields[i].(string))
			} else {
				h[fields[i].(string)] = fields[i+1]
			}
		}
		return h
	}

	cases := []struct {
		name    string
		token   func(claims map[string]any) string
		wantErr string
	}{
		{"alg HS256 with the public key as the secret", func(c map[string]any) string {
			return signCompact(t, header("alg", "HS256"), c, hs256)
		}, "algorithm is not EdDSA"},
		{"alg none without a signature", func(c map[string]any) string {
			token := signCompact(t, header("alg", "none"), c, edSign)
			return token[:strings.LastIndex(token, ".")+1]
		}, "not a compact JWS"},
		{"alg none with a signature", func(c map[string]any) string {
			return signCompact(t, header("alg", "none"), c, edSign)
		}, "algorithm is not EdDSA"},
		{"alg ES256 with an EC key of the set", func(c map[string]any) string {
			return signCompact(t, header("alg", "ES256", "kid", "ec-key"), c, es256)
		}, "algorithm is not EdDSA"},
		{"alg RS256", func(c map[string]any) string {
			return signCompact(t, header("alg", "RS256"), c, edSign)
		}, "algorithm is not EdDSA"},
		{"alg in lower case", func(c map[string]any) string {
			return signCompact(t, header("alg", "eddsa"), c, edSign)
		}, "algorithm is not EdDSA"},
		{"no alg", func(c map[string]any) string {
			return signCompact(t, header("alg", nil), c, edSign)
		}, "algorithm is not EdDSA"},
		{"alg not a string", func(c map[string]any) string {
			return signCompact(t, header("alg", 1), c, edSign)
		}, "algorithm is not EdDSA"},
		{"EdDSA naming the EC key of the set", func(c map[string]any) string {
			return signCompact(t, header("kid", "ec-key"), c, edSign)
		}, "not an OKP key"},
		{"EdDSA naming a key for RS256", func(c map[string]any) string {
			return signCompact(t, header("kid", "for-rs256"), c, edSign)
		}, "not for EdDSA"},
		{"EdDSA naming a key for encryption", func(c map[string]any) string {
			return signCompact(t, header("kid", "for-enc"), c, edSign)
		}, "not for signatures"},
		{"no kid", func(c map[string]any) string {
			return signCompact(t, header("kid", nil), c, edSign)
		}, "no key id"},
		{"empty kid", func(c map[string]any) string {
			return signCompact(t, header("kid", ""), c, edSign)
		}, "no key id"},
		{"kid not a string", func(c map[string]any) string {
			return signCompact(t, header("kid", 1), c, edSign)
		}, "no key id"},
		{"kid of 257 bytes", func(c map[string]any) string {
			return signCompact(t, header("kid", strings.Repeat("k", 257)), c, edSign)
		}, "key id is too long"},
		{"unknown kid", func(c map[string]any) string {
			return signCompact(t, header("kid", "key-2"), c, edSign)
		}, "unknown key id"},
		{"signed by another key with the same kid", func(c map[string]any) string {
			return attacker.Sign(t, c)
		}, "signature does not verify"},
		{"a header jwk with the key of the signer", func(c map[string]any) string {
			return signCompact(t, header("jwk", attacker.JWK()), c, func(in []byte) []byte { return ed25519.Sign(attacker.key, in) })
		}, "unsupported header parameter jwk"},
		{"a header jwk on a valid signature", func(c map[string]any) string {
			return signCompact(t, header("jwk", signer.JWK()), c, edSign)
		}, "unsupported header parameter jwk"},
		{"a header jku", func(c map[string]any) string {
			return signCompact(t, header("jku", "https://attacker.example/jwks.json"), c, edSign)
		}, "unsupported header parameter jku"},
		{"a header x5u", func(c map[string]any) string {
			return signCompact(t, header("x5u", "https://attacker.example/cert.pem"), c, edSign)
		}, "unsupported header parameter x5u"},
		{"a header x5c", func(c map[string]any) string {
			return signCompact(t, header("x5c", []string{"MIIB"}), c, edSign)
		}, "unsupported header parameter x5c"},
		{"a header crit", func(c map[string]any) string {
			return signCompact(t, header("crit", []string{"exp"}), c, edSign)
		}, "unsupported header parameter crit"},
		{"a header b64", func(c map[string]any) string {
			return signCompact(t, header("b64", false), c, edSign)
		}, "unsupported header parameter b64"},
		{"a header that is not an object", func(c map[string]any) string {
			token := signer.Sign(t, c)
			_, rest, _ := strings.Cut(token, ".")
			return base64.RawURLEncoding.EncodeToString([]byte(`["EdDSA"]`)) + "." + rest
		}, "malformed header"},
		{"a changed payload", func(c map[string]any) string {
			token := signer.Sign(t, c)
			parts := strings.Split(token, ".")
			c["sub"] = "CP002"
			payload, err := json.Marshal(c)
			require.NoError(t, err)
			return parts[0] + "." + base64.RawURLEncoding.EncodeToString(payload) + "." + parts[2]
		}, "signature does not verify"},
		{"JSON serialization", func(c map[string]any) string {
			parts := strings.Split(signer.Sign(t, c), ".")
			return `{"protected":"` + parts[0] + `","payload":"` + parts[1] + `","signature":"` + parts[2] + `"}`
		}, "not a compact JWS"},
		{"two parts", func(c map[string]any) string {
			token := signer.Sign(t, c)
			return token[:strings.LastIndex(token, ".")]
		}, "not a compact JWS"},
		{"four parts", func(c map[string]any) string { return signer.Sign(t, c) + ".AAAA" }, "not a compact JWS"},
		{"padding", func(c map[string]any) string { return signer.Sign(t, c) + "==" }, "not a compact JWS"},
		{"a space in front", func(c map[string]any) string { return " " + signer.Sign(t, c) }, "not a compact JWS"},
		{"standard base64 characters", func(c map[string]any) string {
			return strings.Replace(signer.Sign(t, c), "_", "/", 1) + "+"
		}, "not a compact JWS"},
		{"longer than 128 KiB", func(c map[string]any) string {
			c["padding"] = strings.Repeat("x", 128<<10)
			return signer.Sign(t, c)
		}, "too long"},
		{"empty", func(map[string]any) string { return "" }, "no assertion"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verifier.Verify(context.Background(), tc.token(assertionClaims(t, now)))
			assert.ErrorIs(t, err, server.ErrAssertionInvalid)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("the valid assertion of the same set is accepted", func(t *testing.T) {
		_, err := verifier.Verify(context.Background(), signer.Sign(t, assertionClaims(t, now)))
		assert.NoError(t, err)
	})
}

// An assertion is accepted once. Its id is kept until the assertion has expired (with the
// skew), and the number of ids that are kept is bounded: when the cache is full, a new
// assertion is refused, and none that is kept is forgotten.
func TestAssertionVerifierRefusesAReplay(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	verifier := newTestVerifier(t, clock, signer)
	ctx := context.Background()

	claims := assertionClaims(t, clock.Now())
	token := signer.Sign(t, claims)
	_, err := verifier.Verify(ctx, token)
	require.NoError(t, err)

	_, err = verifier.Verify(ctx, token)
	assert.ErrorIs(t, err, server.ErrAssertionReplayed)
	assert.ErrorIs(t, err, server.ErrAssertionInvalid)

	// another assertion with the same id: also a replay
	again := assertionClaims(t, clock.Now())
	again["jti"] = claims["jti"]
	again["sub"] = "CP002"
	_, err = verifier.Verify(ctx, signer.Sign(t, again))
	assert.ErrorIs(t, err, server.ErrAssertionReplayed)

	// the same id of another router instance is another assertion
	other := assertionClaims(t, clock.Now())
	other["jti"] = claims["jti"]
	other["iss"] = "router-2"
	_, err = verifier.Verify(ctx, signer.Sign(t, other))
	assert.NoError(t, err)

	// within the skew after exp the assertion is still a replay
	clock.Advance(34 * time.Second)
	_, err = verifier.Verify(ctx, token)
	assert.ErrorIs(t, err, server.ErrAssertionReplayed)

	// later it is expired, and its id is forgotten: a new assertion may use it
	clock.Advance(time.Second)
	_, err = verifier.Verify(ctx, token)
	assert.ErrorContains(t, err, "expired")
	reused := assertionClaims(t, clock.Now())
	reused["jti"] = claims["jti"]
	_, err = verifier.Verify(ctx, signer.Sign(t, reused))
	assert.NoError(t, err)
}

func TestAssertionReplayCacheIsBounded(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	keys, err := server.ParseAssertionKeys(keySet(t, signer.JWK()))
	require.NoError(t, err)
	verifier, err := server.NewAssertionVerifier(server.AssertionVerifierConfig{
		Keys: keys, Issuers: []string{"router-1"}, ReplayCacheSize: 3, Now: clock.Now,
	})
	require.NoError(t, err)
	ctx := context.Background()

	var accepted []string
	for i := 0; i < 3; i++ {
		claims := assertionClaims(t, clock.Now())
		claims["exp"] = clock.Now().Add(time.Duration(20+10*i) * time.Second).Unix()
		token := signer.Sign(t, claims)
		_, err := verifier.Verify(ctx, token)
		require.NoError(t, err)
		accepted = append(accepted, token)
		clock.Advance(time.Second)
	}

	// full: a new assertion is refused, not because it is invalid
	fourth := signer.Sign(t, assertionClaims(t, clock.Now()))
	_, err = verifier.Verify(ctx, fourth)
	assert.ErrorIs(t, err, server.ErrAssertionReplayCacheFull)
	assert.NotErrorIs(t, err, server.ErrAssertionInvalid)

	// nothing that is kept was forgotten
	for _, token := range accepted {
		_, err := verifier.Verify(ctx, token)
		assert.ErrorIs(t, err, server.ErrAssertionReplayed)
	}

	// once the first one has expired (exp 20 s, skew 5 s) there is room for one
	clock.Advance(22 * time.Second)
	_, err = verifier.Verify(ctx, fourth)
	assert.NoError(t, err)
	_, err = verifier.Verify(ctx, signer.Sign(t, assertionClaims(t, clock.Now())))
	assert.ErrorIs(t, err, server.ErrAssertionReplayCacheFull)
}

func TestAssertionReplayCacheUnderConcurrentUse(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	verifier := newTestVerifier(t, clock, signer)
	token := signer.Sign(t, assertionClaims(t, clock.Now()))

	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := 0
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := verifier.Verify(context.Background(), token); err == nil {
				mu.Lock()
				accepted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, accepted, "the same assertion was accepted more than once")
}

func TestNewAssertionVerifierRefusesABadConfiguration(t *testing.T) {
	signer := newAssertionSigner(t, "key-1")
	keys, err := server.ParseAssertionKeys(keySet(t, signer.JWK()))
	require.NoError(t, err)

	cases := map[string]server.AssertionVerifierConfig{
		"no keys":               {Issuers: []string{"router-1"}},
		"no issuers":            {Keys: keys},
		"an empty issuer":       {Keys: keys, Issuers: []string{"router-1", ""}},
		"an issuer with spaces": {Keys: keys, Issuers: []string{" router-1"}},
		"negative lifetime":     {Keys: keys, Issuers: []string{"router-1"}, MaxLifetime: -time.Second},
		"negative skew":         {Keys: keys, Issuers: []string{"router-1"}, ClockSkew: -time.Second},
		"negative cache size":   {Keys: keys, Issuers: []string{"router-1"}, ReplayCacheSize: -1},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := server.NewAssertionVerifier(cfg)
			assert.Error(t, err)
		})
	}
}

// failingKeys are keys that cannot be loaded.
type failingKeys struct{}

func (failingKeys) PublicKey(context.Context, string) (ed25519.PublicKey, error) {
	return nil, server.ErrAssertionKeysUnavailable
}

func TestAssertionVerifierWithoutKeys(t *testing.T) {
	clock := newTestClock()
	signer := newAssertionSigner(t, "key-1")
	verifier, err := server.NewAssertionVerifier(server.AssertionVerifierConfig{Keys: failingKeys{}, Issuers: []string{"router-1"}, Now: clock.Now})
	require.NoError(t, err)
	_, err = verifier.Verify(context.Background(), signer.Sign(t, assertionClaims(t, clock.Now())))
	assert.ErrorIs(t, err, server.ErrAssertionKeysUnavailable)
	assert.False(t, errors.Is(err, server.ErrAssertionInvalid))
}

// timeRef returns a pointer to the time.
func timeRef(t time.Time) *time.Time {
	return &t
}
