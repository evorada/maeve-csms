// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/lestrrat-go/jwx/jwa"
	"github.com/lestrrat-go/jwx/jwk"
	"golang.org/x/exp/slog"
)

const (
	// maxAssertionKeySetBytes is the longest key set that is read, from a file or a URL.
	maxAssertionKeySetBytes = 1 << 20

	// DefaultAssertionKeysFetchTimeout bounds one request for the key set of a URL.
	DefaultAssertionKeysFetchTimeout = 5 * time.Second
	// DefaultAssertionKeysRefreshInterval is the age after which the key set of a URL is
	// fetched again when it is used: a key that the routers no longer publish stops being
	// accepted within about this time.
	DefaultAssertionKeysRefreshInterval = 5 * time.Minute
	// DefaultAssertionKeysUnknownKeyInterval is the shortest time after a key set was
	// fetched before an assertion with an unknown key id makes the verifier fetch it
	// again: a flood of unknown key ids sends at most one request in this time.
	DefaultAssertionKeysUnknownKeyInterval = 30 * time.Second
	// DefaultAssertionKeysRetryInterval is the shortest time after a fetch that failed
	// before the next one.
	DefaultAssertionKeysRetryInterval = 5 * time.Second
)

// OpenAssertionKeys returns the keys of the routers at location: a file
// ("file:///etc/router/jwks.json"), read once now, or a JWKS URL ("https://…"), fetched
// now and kept up to date (see RemoteAssertionKeys). A file that cannot be read, holds a
// private key or no Ed25519 key that can verify an assertion is an error. http:// and
// every other scheme are refused.
func OpenAssertionKeys(ctx context.Context, location string) (AssertionKeys, error) {
	u, err := url.Parse(location)
	if err != nil {
		return nil, errors.New("not a file:// or https:// URL")
	}
	switch u.Scheme {
	case "file":
		if u.Host != "" || u.User != nil || !filepath.IsAbs(u.Path) {
			return nil, errors.New("a file URL must name an absolute path, e.g. file:///etc/router/jwks.json")
		}
		return LoadAssertionKeysFile(u.Path)
	case "https":
		return NewRemoteAssertionKeys(ctx, RemoteAssertionKeysConfig{URL: location})
	case "http":
		return nil, errors.New("http:// is refused: the keys that admit charge stations must not be fetched without TLS; use https:// or file://")
	default:
		return nil, errors.New("not a file:// or https:// URL")
	}
}

// assertionKeySet are the Ed25519 public keys of a JWK set by key id. A key that cannot
// verify an assertion is kept with the reason, so that an assertion that names it is
// refused for that reason.
type assertionKeySet struct {
	keys     map[string]ed25519.PublicKey
	unusable map[string]string
}

// publicKey returns the key with the id.
func (s *assertionKeySet) publicKey(kid string) (ed25519.PublicKey, error) {
	if key, ok := s.keys[kid]; ok {
		return key, nil
	}
	if reason, ok := s.unusable[kid]; ok {
		return nil, invalidAssertion(reason)
	}
	return nil, invalidAssertion("unknown key id")
}

// has reports whether the set has a key that can verify assertions with the id.
func (s *assertionKeySet) has(kid string) bool {
	_, ok := s.keys[kid]
	return ok
}

// parseAssertionKeySet reads a JWK set (or one JWK) and returns its keys. A key is used
// when it has a key id, is an OKP public key on Ed25519, and does not say that it is for
// another algorithm (alg) or use. A private key and a key id that appears twice are not
// used. privateKeys counts the private keys; the warnings name the keys that are not used.
func parseAssertionKeySet(data []byte) (set *assertionKeySet, privateKeys int, warnings []string, err error) {
	parsed, err := jwk.Parse(data)
	if err != nil {
		return nil, 0, nil, errors.New("not a JWK set")
	}
	set = &assertionKeySet{keys: make(map[string]ed25519.PublicKey), unusable: make(map[string]string)}
	for i := 0; i < parsed.Len(); i++ {
		key, ok := parsed.Get(i)
		if !ok {
			continue
		}
		private := isPrivateKey(key)
		if private {
			privateKeys++
		}
		kid := key.KeyID()
		if kid == "" {
			warnings = append(warnings, fmt.Sprintf("key #%d has no kid and is not used", i))
			continue
		}
		if _, dup := set.keys[kid]; dup || set.unusable[kid] != "" {
			delete(set.keys, kid)
			set.unusable[kid] = "key id appears more than once in the key set"
			warnings = append(warnings, fmt.Sprintf("key id %q appears more than once and is not used", kid))
			continue
		}
		if private {
			set.unusable[kid] = "key is a private key or a shared secret"
			warnings = append(warnings, fmt.Sprintf("key %q is a private key or a shared secret and is not used", kid))
			continue
		}
		publicKey, reason := ed25519PublicKey(key)
		if reason != "" {
			set.unusable[kid] = reason
			warnings = append(warnings, fmt.Sprintf("key %q is not used: %s", kid, reason))
			continue
		}
		set.keys[kid] = publicKey
	}
	return set, privateKeys, warnings, nil
}

// isPrivateKey reports whether the JWK is a private key of any type, or a shared secret.
func isPrivateKey(key jwk.Key) bool {
	switch key.(type) {
	case jwk.RSAPrivateKey, jwk.ECDSAPrivateKey, jwk.OKPPrivateKey, jwk.SymmetricKey:
		return true
	}
	return false
}

// ed25519PublicKey returns the Ed25519 public key of the JWK, or why it cannot verify an
// assertion.
func ed25519PublicKey(key jwk.Key) (ed25519.PublicKey, string) {
	if key.KeyType() != jwa.OKP {
		return nil, "key is not an OKP key"
	}
	okpKey, ok := key.(jwk.OKPPublicKey)
	if !ok || okpKey.Crv() != jwa.Ed25519 {
		return nil, "key is not an Ed25519 key"
	}
	if alg := key.Algorithm(); alg != "" && alg != jwa.EdDSA.String() {
		return nil, "key is not for EdDSA"
	}
	if use := key.KeyUsage(); use != "" && use != string(jwk.ForSignature) {
		return nil, "key is not for signatures"
	}
	var publicKey ed25519.PublicKey
	if err := key.Raw(&publicKey); err != nil || len(publicKey) != ed25519.PublicKeySize {
		return nil, "key is not a valid Ed25519 public key"
	}
	return publicKey, ""
}

// StaticAssertionKeys are keys of the routers that do not change while the gateway runs.
type StaticAssertionKeys struct {
	set *assertionKeySet
}

// ParseAssertionKeys reads the keys of the routers from a JWK set (or one JWK). It is an
// error when the data is not a JWK set, holds a private key (the gateway must never hold
// the key that signs the assertions) or has no Ed25519 public key with a key id.
func ParseAssertionKeys(data []byte) (*StaticAssertionKeys, error) {
	set, privateKeys, warnings, err := parseAssertionKeySet(data)
	if err != nil {
		return nil, err
	}
	if privateKeys > 0 {
		return nil, errors.New("the key set holds a private key or a shared secret: give the gateway the public keys of the routers only")
	}
	if len(set.keys) == 0 {
		return nil, errors.New("the key set has no Ed25519 public key with a kid")
	}
	for _, warning := range warnings {
		slog.Warn("a key of the routers is not used", "reason", warning)
	}
	return &StaticAssertionKeys{set: set}, nil
}

// LoadAssertionKeysFile reads the keys of the routers from a JWK set file (see
// ParseAssertionKeys).
func LoadAssertionKeysFile(path string) (*StaticAssertionKeys, error) {
	//#nosec G304 - only files specified by the person running the application will be loaded
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading the keys of the routers: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxAssertionKeySetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading the keys of the routers: %w", err)
	}
	if len(data) > maxAssertionKeySetBytes {
		return nil, fmt.Errorf("the key set file %s is larger than %d bytes", path, maxAssertionKeySetBytes)
	}
	keys, err := ParseAssertionKeys(data)
	if err != nil {
		return nil, fmt.Errorf("the key set file %s: %w", path, err)
	}
	return keys, nil
}

// PublicKey returns the key with the id.
func (k *StaticAssertionKeys) PublicKey(_ context.Context, kid string) (ed25519.PublicKey, error) {
	return k.set.publicKey(kid)
}

// RemoteAssertionKeysConfig configures RemoteAssertionKeys. The intervals are the
// defaults (DefaultAssertionKeys*) when they are zero.
type RemoteAssertionKeysConfig struct {
	// URL is the https:// address of the JWK set of the routers.
	URL string
	// HTTPClient fetches the key set. Nil is a client with a timeout of FetchTimeout
	// that does not follow redirects and trusts the CAs of the system.
	HTTPClient *http.Client
	// FetchTimeout bounds one request for the key set.
	FetchTimeout time.Duration
	// RefreshInterval is the age after which the key set is fetched again when it is
	// used.
	RefreshInterval time.Duration
	// UnknownKeyInterval is the shortest time after the key set was fetched before an
	// unknown key id makes it fetched again.
	UnknownKeyInterval time.Duration
	// RetryInterval is the shortest time after a fetch that failed before the next one.
	RetryInterval time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// RemoteAssertionKeys are the keys of the routers of a JWKS URL. The key set is fetched
// when the keys are made, again when it is older than the refresh interval (a key that is
// no longer published stops being accepted), and when an assertion names a key id that
// it does not have (the routers may have added a key). Requests are rate-limited: at most
// one per unknown-key interval after an answer and one per retry interval after a failure,
// however many assertions ask, and only one at a time. When a fetch fails the keys of the
// last answer stay in use; before the first answer every assertion is refused with
// ErrAssertionKeysUnavailable.
type RemoteAssertionKeys struct {
	cfg RemoteAssertionKeysConfig

	// loaded is the key set of the last good answer, nil before the first one
	loaded atomic.Pointer[loadedAssertionKeys]
	// fetching is held by the one caller that fetches the key set
	fetching chan struct{}
	// nextFetch is the earliest time of the next request; only touched while fetching is
	// held
	nextFetch time.Time
	// requests counts the requests for the key set
	requests atomic.Int64
}

type loadedAssertionKeys struct {
	set *assertionKeySet
	at  time.Time
}

// NewRemoteAssertionKeys makes the keys of the URL and fetches them once. A key set that
// cannot be fetched now is not an error, only a warning: the gateway starts, and refuses
// the assertions of the routers until a fetch succeeds. A URL that is not https:// or has
// credentials in it is an error.
func NewRemoteAssertionKeys(ctx context.Context, cfg RemoteAssertionKeysConfig) (*RemoteAssertionKeys, error) {
	u, err := url.Parse(cfg.URL)
	// no credentials in the URL: it is written to the log
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, errors.New("the key set URL must be an https:// URL without credentials")
	}
	if cfg.FetchTimeout < 0 || cfg.RefreshInterval < 0 || cfg.UnknownKeyInterval < 0 || cfg.RetryInterval < 0 {
		return nil, errors.New("the intervals of the key set must not be negative")
	}
	if cfg.FetchTimeout == 0 {
		cfg.FetchTimeout = DefaultAssertionKeysFetchTimeout
	}
	if cfg.RefreshInterval == 0 {
		cfg.RefreshInterval = DefaultAssertionKeysRefreshInterval
	}
	if cfg.UnknownKeyInterval == 0 {
		cfg.UnknownKeyInterval = DefaultAssertionKeysUnknownKeyInterval
	}
	if cfg.RetryInterval == 0 {
		cfg.RetryInterval = DefaultAssertionKeysRetryInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{
			Timeout: cfg.FetchTimeout,
			// the key set is pinned to its URL
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}

	k := &RemoteAssertionKeys{cfg: cfg, fetching: make(chan struct{}, 1)}
	k.fetching <- struct{}{}
	err = k.fetch(ctx)
	<-k.fetching
	if err != nil {
		slog.Warn("could not load the keys of the routers: the router listener refuses every station assertion until they are loaded",
			"url", cfg.URL, "err", err.Error())
	}
	return k, nil
}

// Requests returns how many requests for the key set were sent.
func (k *RemoteAssertionKeys) Requests() int64 {
	return k.requests.Load()
}

// PublicKey returns the key with the id, fetching the key set first when it is old, when
// none was loaded yet, or when it does not have the key id (each as the rate limits
// allow).
func (k *RemoteAssertionKeys) PublicKey(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	loaded := k.loaded.Load()
	switch {
	case loaded == nil:
		loaded = k.refresh(ctx, true)
	case k.cfg.Now().Sub(loaded.at) >= k.cfg.RefreshInterval:
		// whoever comes first fetches; the others use the keys that they have
		loaded = k.refresh(ctx, false)
	}
	if loaded == nil {
		return nil, ErrAssertionKeysUnavailable
	}
	if !loaded.set.has(kid) {
		// the routers may have added a key since the key set was fetched
		if refreshed := k.refresh(ctx, true); refreshed != nil {
			loaded = refreshed
		}
	}
	return loaded.set.publicKey(kid)
}

// refresh fetches the key set unless the rate limits forbid it now, and returns the keys
// that are loaded afterwards (nil when there are none). With wait the caller waits for a
// fetch of another caller that is under way; without, it does not wait and uses the keys
// that are loaded.
func (k *RemoteAssertionKeys) refresh(ctx context.Context, wait bool) *loadedAssertionKeys {
	if wait {
		select {
		case k.fetching <- struct{}{}:
		case <-ctx.Done():
			return k.loaded.Load()
		}
	} else {
		select {
		case k.fetching <- struct{}{}:
		default:
			return k.loaded.Load()
		}
	}
	defer func() { <-k.fetching }()

	if k.cfg.Now().Before(k.nextFetch) {
		return k.loaded.Load()
	}
	if err := k.fetch(ctx); err != nil {
		slog.Warn("could not load the keys of the routers", "url", k.cfg.URL, "err", err.Error())
	}
	return k.loaded.Load()
}

// fetch asks for the key set and keeps it when it has a usable key. It sets the time of
// the next request. The caller holds fetching.
func (k *RemoteAssertionKeys) fetch(ctx context.Context) error {
	now := k.cfg.Now()
	k.nextFetch = now.Add(k.cfg.RetryInterval)
	k.requests.Add(1)

	// not bound to the request that asks: the callers that wait for this answer need it
	// also when that one goes away
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), k.cfg.FetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, k.cfg.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/jwk-set+json, application/json")
	res, err := k.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the key set URL answered %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxAssertionKeySetBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxAssertionKeySetBytes {
		return fmt.Errorf("the key set is larger than %d bytes", maxAssertionKeySetBytes)
	}
	set, privateKeys, warnings, err := parseAssertionKeySet(data)
	if err != nil {
		return err
	}
	for _, warning := range warnings {
		slog.Warn("a key of the routers is not used", "url", k.cfg.URL, "reason", warning)
	}
	if privateKeys > 0 {
		slog.Warn("the key set of the routers holds a private key or a shared secret: publish the public keys only", "url", k.cfg.URL)
	}
	if len(set.keys) == 0 {
		return errors.New("the key set has no Ed25519 public key with a kid")
	}

	k.loaded.Store(&loadedAssertionKeys{set: set, at: now})
	k.nextFetch = now.Add(k.cfg.UnknownKeyInterval)
	return nil
}
