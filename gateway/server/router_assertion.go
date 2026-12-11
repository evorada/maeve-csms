// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/jwa"
	"github.com/lestrrat-go/jwx/jws"
	"github.com/thoughtworks/maeve-csms/gateway/registry"
)

// HeaderStationAssertion is the header in which an OCPP router sends its signed assertion
// about the charge station whose connection it forwards. Only the router listener reads
// it: the listeners that charge stations connect to never do.
const HeaderStationAssertion = "X-Station-Assertion"

// RouterAudience is the audience ("aud") that a station assertion must name.
const RouterAudience = "maeve-gateway"

// The values of the "auth" claim of a station assertion: how the charge station
// authenticated to the router.
const (
	// AssertionAuthBasic: the charge station sent HTTP basic auth, and the router
	// forwards its Authorization header unchanged.
	AssertionAuthBasic = "basic"
	// AssertionAuthCert: the charge station presented a client certificate, which is in
	// the "x5c" claim.
	AssertionAuthCert = "cert"
)

const (
	// DefaultAssertionMaxLifetime is the longest accepted time between "iat" and "exp".
	DefaultAssertionMaxLifetime = 60 * time.Second
	// DefaultAssertionClockSkew is the leeway for "exp", "iat" and "nbf".
	DefaultAssertionClockSkew = 5 * time.Second
	// DefaultAssertionReplayCacheSize is the most assertions whose "jti" is remembered at
	// the same time.
	DefaultAssertionReplayCacheSize = 100_000

	// maxAssertionLength is the longest assertion that is looked at.
	maxAssertionLength = 128 << 10
	// maxAssertionKeyIdLength is the longest "kid" that is looked up.
	maxAssertionKeyIdLength = 256
	// maxAssertionJtiLength is the longest accepted "jti".
	maxAssertionJtiLength = 128
	// maxAssertionHostLength is the longest accepted "host".
	maxAssertionHostLength = 253
	// maxAssertionChainCertificates is the most certificates of "x5c", as many as a proxy
	// may pass on in X-Client-Cert-Chain.
	maxAssertionChainCertificates = maxOffloadedChainCertificates
	// maxNumericDate is the latest accepted time claim, 9999-12-31T23:59:59Z: the times are
	// compared without overflow.
	maxNumericDate = 253402300799
)

var (
	// ErrAssertionInvalid is wrapped by the error of an assertion that is refused. The
	// wrapping error names the check that failed, never a value of the assertion.
	ErrAssertionInvalid = errors.New("invalid station assertion")
	// ErrAssertionReplayed is the error of an assertion whose "jti" was seen before. It
	// wraps ErrAssertionInvalid.
	ErrAssertionReplayed = fmt.Errorf("%w: jti was used before", ErrAssertionInvalid)
	// ErrAssertionKeysUnavailable is returned while the keys of the router cannot be
	// loaded: no assertion can be checked then.
	ErrAssertionKeysUnavailable = errors.New("the signing keys of the router are not available")
	// ErrAssertionReplayCacheFull is returned when the replay cache holds as many
	// assertions as it may: an assertion is refused rather than an unexpired one
	// forgotten.
	ErrAssertionReplayCacheFull = errors.New("the replay cache of the station assertions is full")
)

// StationAssertion is what an OCPP router asserts about a charge station whose connection
// it forwards, after the assertion was verified.
type StationAssertion struct {
	// Issuer is the router instance ("iss").
	Issuer string
	// KeyId is the key that signed the assertion ("kid").
	KeyId string
	// Subject is the station id as the charge station used it at the router ("sub").
	Subject string
	// Host is the host that the charge station connected to at the router, normalized as
	// registry.NormalizeHost does it ("host"). It names the tenant.
	Host string
	// SecurityProfile is the OCPP security profile between the charge station and the
	// router ("ocpp_sp"): 1 (no TLS), 2 (TLS) or 3 (TLS with a client certificate).
	SecurityProfile int
	// Auth is how the charge station authenticated to the router: AssertionAuthBasic or
	// AssertionAuthCert ("auth").
	Auth string
	// Jti is the id of the assertion ("jti").
	Jti string
	// IssuedAt and ExpiresAt are "iat" and "exp".
	IssuedAt, ExpiresAt time.Time
	// Chain is the client certificate of the charge station and the certificates that it
	// presented after it ("x5c"); only for AssertionAuthCert. None of them is trusted: the
	// chain is verified against the trust of the tenant like a chain of a TLS handshake.
	Chain []*x509.Certificate
}

// AssertionKeys are the public keys with which routers sign their assertions.
type AssertionKeys interface {
	// PublicKey returns the Ed25519 public key with the key id. The error wraps
	// ErrAssertionInvalid when there is no such key or it cannot verify an assertion, and
	// is ErrAssertionKeysUnavailable when no keys could be loaded.
	PublicKey(ctx context.Context, kid string) (ed25519.PublicKey, error)
}

// AssertionVerifierConfig configures an AssertionVerifier.
type AssertionVerifierConfig struct {
	// Keys are the keys of the routers.
	Keys AssertionKeys
	// Issuers are the accepted "iss" values; at least one.
	Issuers []string
	// Audience must be one of the "aud" values; RouterAudience when empty.
	Audience string
	// MaxLifetime is the longest accepted time between "iat" and "exp";
	// DefaultAssertionMaxLifetime when zero.
	MaxLifetime time.Duration
	// ClockSkew is the leeway for "exp", "iat" and "nbf"; DefaultAssertionClockSkew when
	// zero.
	ClockSkew time.Duration
	// ReplayCacheSize is the most assertions that are remembered at the same time;
	// DefaultAssertionReplayCacheSize when zero.
	ReplayCacheSize int
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// AssertionVerifier verifies the station assertions of OCPP routers. The algorithm
// (EdDSA), the key type (OKP, Ed25519), the issuers and the audience are fixed by the
// configuration and never taken from an assertion or a key. Every assertion is accepted
// once: its "jti" is remembered until it expires.
type AssertionVerifier struct {
	keys        AssertionKeys
	issuers     []string
	audience    string
	maxLifetime time.Duration
	clockSkew   time.Duration
	now         func() time.Time
	seen        *replayCache
}

// NewAssertionVerifier returns a verifier with the configuration.
func NewAssertionVerifier(cfg AssertionVerifierConfig) (*AssertionVerifier, error) {
	if cfg.Keys == nil {
		return nil, errors.New("the keys of the routers must be set")
	}
	if len(cfg.Issuers) == 0 {
		return nil, errors.New("at least one issuer must be set")
	}
	for _, issuer := range cfg.Issuers {
		if issuer == "" || strings.TrimSpace(issuer) != issuer {
			return nil, fmt.Errorf("issuer %q is empty or has spaces around it", issuer)
		}
	}
	if cfg.MaxLifetime < 0 || cfg.ClockSkew < 0 || cfg.ReplayCacheSize < 0 {
		return nil, errors.New("the max lifetime, the clock skew and the replay cache size must not be negative")
	}
	v := &AssertionVerifier{
		keys:        cfg.Keys,
		issuers:     slices.Clone(cfg.Issuers),
		audience:    cfg.Audience,
		maxLifetime: cfg.MaxLifetime,
		clockSkew:   cfg.ClockSkew,
		now:         cfg.Now,
	}
	if v.audience == "" {
		v.audience = RouterAudience
	}
	if v.maxLifetime == 0 {
		v.maxLifetime = DefaultAssertionMaxLifetime
	}
	if v.clockSkew == 0 {
		v.clockSkew = DefaultAssertionClockSkew
	}
	if v.now == nil {
		v.now = time.Now
	}
	size := cfg.ReplayCacheSize
	if size == 0 {
		size = DefaultAssertionReplayCacheSize
	}
	v.seen = newReplayCache(size)
	return v, nil
}

// Verify checks a station assertion and returns what it asserts. Every assertion that is
// not proven to be valid is refused; an accepted one is never accepted again.
func (v *AssertionVerifier) Verify(ctx context.Context, raw string) (*StationAssertion, error) {
	if raw == "" {
		return nil, invalidAssertion("no assertion")
	}
	kid, err := checkAssertionHeader(raw)
	if err != nil {
		return nil, err
	}
	key, err := v.keys.PublicKey(ctx, kid)
	if err != nil {
		return nil, err
	}
	// the algorithm is the one of this verifier, whatever the header says
	payload, err := jws.Verify([]byte(raw), jwa.EdDSA, key)
	if err != nil {
		return nil, invalidAssertion("signature does not verify")
	}

	now := v.now()
	assertion, err := v.claims(payload, now)
	if err != nil {
		return nil, err
	}
	assertion.KeyId = kid

	// remembered as long as the assertion would be accepted: until exp and the skew
	if err := v.seen.add(assertion.Issuer+"\x00"+assertion.Jti, assertion.ExpiresAt.Add(v.clockSkew), now); err != nil {
		return nil, err
	}
	return assertion, nil
}

// checkAssertionHeader checks that the assertion is a compact JWS whose protected header
// asks for EdDSA with a key of the verifier, and returns the key id.
func checkAssertionHeader(raw string) (string, error) {
	if len(raw) > maxAssertionLength {
		return "", invalidAssertion("assertion is too long")
	}
	if !isCompactJWS(raw) {
		return "", invalidAssertion("not a compact JWS")
	}
	encoded, _, _ := strings.Cut(raw, ".")
	headerJSON, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", invalidAssertion("malformed header")
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(headerJSON, &header); err != nil || header == nil {
		return "", invalidAssertion("malformed header")
	}

	alg, err := stringField(header, "alg")
	if err != nil || alg != jwa.EdDSA.String() {
		return "", invalidAssertion("algorithm is not EdDSA")
	}
	// a key that the assertion brings along is never used, and an assertion that tries
	// is not accepted; nor is an extension that this verifier does not understand
	for _, name := range []string{"jwk", "jku", "x5u", "x5c", "crit", "b64"} {
		if _, ok := header[name]; ok {
			return "", invalidAssertion("unsupported header parameter " + name)
		}
	}
	kid, err := stringField(header, "kid")
	if err != nil || kid == "" {
		return "", invalidAssertion("no key id")
	}
	if len(kid) > maxAssertionKeyIdLength {
		return "", invalidAssertion("key id is too long")
	}
	return kid, nil
}

// isCompactJWS reports whether the token is made of exactly three parts of base64url
// characters without padding, none of them empty: a token without a signature is not one.
func isCompactJWS(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := 0; i < len(part); i++ {
			c := part[i]
			isBase64URL := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
			if !isBase64URL {
				return false
			}
		}
	}
	return true
}

// claims checks the claims of an assertion whose signature was verified, at the time now.
func (v *AssertionVerifier) claims(payload []byte, now time.Time) (*StationAssertion, error) {
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil || claims == nil {
		return nil, invalidAssertion("malformed claims")
	}

	a := &StationAssertion{}
	var err error

	if a.Issuer, err = stringField(claims, "iss"); err != nil || !slices.Contains(v.issuers, a.Issuer) {
		return nil, invalidAssertion("issuer is not accepted")
	}
	if !audienceContains(claims["aud"], v.audience) {
		return nil, invalidAssertion("wrong audience")
	}

	exp, expErr := numericDate(claims, "exp")
	iat, iatErr := numericDate(claims, "iat")
	if expErr != nil {
		return nil, invalidAssertion("no valid exp")
	}
	if iatErr != nil {
		return nil, invalidAssertion("no valid iat")
	}
	a.ExpiresAt, a.IssuedAt = time.Unix(exp, 0), time.Unix(iat, 0)
	if !now.Before(a.ExpiresAt.Add(v.clockSkew)) {
		return nil, invalidAssertion("expired")
	}
	if a.IssuedAt.After(now.Add(v.clockSkew)) {
		return nil, invalidAssertion("issued in the future")
	}
	if _, hasNbf := claims["nbf"]; hasNbf {
		nbf, err := numericDate(claims, "nbf")
		if err != nil {
			return nil, invalidAssertion("no valid nbf")
		}
		if time.Unix(nbf, 0).After(now.Add(v.clockSkew)) {
			return nil, invalidAssertion("not valid yet")
		}
	}
	if lifetime := a.ExpiresAt.Sub(a.IssuedAt); lifetime <= 0 || lifetime > v.maxLifetime {
		return nil, invalidAssertion("lifetime is not within the accepted one")
	}

	if a.Jti, err = stringField(claims, "jti"); err != nil || a.Jti == "" {
		return nil, invalidAssertion("no jti")
	}
	if len(a.Jti) > maxAssertionJtiLength {
		return nil, invalidAssertion("jti is too long")
	}
	if a.Subject, err = stringField(claims, "sub"); err != nil || a.Subject == "" {
		return nil, invalidAssertion("no subject")
	}

	host, err := stringField(claims, "host")
	if err != nil {
		return nil, invalidAssertion("no host")
	}
	if a.Host, err = assertedHost(host); err != nil {
		return nil, err
	}

	if a.SecurityProfile, err = intField(claims, "ocpp_sp"); err != nil || a.SecurityProfile < 1 || a.SecurityProfile > 3 {
		return nil, invalidAssertion("ocpp_sp is not 1, 2 or 3")
	}

	if a.Auth, err = stringField(claims, "auth"); err != nil {
		return nil, invalidAssertion("unknown auth")
	}
	x5c, hasX5c := claims["x5c"]
	switch a.Auth {
	case AssertionAuthBasic:
		if hasX5c {
			return nil, invalidAssertion("x5c with auth basic")
		}
	case AssertionAuthCert:
		if !hasX5c {
			return nil, invalidAssertion("no x5c with auth cert")
		}
		if a.Chain, err = certificateChain(x5c); err != nil {
			return nil, err
		}
	default:
		return nil, invalidAssertion("unknown auth")
	}
	return a, nil
}

// assertedHost returns the host of the "host" claim, normalized as the Host header of a
// direct connection is. Only the characters of a host name or of an IP address are
// accepted.
func assertedHost(host string) (string, error) {
	normalized := registry.NormalizeHost(host)
	if normalized == "" {
		return "", invalidAssertion("no host")
	}
	if len(normalized) > maxAssertionHostLength {
		return "", invalidAssertion("host is too long")
	}
	for i := 0; i < len(normalized); i++ {
		c := normalized[i]
		isHostChar := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == ':' || c == '[' || c == ']'
		if !isHostChar {
			return "", invalidAssertion("host is not a host name")
		}
	}
	return normalized, nil
}

// certificateChain decodes the "x5c" claim: a list of at most
// maxAssertionChainCertificates certificates, each base64 (standard alphabet, padded, no
// line breaks) of DER.
func certificateChain(x5c json.RawMessage) ([]*x509.Certificate, error) {
	var encoded []string
	if err := json.Unmarshal(x5c, &encoded); err != nil || len(encoded) == 0 {
		return nil, invalidAssertion("x5c is not a list of certificates")
	}
	if len(encoded) > maxAssertionChainCertificates {
		return nil, invalidAssertion(fmt.Sprintf("x5c has more than %d certificates", maxAssertionChainCertificates))
	}
	chain := make([]*x509.Certificate, 0, len(encoded))
	for _, text := range encoded {
		if !isStandardBase64(text) {
			return nil, invalidAssertion("x5c entry is not standard base64")
		}
		der, err := base64.StdEncoding.Strict().DecodeString(text)
		if err != nil {
			return nil, invalidAssertion("x5c entry is not standard base64")
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, invalidAssertion("x5c entry is not a certificate")
		}
		chain = append(chain, cert)
	}
	return chain, nil
}

// isStandardBase64 reports whether the text has only characters of the standard base64
// alphabet and padding: the URL alphabet and line breaks are not accepted.
func isStandardBase64(text string) bool {
	if text == "" {
		return false
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		isBase64 := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '='
		if !isBase64 {
			return false
		}
	}
	return true
}

// audienceContains reports whether "aud", a string or a list of strings, holds audience.
func audienceContains(raw json.RawMessage, audience string) bool {
	if raw == nil {
		return false
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return single == audience
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return false
	}
	return slices.Contains(list, audience)
}

// stringField returns the string field of a JSON object; an error when it is missing or
// not a string.
func stringField(fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", fmt.Errorf("no %s", name)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || string(raw) == "null" {
		return "", fmt.Errorf("%s is not a string", name)
	}
	return value, nil
}

// intField returns the integer field of a JSON object; an error when it is missing or not
// an integer.
func intField(fields map[string]json.RawMessage, name string) (int, error) {
	raw, ok := fields[name]
	if !ok {
		return 0, fmt.Errorf("no %s", name)
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil || string(raw) == "null" {
		return 0, fmt.Errorf("%s is not an integer", name)
	}
	return value, nil
}

// numericDate returns a time claim in whole seconds since the epoch, after 1970 and before
// the year 10000.
func numericDate(fields map[string]json.RawMessage, name string) (int64, error) {
	raw, ok := fields[name]
	if !ok {
		return 0, fmt.Errorf("no %s", name)
	}
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil || string(raw) == "null" {
		return 0, fmt.Errorf("%s is not an integer", name)
	}
	if value <= 0 || value > maxNumericDate {
		return 0, fmt.Errorf("%s is out of range", name)
	}
	return value, nil
}

func invalidAssertion(reason string) error {
	return fmt.Errorf("%w: %s", ErrAssertionInvalid, reason)
}
