// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/exp/slog"

	ocpicommands "github.com/thoughtworks/maeve-csms/manager/ocpi/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/ocpiurl"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	ocpisessions "github.com/thoughtworks/maeve-csms/manager/ocpi/sessions"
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

// The defaults of [ocpi.push].
const (
	defaultOcpiPushWorkers               = 16
	defaultOcpiPushBatchSize             = 50
	defaultOcpiPushPerConnectionInFlight = 4
	defaultOcpiPushPollInterval          = "1s"
	defaultOcpiPushLease                 = "2m"
	defaultOcpiPushInitialBackoff        = "10s"
	defaultOcpiPushMaxBackoff            = "1h"
	defaultOcpiPushDeferWhileHeld        = "5m"
	defaultOcpiPushMaxAge                = "24h"
	defaultOcpiPushSyncFailedAfter       = 10
	defaultOcpiPushFailedRetention       = "720h"
	defaultOcpiSessionsPushMinInterval   = "60s"
	defaultOcpiSessionsDefaultCurrency   = "EUR"
)

// The defaults of [ocpi.authorization].
const (
	defaultOcpiAuthorizationTtl  = "10m"
	defaultOcpiRealtimeTimeout   = "5s"
	defaultOcpiTokenPullInterval = "24h"
)

// The defaults of [ocpi.commands].
const (
	defaultOcpiCommandsResultTimeout  = "60s"
	defaultOcpiCommandsCallbackMaxAge = "15m"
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
	Push              OcpiPushConfig       `mapstructure:"push" toml:"push"`
	Sessions          OcpiSessionsConfig   `mapstructure:"sessions" toml:"sessions"`

	Authorization OcpiAuthorizationConfig `mapstructure:"authorization" toml:"authorization"`
	Commands      OcpiCommandsConfig      `mapstructure:"commands" toml:"commands"`
}

// OcpiCommandsConfig is how the commands of the eMSPs are given to the charge stations.
type OcpiCommandsConfig struct {
	// ResultTimeout is how long after a command its result is known. The eMSP is told so,
	// and gets TIMEOUT when the charge station has not answered by then.
	ResultTimeout string `mapstructure:"result_timeout" toml:"result_timeout"`
	// CallbackMaxAge is how long the result of a command is sent to the eMSP again when
	// that fails.
	CallbackMaxAge string `mapstructure:"callback_max_age" toml:"callback_max_age"`
}

// OcpiAuthorizationConfig is how the tokens of the eMSPs are authorized and pulled.
type OcpiAuthorizationConfig struct {
	// Ttl is how long after its authorization a token of an eMSP can start a session.
	Ttl string `mapstructure:"ttl" toml:"ttl"`
	// RealtimeTimeout is the most time that an eMSP has to answer a real-time
	// authorization. The charge station waits for it, and others behind it.
	RealtimeTimeout string `mapstructure:"realtime_timeout" toml:"realtime_timeout"`
	// HubFallback asks the hub of a party about a token that no eMSP sent. Nil is true.
	HubFallback *bool `mapstructure:"hub_fallback" toml:"hub_fallback"`
	// TokenPullInterval is the time between two pulls of the tokens of a peer; "0s": they
	// are pulled after a registration and by a sync only.
	TokenPullInterval string `mapstructure:"token_pull_interval" toml:"token_pull_interval"`
}

// OcpiSessionsConfig is how the transactions of the tokens of eMSPs are sent as OCPI
// sessions.
type OcpiSessionsConfig struct {
	// PushMinInterval is the least time between two pushes of a session that runs.
	PushMinInterval string `mapstructure:"push_min_interval" toml:"push_min_interval"`
	// DefaultCurrency is the currency of a session without a price.
	DefaultCurrency string `mapstructure:"default_currency" toml:"default_currency"`
}

// OcpiPushConfig is the push worker of multi_party mode, which sends the objects of the
// parties to the peers of their connections, and the consumer of the events that
// enqueue the pushes.
type OcpiPushConfig struct {
	Enabled               *bool  `mapstructure:"enabled" toml:"enabled"` // nil is true
	Workers               int    `mapstructure:"workers" toml:"workers"`
	BatchSize             int    `mapstructure:"batch_size" toml:"batch_size"`
	PerConnectionInFlight int    `mapstructure:"per_connection_in_flight" toml:"per_connection_in_flight"`
	PollInterval          string `mapstructure:"poll_interval" toml:"poll_interval"`
	Lease                 string `mapstructure:"lease" toml:"lease"`
	InitialBackoff        string `mapstructure:"initial_backoff" toml:"initial_backoff"`
	MaxBackoff            string `mapstructure:"max_backoff" toml:"max_backoff"`
	DeferWhileHeld        string `mapstructure:"defer_while_held" toml:"defer_while_held"`
	MaxAge                string `mapstructure:"max_age" toml:"max_age"` // "0s": never give up
	SyncFailedAfter       int    `mapstructure:"sync_failed_after" toml:"sync_failed_after"`
	FailedRetention       string `mapstructure:"failed_retention" toml:"failed_retention"` // "0s": keep them
	ConsumerDurable       string `mapstructure:"consumer_durable" toml:"consumer_durable"`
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
	setDefault(&o.Push.Workers, defaultOcpiPushWorkers)
	setDefault(&o.Push.BatchSize, defaultOcpiPushBatchSize)
	setDefault(&o.Push.PerConnectionInFlight, defaultOcpiPushPerConnectionInFlight)
	setDefault(&o.Push.PollInterval, defaultOcpiPushPollInterval)
	setDefault(&o.Push.Lease, defaultOcpiPushLease)
	setDefault(&o.Push.InitialBackoff, defaultOcpiPushInitialBackoff)
	setDefault(&o.Push.MaxBackoff, defaultOcpiPushMaxBackoff)
	setDefault(&o.Push.DeferWhileHeld, defaultOcpiPushDeferWhileHeld)
	setDefault(&o.Push.MaxAge, defaultOcpiPushMaxAge)
	setDefault(&o.Push.SyncFailedAfter, defaultOcpiPushSyncFailedAfter)
	setDefault(&o.Push.FailedRetention, defaultOcpiPushFailedRetention)
	setDefault(&o.Push.ConsumerDurable, push.DefaultConsumer)
	setDefault(&o.Sessions.PushMinInterval, defaultOcpiSessionsPushMinInterval)
	setDefault(&o.Sessions.DefaultCurrency, defaultOcpiSessionsDefaultCurrency)
	setDefault(&o.Authorization.Ttl, defaultOcpiAuthorizationTtl)
	setDefault(&o.Authorization.RealtimeTimeout, defaultOcpiRealtimeTimeout)
	setDefault(&o.Authorization.TokenPullInterval, defaultOcpiTokenPullInterval)
	setDefault(&o.Commands.ResultTimeout, defaultOcpiCommandsResultTimeout)
	setDefault(&o.Commands.CallbackMaxAge, defaultOcpiCommandsCallbackMaxAge)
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
	// push is nil when [ocpi.push] is not enabled
	push          *ocpiPushSettings
	sessions      ocpisessions.Config
	authorization ocpiAuthorizationSettings
	commands      ocpicommands.Config
	// callbackMaxAge is how long the result of a command is sent again
	callbackMaxAge time.Duration
}

// ocpiAuthorizationSettings are the parsed [ocpi.authorization] settings.
type ocpiAuthorizationSettings struct {
	ttl, realtimeTimeout time.Duration
	hubFallback          bool
	tokenPullInterval    time.Duration
}

// ocpiPushSettings are the parsed [ocpi.push] settings.
type ocpiPushSettings struct {
	worker   push.Config
	retry    push.RetryPolicy
	consumer string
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
	if settings.push, err = parseOcpiPushConfig(&o.Push); err != nil {
		return nil, err
	}
	if settings.push != nil && settings.push.worker.Lease <= settings.peer.Timeout {
		return nil, fmt.Errorf("ocpi.push.lease (%s) must be longer than ocpi.peer.timeout (%s), else a peer can get a push twice",
			o.Push.Lease, o.Peer.Timeout)
	}
	if settings.sessions, err = parseOcpiSessionsConfig(&o.Sessions); err != nil {
		return nil, err
	}
	if settings.authorization, err = parseOcpiAuthorizationConfig(&o.Authorization); err != nil {
		return nil, err
	}
	settings.commands.AuthorizationTTL = settings.authorization.ttl
	if settings.commands.ResultTimeout, err = parsePositiveDuration("ocpi.commands.result_timeout", o.Commands.ResultTimeout, false); err != nil {
		return nil, err
	}
	if settings.commands.ResultTimeout < time.Second {
		return nil, fmt.Errorf("ocpi.commands.result_timeout must be at least 1s: %s", o.Commands.ResultTimeout)
	}
	if settings.callbackMaxAge, err = parsePositiveDuration("ocpi.commands.callback_max_age", o.Commands.CallbackMaxAge, false); err != nil {
		return nil, err
	}
	return settings, nil
}

// parseOcpiAuthorizationConfig checks [ocpi.authorization].
func parseOcpiAuthorizationConfig(a *OcpiAuthorizationConfig) (s ocpiAuthorizationSettings, err error) {
	s.hubFallback = a.HubFallback == nil || *a.HubFallback
	if s.ttl, err = parsePositiveDuration("ocpi.authorization.ttl", a.Ttl, false); err != nil {
		return s, err
	}
	if s.realtimeTimeout, err = parsePositiveDuration("ocpi.authorization.realtime_timeout", a.RealtimeTimeout, false); err != nil {
		return s, err
	}
	s.tokenPullInterval, err = parsePositiveDuration("ocpi.authorization.token_pull_interval", a.TokenPullInterval, true)
	return s, err
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// parseOcpiSessionsConfig checks [ocpi.sessions].
func parseOcpiSessionsConfig(s *OcpiSessionsConfig) (ocpisessions.Config, error) {
	interval, err := parsePositiveDuration("ocpi.sessions.push_min_interval", s.PushMinInterval, true)
	if err != nil {
		return ocpisessions.Config{}, err
	}
	if !currencyCode.MatchString(s.DefaultCurrency) {
		return ocpisessions.Config{}, fmt.Errorf("ocpi.sessions.default_currency must be an ISO 4217 code of 3 capital letters: %q", s.DefaultCurrency)
	}
	return ocpisessions.Config{PushMinInterval: interval, DefaultCurrency: s.DefaultCurrency}, nil
}

// parseOcpiPushConfig checks [ocpi.push]; it returns nil when the pushes are off.
func parseOcpiPushConfig(p *OcpiPushConfig) (*ocpiPushSettings, error) {
	if p.Enabled != nil && !*p.Enabled {
		slog.Warn("ocpi: the objects of the parties are not pushed to the peers (ocpi.push.enabled = false)")
		return nil, nil
	}
	switch {
	case p.Workers < 1 || p.BatchSize < 1 || p.PerConnectionInFlight < 1:
		return nil, fmt.Errorf("ocpi.push: workers (%d), batch_size (%d) and per_connection_in_flight (%d) must be at least 1",
			p.Workers, p.BatchSize, p.PerConnectionInFlight)
	case p.SyncFailedAfter < 0:
		return nil, fmt.Errorf("ocpi.push.sync_failed_after must not be negative: %d", p.SyncFailedAfter)
	case p.ConsumerDurable == "" || strings.ContainsAny(p.ConsumerDurable, ".*>/\\ \t\r\n"):
		return nil, fmt.Errorf("ocpi.push.consumer_durable: not a valid consumer name: %q", p.ConsumerDurable)
	}
	settings := &ocpiPushSettings{
		worker:   push.Config{Workers: p.Workers, BatchSize: p.BatchSize, PerConnectionInFlight: p.PerConnectionInFlight},
		retry:    push.RetryPolicy{SyncFailedAfter: p.SyncFailedAfter},
		consumer: p.ConsumerDurable,
	}
	for _, d := range []struct {
		name      string
		value     string
		into      *time.Duration
		allowZero bool
	}{
		{"ocpi.push.poll_interval", p.PollInterval, &settings.worker.PollInterval, false},
		{"ocpi.push.lease", p.Lease, &settings.worker.Lease, false},
		{"ocpi.push.initial_backoff", p.InitialBackoff, &settings.worker.InitialBackoff, false},
		{"ocpi.push.max_backoff", p.MaxBackoff, &settings.worker.MaxBackoff, false},
		{"ocpi.push.defer_while_held", p.DeferWhileHeld, &settings.worker.DeferWhileHeld, false},
		{"ocpi.push.max_age", p.MaxAge, &settings.retry.MaxAge, true},
		{"ocpi.push.failed_retention", p.FailedRetention, &settings.worker.FailedRetention, true},
	} {
		parsed, err := parsePositiveDuration(d.name, d.value, d.allowZero)
		if err != nil {
			return nil, err
		}
		*d.into = parsed
	}
	if settings.worker.MaxBackoff < settings.worker.InitialBackoff {
		return nil, fmt.Errorf("ocpi.push: max_backoff (%s) must not be less than initial_backoff (%s)", p.MaxBackoff, p.InitialBackoff)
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
