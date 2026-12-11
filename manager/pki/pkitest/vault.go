// SPDX-License-Identifier: Apache-2.0

package pkitest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Vault stands in for HashiCorp Vault in tests: the login of the Kubernetes auth method,
// the renewal of a token, the keys and the signatures of a Transit engine, made with
// real keys that never leave the fake, and the reading of the secrets of a KV engine of
// version 2.
type Vault struct {
	// URL is the address of the fake.
	URL string
	// CACertPem is the certificate that the fake presents when it was made with
	// NewTLSVault, as the CA certificate to trust.
	CACertPem string

	mu sync.Mutex
	// what a login must present, and what a token is
	role       string
	jwt        string
	authMount  string
	rootToken  string
	tokenTTL   int
	renewable  bool
	tokens     map[string]bool
	tokenCount int
	// the Transit mounts and their keys, by "mount/name"
	mounts map[string]bool
	keys   map[string]*vaultKey
	// the secrets of the KV engines, by "mount/data/path"; nil for a secret whose current
	// version was deleted
	secrets map[string]map[string]any
	// what was asked
	requests  []VaultRequest
	intercept func(w http.ResponseWriter, r VaultRequest) bool
}

// VaultRequest is a request that the fake received.
type VaultRequest struct {
	Method string
	// Path is the path after "/v1/".
	Path string
	// Token and Namespace are the headers X-Vault-Token and X-Vault-Namespace.
	Token     string
	Namespace string
	// Body is the JSON object of the request, nil when it had none.
	Body map[string]any
}

type vaultKey struct {
	keyType         string
	exportable      bool
	plaintextBackup bool
	versions        []crypto.Signer
}

// The defaults of a fake Vault.
const (
	// VaultRole is the role that a login must name, and VaultServiceAccountToken the
	// token of the service account that it must present.
	VaultRole                = "maeve-manager"
	VaultServiceAccountToken = "jwt-of-the-service-account" // #nosec G101 -- a test value, not a credential
	// VaultAuthMount is where the Kubernetes auth method is mounted, and
	// VaultTransitMount where the Transit engine is.
	VaultAuthMount    = "kubernetes"
	VaultTransitMount = "transit"
	// VaultRootToken is a token that is always valid, for the token auth method.
	VaultRootToken = "root-token-of-the-fake" // #nosec G101 -- a test value, not a credential
)

// NewVault starts a fake Vault that is stopped when the test ends. A token of a login
// lives an hour and can be renewed.
func NewVault(t testing.TB) *Vault {
	t.Helper()
	v := newVault()
	server := httptest.NewServer(v)
	t.Cleanup(server.Close)
	v.URL = server.URL
	return v
}

// NewTLSVault is NewVault with TLS: CACertPem is the certificate to trust.
func NewTLSVault(t testing.TB) *Vault {
	t.Helper()
	v := newVault()
	server := httptest.NewTLSServer(v)
	t.Cleanup(server.Close)
	v.URL = server.URL
	v.CACertPem = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	return v
}

func newVault() *Vault {
	return &Vault{
		role:      VaultRole,
		jwt:       VaultServiceAccountToken,
		authMount: VaultAuthMount,
		rootToken: VaultRootToken,
		tokenTTL:  3600,
		renewable: true,
		tokens:    make(map[string]bool),
		mounts:    map[string]bool{VaultTransitMount: true},
		keys:      make(map[string]*vaultKey),
		secrets:   make(map[string]map[string]any),
	}
}

// SetTokenLifetime sets how many seconds the token of a login lives, and whether it can
// be renewed. Zero seconds is a token that does not end.
func (v *Vault) SetTokenLifetime(seconds int, renewable bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.tokenTTL, v.renewable = seconds, renewable
}

// SetServiceAccountToken sets the token of the service account that a login must
// present from now on.
func (v *Vault) SetServiceAccountToken(jwt string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.jwt = jwt
}

// AddTransitMount mounts another Transit engine.
func (v *Vault) AddTransitMount(mount string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.mounts[mount] = true
}

// SetSecret puts a secret at path into the KV engine of version 2 that is mounted at
// mount. With nil for data it is a secret whose current version was deleted.
func (v *Vault) SetSecret(mount, path string, data map[string]any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.secrets[mount+"/data/"+path] = data
}

// RevokeTokens makes every token of a login invalid.
func (v *Vault) RevokeTokens() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.tokens = make(map[string]bool)
}

// Intercept has handle see every request before the fake answers it. When handle returns
// true it has answered the request. Nil removes it.
func (v *Vault) Intercept(handle func(w http.ResponseWriter, r VaultRequest) bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.intercept = handle
}

// Requests returns the requests that the fake received, in their order.
func (v *Vault) Requests() []VaultRequest {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]VaultRequest(nil), v.requests...)
}

// RequestsTo returns the requests whose path is path.
func (v *Vault) RequestsTo(path string) []VaultRequest {
	var found []VaultRequest
	for _, r := range v.Requests() {
		if r.Path == path {
			found = append(found, r)
		}
	}
	return found
}

// Logins returns how many logins succeeded.
func (v *Vault) Logins() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.tokenCount
}

// AddKey puts a Transit key of the type into the mount, as if someone had created it
// before: "ecdsa-p256", "ecdsa-p384", "ecdsa-p521" or "rsa-2048".
func (v *Vault) AddKey(t testing.TB, mount, name, keyType string, exportable bool) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	key := &vaultKey{keyType: keyType, exportable: exportable}
	signer, err := newVaultKeyVersion(keyType)
	require.NoError(t, err)
	key.versions = append(key.versions, signer)
	v.keys[mount+"/"+name] = key
}

// Rotate gives the key a new version, which becomes its latest, and returns it.
func (v *Vault) Rotate(t testing.TB, mount, name string) int {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	key := v.keys[mount+"/"+name]
	require.NotNil(t, key, "no key %s/%s", mount, name)
	signer, err := newVaultKeyVersion(key.keyType)
	require.NoError(t, err)
	key.versions = append(key.versions, signer)
	return len(key.versions)
}

// DeleteKey removes the key.
func (v *Vault) DeleteKey(mount, name string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.keys, mount+"/"+name)
}

// PublicKey returns the public key of a version of the key, nil when there is none.
func (v *Vault) PublicKey(mount, name string, version int) crypto.PublicKey {
	v.mu.Lock()
	defer v.mu.Unlock()
	key := v.keys[mount+"/"+name]
	if key == nil || version < 1 || version > len(key.versions) {
		return nil
	}
	return key.versions[version-1].Public()
}

// KeyNames returns the names of the keys of the mount.
func (v *Vault) KeyNames(mount string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	var names []string
	for id := range v.keys {
		if name, ok := strings.CutPrefix(id, mount+"/"); ok {
			names = append(names, name)
		}
	}
	return names
}

func newVaultKeyVersion(keyType string) (crypto.Signer, error) {
	switch keyType {
	case "ecdsa-p256":
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "ecdsa-p384":
		return ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	case "ecdsa-p521":
		return ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	case "rsa-2048":
		return rsa.GenerateKey(rand.Reader, 2048)
	default:
		return nil, fmt.Errorf("the fake Vault has no keys of the type %q", keyType)
	}
}

// ServeHTTP answers a request as Vault would.
func (v *Vault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	request := VaultRequest{
		Method:    r.Method,
		Path:      strings.TrimPrefix(r.URL.Path, "/v1/"),
		Token:     r.Header.Get("X-Vault-Token"),
		Namespace: r.Header.Get("X-Vault-Namespace"),
	}
	if body, err := io.ReadAll(r.Body); err == nil && len(body) > 0 {
		_ = json.Unmarshal(body, &request.Body)
	}

	v.mu.Lock()
	v.requests = append(v.requests, request)
	intercept := v.intercept
	v.mu.Unlock()
	if intercept != nil && intercept(w, request) {
		return
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	write := r.Method == http.MethodPut || r.Method == http.MethodPost
	switch {
	case !strings.HasPrefix(r.URL.Path, "/v1/"):
		vaultErrors(w, http.StatusNotFound)
	case request.Path == "auth/"+v.authMount+"/login" && write:
		v.login(w, request)
	case !v.tokens[request.Token] && request.Token != v.rootToken:
		vaultErrors(w, http.StatusForbidden, "permission denied")
	case request.Path == "auth/token/renew-self" && write:
		v.auth(w, request.Token)
	case !write && v.secret(w, request):
	default:
		v.transit(w, request, write)
	}
}

func (v *Vault) login(w http.ResponseWriter, request VaultRequest) {
	if request.Body["role"] != v.role || request.Body["jwt"] != v.jwt {
		vaultErrors(w, http.StatusForbidden, "permission denied")
		return
	}
	v.tokenCount++
	token := "token-of-login-" + strconv.Itoa(v.tokenCount)
	v.tokens[token] = true
	v.auth(w, token)
}

func (v *Vault) auth(w http.ResponseWriter, token string) {
	vaultJSON(w, map[string]any{"auth": map[string]any{
		"client_token":   token,
		"accessor":       "accessor-of-" + token,
		"policies":       []string{"default", "station-pki"},
		"lease_duration": v.tokenTTL,
		"renewable":      v.renewable,
	}})
}

// secret answers the reading of a secret of a KV engine of version 2, and reports whether
// the path is one.
func (v *Vault) secret(w http.ResponseWriter, request VaultRequest) bool {
	data, found := v.secrets[request.Path]
	if !found {
		return false
	}
	if data == nil {
		// as Vault answers for a version that was deleted: not found, with its metadata
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"data":     nil,
			"metadata": map[string]any{"version": 1, "deletion_time": "2024-01-01T00:00:00Z", "destroyed": false},
		}})
		return true
	}
	vaultJSON(w, map[string]any{"data": map[string]any{
		"data":     data,
		"metadata": map[string]any{"version": 1, "deletion_time": "", "destroyed": false},
	}})
	return true
}

func (v *Vault) transit(w http.ResponseWriter, request VaultRequest, write bool) {
	mount, rest, found := "", "", false
	for _, kind := range []string{"/keys/", "/sign/"} {
		if i := strings.Index(request.Path, kind); i > 0 && v.mounts[request.Path[:i]] {
			mount, rest, found = request.Path[:i], request.Path[i+1:], true
			break
		}
	}
	if !found {
		vaultErrors(w, http.StatusNotFound, "no handler for route")
		return
	}
	parts := strings.Split(rest, "/")
	switch {
	case parts[0] == "keys" && len(parts) == 2 && write:
		id := mount + "/" + parts[1]
		if v.keys[id] == nil {
			keyType, _ := request.Body["type"].(string)
			signer, err := newVaultKeyVersion(keyType)
			if err != nil {
				vaultErrors(w, http.StatusBadRequest, err.Error())
				return
			}
			exportable, _ := request.Body["exportable"].(bool)
			backup, _ := request.Body["allow_plaintext_backup"].(bool)
			v.keys[id] = &vaultKey{keyType: keyType, exportable: exportable, plaintextBackup: backup, versions: []crypto.Signer{signer}}
		}
		w.WriteHeader(http.StatusNoContent)
	case parts[0] == "keys" && len(parts) == 2 && request.Method == http.MethodGet:
		key := v.keys[mount+"/"+parts[1]]
		if key == nil {
			vaultErrors(w, http.StatusNotFound)
			return
		}
		versions := make(map[string]any)
		for i, signer := range key.versions {
			der, err := x509.MarshalPKIXPublicKey(signer.Public())
			if err != nil {
				vaultErrors(w, http.StatusInternalServerError, err.Error())
				return
			}
			versions[strconv.Itoa(i+1)] = map[string]any{
				"creation_time": time.Now().UTC().Format(time.RFC3339Nano),
				"name":          key.keyType,
				"public_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
			}
		}
		vaultJSON(w, map[string]any{"data": map[string]any{
			"name":                   parts[1],
			"type":                   key.keyType,
			"exportable":             key.exportable,
			"allow_plaintext_backup": key.plaintextBackup,
			"deletion_allowed":       false,
			"latest_version":         len(key.versions),
			"min_available_version":  0,
			"supports_signing":       true,
			"keys":                   versions,
		}})
	case parts[0] == "sign" && len(parts) == 3 && write:
		v.sign(w, request, v.keys[mount+"/"+parts[1]], parts[2])
	default:
		vaultErrors(w, http.StatusNotFound, "unsupported path")
	}
}

func (v *Vault) sign(w http.ResponseWriter, request VaultRequest, key *vaultKey, algorithm string) {
	if key == nil {
		vaultErrors(w, http.StatusBadRequest, "signing key not found")
		return
	}
	hash, ok := map[string]crypto.Hash{"sha2-256": crypto.SHA256, "sha2-384": crypto.SHA384, "sha2-512": crypto.SHA512}[algorithm]
	input, _ := request.Body["input"].(string)
	digest, err := base64.StdEncoding.DecodeString(input)
	prehashed, _ := request.Body["prehashed"].(bool)
	if !ok || err != nil || !prehashed || len(digest) != hash.Size() || request.Body["marshaling_algorithm"] != "asn1" {
		vaultErrors(w, http.StatusBadRequest, "the fake Vault signs a prehashed input with asn1 marshaling only")
		return
	}
	version := len(key.versions)
	if asked, ok := request.Body["key_version"].(float64); ok && asked != 0 {
		version = int(asked)
	}
	if version < 1 || version > len(key.versions) {
		vaultErrors(w, http.StatusBadRequest, "cannot sign: version is too new or too old")
		return
	}
	signature, err := key.versions[version-1].Sign(rand.Reader, digest, hash)
	if err != nil {
		vaultErrors(w, http.StatusInternalServerError, err.Error())
		return
	}
	vaultJSON(w, map[string]any{"data": map[string]any{
		"signature":   "vault:v" + strconv.Itoa(version) + ":" + base64.StdEncoding.EncodeToString(signature),
		"key_version": version,
	}})
}

func vaultJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func vaultErrors(w http.ResponseWriter, status int, errors ...string) {
	if errors == nil {
		errors = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": errors})
}

// VaultErrors answers a request with a status and the errors of Vault, for Intercept.
func VaultErrors(w http.ResponseWriter, status int, errors ...string) {
	vaultErrors(w, status, errors...)
}

// VaultJSON answers a request with a JSON body, for Intercept.
func VaultJSON(w http.ResponseWriter, body any) {
	vaultJSON(w, body)
}
