// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/ocpiurl"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/pki"
)

const (
	// OcpiModeLegacy is the single-party OCPI 2.2 server of before (the default).
	OcpiModeLegacy = "legacy"
	// OcpiModeMultiParty is the OCPI 2.2.1 server of the CPO parties of every tenant.
	OcpiModeMultiParty = "multi_party"

	defaultOcpiMaxRequestBytes  = 1 << 20  // 1 MiB
	defaultOcpiMaxResponseBytes = 16 << 20 // 16 MiB
	defaultOcpiPeerTimeout      = "30s"
	//#nosec G101 - the name of the environment variable that has the keys, not a key
	defaultOcpiTokenKeys      = "env:OCPI_TOKEN_KEYS"
	defaultOcpiTokenALifetime = "720h"
	defaultOcpiPageLimit      = 100
)

type OcpiConfig struct {
	// Mode is "legacy" (also when empty) or "multi_party".
	Mode string `mapstructure:"mode" toml:"mode" validate:"oneof=legacy multi_party"`
	Addr string `mapstructure:"addr" toml:"addr" validate:"required"`

	// legacy mode only
	ExternalURL string `mapstructure:"external_url" toml:"external_url" validate:"required_if=Mode legacy"`
	CountryCode string `mapstructure:"country_code" toml:"country_code" validate:"required_if=Mode legacy"`
	PartyId     string `mapstructure:"party_id" toml:"party_id" validate:"required_if=Mode legacy"`

	// multi_party mode only
	PublicURLTemplate string               `mapstructure:"public_url_template" toml:"public_url_template" validate:"required_if=Mode multi_party"`
	MaxRequestBytes   int64                `mapstructure:"max_request_bytes" toml:"max_request_bytes"`
	Peer              OcpiPeerConfig       `mapstructure:"peer" toml:"peer"`
	Tokens            OcpiTokenConfig      `mapstructure:"tokens" toml:"tokens"`
	Pagination        OcpiPaginationConfig `mapstructure:"pagination" toml:"pagination"`
}

type OcpiPeerConfig struct {
	EgressProxyURL     string `mapstructure:"egress_proxy_url" toml:"egress_proxy_url" validate:"omitempty,url"`
	AllowDirect        bool   `mapstructure:"allow_direct" toml:"allow_direct"` // development only: no proxy
	AllowHTTP          bool   `mapstructure:"allow_http" toml:"allow_http"`     // development only: http:// peer URLs
	Timeout            string `mapstructure:"timeout" toml:"timeout"`
	MaxResponseBytes   int64  `mapstructure:"max_response_bytes" toml:"max_response_bytes"`
	InternalHostSuffix string `mapstructure:"internal_host_suffix" toml:"internal_host_suffix"`
}

type OcpiTokenConfig struct {
	// Keys is a secret reference ("file:/path", "env:NAME" or
	// "vault-kv://<mount>/<path>#<key>") to the key set "k1:<base64 of 32 bytes>,k2:...".
	Keys string `mapstructure:"keys" toml:"keys"`
	// ActiveKey is the id of the key that seals new tokens.
	ActiveKey      string `mapstructure:"active_key" toml:"active_key"`
	TokenALifetime string `mapstructure:"token_a_lifetime" toml:"token_a_lifetime"`
}

type OcpiPaginationConfig struct {
	DefaultLimit int `mapstructure:"default_limit" toml:"default_limit"`
	MaxLimit     int `mapstructure:"max_limit" toml:"max_limit"`
}

// applyDefaults sets the mode to legacy when it is empty and the defaults of the
// multi_party settings that are not set.
func (o *OcpiConfig) applyDefaults() {
	setDefault(&o.Mode, OcpiModeLegacy)
	setDefault(&o.MaxRequestBytes, defaultOcpiMaxRequestBytes)
	setDefault(&o.Peer.Timeout, defaultOcpiPeerTimeout)
	setDefault(&o.Peer.MaxResponseBytes, defaultOcpiMaxResponseBytes)
	setDefault(&o.Tokens.Keys, defaultOcpiTokenKeys)
	setDefault(&o.Tokens.TokenALifetime, defaultOcpiTokenALifetime)
	setDefault(&o.Pagination.DefaultLimit, defaultOcpiPageLimit)
	setDefault(&o.Pagination.MaxLimit, defaultOcpiPageLimit)
}

func setDefault[T comparable](field *T, value T) {
	var zero T
	if *field == zero {
		*field = value
	}
}

// ocpiSettings are the parsed multi_party settings.
type ocpiSettings struct {
	cpo  cpo.Config
	peer peer.ClientConfig
}

// parseOcpiConfig checks the multi_party settings without reading the token keys. It
// returns nil in legacy mode.
func parseOcpiConfig(o *OcpiConfig, storageType string, vault *pki.VaultClient) (*ocpiSettings, error) {
	if o.Mode != OcpiModeMultiParty {
		return nil, nil
	}
	if storageType == "firestore" {
		return nil, errors.New(`ocpi.mode "multi_party" needs a storage that keeps the OCPI parties and connections: the firestore storage keeps none`)
	}
	template, err := parsePublicURLTemplate(o.PublicURLTemplate)
	if err != nil {
		return nil, err
	}
	switch {
	case o.MaxRequestBytes < 0:
		return nil, fmt.Errorf("ocpi.max_request_bytes must be positive: %d", o.MaxRequestBytes)
	case o.Peer.MaxResponseBytes < 0:
		return nil, fmt.Errorf("ocpi.peer.max_response_bytes must be positive: %d", o.Peer.MaxResponseBytes)
	case o.Pagination.DefaultLimit < 1 || o.Pagination.MaxLimit < o.Pagination.DefaultLimit:
		return nil, fmt.Errorf("ocpi.pagination: default_limit (%d) must be at least 1 and at most max_limit (%d)",
			o.Pagination.DefaultLimit, o.Pagination.MaxLimit)
	case o.Peer.InternalHostSuffix != "" && !strings.HasPrefix(o.Peer.InternalHostSuffix, "."):
		return nil, fmt.Errorf(`ocpi.peer.internal_host_suffix must start with a dot, e.g. ".ocpi.example.com": %q`, o.Peer.InternalHostSuffix)
	case o.Tokens.ActiveKey == "":
		return nil, errors.New(`ocpi.tokens.active_key is required with ocpi.mode "multi_party": the id of the key of ocpi.tokens.keys that seals the tokens`)
	}
	if o.Peer.EgressProxyURL == "" {
		if !o.Peer.AllowDirect {
			return nil, errors.New(`ocpi.peer.egress_proxy_url is required with ocpi.mode "multi_party": every call to a peer goes through the egress proxy (ocpi.peer.allow_direct = true calls peers without one, for development only)`)
		}
		slog.Warn("ocpi: peers are called without an egress proxy (ocpi.peer.allow_direct): for development only")
	} else if proxy, err := url.Parse(o.Peer.EgressProxyURL); err != nil || proxy.Host == "" || (proxy.Scheme != "http" && proxy.Scheme != "https") {
		return nil, errors.New("ocpi.peer.egress_proxy_url must be an http or https URL with a host, e.g. http://egress-proxy.example.com:3128")
	}
	if o.Peer.AllowHTTP {
		slog.Warn("ocpi: peers may be called over http (ocpi.peer.allow_http): for development only")
	}
	settings := &ocpiSettings{
		cpo: cpo.Config{
			PublicURLTemplate: template,
			MaxRequestBytes:   o.MaxRequestBytes,
			DefaultLimit:      o.Pagination.DefaultLimit,
			MaxLimit:          o.Pagination.MaxLimit,
		},
		peer: peer.ClientConfig{
			EgressProxyURL:   o.Peer.EgressProxyURL,
			AllowHTTP:        o.Peer.AllowHTTP,
			MaxResponseBytes: o.Peer.MaxResponseBytes,
		},
	}
	if settings.peer.Timeout, err = parsePositiveDuration("ocpi.peer.timeout", o.Peer.Timeout, false); err != nil {
		return nil, err
	}
	if settings.cpo.TokenALifetime, err = parsePositiveDuration("ocpi.tokens.token_a_lifetime", o.Tokens.TokenALifetime, false); err != nil {
		return nil, err
	}
	if err := checkFilesSecretReference("ocpi.tokens.keys", o.Tokens.Keys, vault); err != nil {
		return nil, err
	}
	return settings, nil
}

// parsePublicURLTemplate checks the public URL of the parties of a tenant: an http or
// https URL with "{slug}" once, in its host (the server finds the tenant by the host),
// without credentials, a path, a query or a fragment.
func parsePublicURLTemplate(template string) (string, error) {
	template = strings.TrimSuffix(template, "/")
	_, afterScheme, _ := strings.Cut(template, "://")
	host, _, _ := strings.Cut(afterScheme, "/")
	if strings.Count(template, ocpiurl.SlugPlaceholder) != 1 || !strings.Contains(host, ocpiurl.SlugPlaceholder) {
		return "", fmt.Errorf("ocpi.public_url_template must have %s once, in its host, as the server finds the tenant by the host, e.g. %q: %q",
			ocpiurl.SlugPlaceholder, "https://{slug}.ocpi.example.com", template)
	}
	u, err := url.Parse(strings.ReplaceAll(template, ocpiurl.SlugPlaceholder, "slug"))
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		return "", fmt.Errorf("ocpi.public_url_template must be an http or https URL: %q", template)
	case u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "", fmt.Errorf("ocpi.public_url_template must not have credentials, a path, a query or a fragment: %q", template)
	}
	if u.Scheme == "http" {
		slog.Warn("ocpi: the public URL of the parties is an http URL (ocpi.public_url_template): for development only")
	}
	return template, nil
}

// getOcpiPeer reads the token keys and makes the sealer of the tokens and the client of
// the peers. Any failure stops the start: in multi_party mode a manager without its keys
// could not call a peer.
func getOcpiPeer(ctx context.Context, o *OcpiConfig, settings *ocpiSettings, vault *pki.VaultClient) (*peer.TokenSealer, *peer.Client, error) {
	keySet, err := resolveFilesSecret(ctx, "ocpi.tokens.keys", o.Tokens.Keys, vault)
	if err != nil {
		return nil, nil, err
	}
	keys, err := peer.ParseKeys(string(keySet))
	if err != nil {
		return nil, nil, fmt.Errorf("ocpi.tokens.keys: %w", err)
	}
	if len(keys) == 0 {
		return nil, nil, errors.New(`ocpi.tokens.keys: the key set is empty: it is "<key id>:<base64 of 32 bytes>", more than one separated by commas`)
	}
	sealer, err := peer.NewTokenSealer(keys, o.Tokens.ActiveKey)
	if err != nil {
		return nil, nil, fmt.Errorf("ocpi.tokens.keys (with ocpi.tokens.active_key): %w", err)
	}
	client, err := peer.NewClient(settings.peer, sealer)
	if err != nil {
		return nil, nil, err
	}
	return sealer, client, nil
}
