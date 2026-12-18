// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	vault "github.com/hashicorp/vault/api"
	"github.com/hashicorp/vault/api/auth/kubernetes"
	"golang.org/x/exp/slog"
)

// How the manager proves to Vault who it is.
const (
	// VaultAuthKubernetes logs in with the token of the Kubernetes service account that
	// the manager runs as.
	VaultAuthKubernetes = "kubernetes"
	// VaultAuthToken uses a token that the manager is given. It is for development: the
	// token is not renewed, and whoever configures the manager has it.
	VaultAuthToken = "token"
)

// DefaultVaultRequestTimeout is how long a call of a key in Vault may take when the
// configuration does not say it.
const DefaultVaultRequestTimeout = 5 * time.Second

const (
	// after a login that failed, the calls of the next seconds fail with its error and do
	// not try again; it is also the shortest time between two logins of Run, which doubles
	// after every login that fails
	vaultLoginRetryPause = 5 * time.Second
	// the longest time between two logins of Run that fail
	vaultLoginRetryMax = time.Minute
	// a token that Vault refuses is given up, and a new login made, when the login it
	// comes from is at least this old: a token that was just issued and is refused lacks a
	// permission, which another login does not change
	vaultMinSessionAge = 5 * time.Minute
	// the most characters of what Vault or the network said about a failure, in the log
	maxVaultErrorDetail = 300
)

// VaultConfig says where Vault is and how the manager logs in.
type VaultConfig struct {
	// Address is the URL of Vault, for example "https://vault.vault.svc:8200".
	Address string
	// CACertFile is a PEM file with the CA certificates that the certificate of Vault
	// may chain to. Empty: the CA certificates of the operating system.
	CACertFile string
	// Namespace is the namespace of Vault Enterprise that every request names. Empty:
	// none.
	Namespace string
	// AuthMethod is VaultAuthKubernetes or VaultAuthToken.
	AuthMethod string
	// KubernetesRole is the role of the Kubernetes auth method that the manager logs in
	// as, and KubernetesMount where that auth method is mounted ("kubernetes").
	KubernetesRole  string
	KubernetesMount string
	// ServiceAccountTokenFile is the file with the token of the Kubernetes service
	// account. It is read again at every login, because Kubernetes replaces the token
	// while the pod runs.
	ServiceAccountTokenFile string
	// Token is the token of VaultAuthToken.
	Token string
	// RequestTimeout bounds every request to Vault, and every call of a key manager as a
	// whole (a login that it needs included). Zero: DefaultVaultRequestTimeout.
	RequestTimeout time.Duration
}

// VaultClient is the connection of the manager to Vault. It sends every request once: a
// request that failed is never sent again by itself, so that nothing is signed twice
// without the caller knowing.
//
// With the Kubernetes auth method the client logs in when it is first used. Run keeps
// that login alive in the background; without Run the client logs in once and its token
// ends with its lifetime, which is enough for a command that runs once.
type VaultClient struct {
	cfg    VaultConfig
	client *vault.Client
	now    func() time.Time

	// the pauses of the logins (the tests shorten them) and the age from which a session
	// whose token Vault refuses is given up
	loginRetryPause time.Duration
	loginRetryMax   time.Duration
	minSessionAge   time.Duration

	// loginLock lets one caller log in at a time; the others wait for it and use its
	// session.
	loginLock chan struct{}

	mu            sync.Mutex
	session       *vaultSession
	loginErr      error
	loginFailedAt time.Time
}

// vaultSession is one login: the client has its token until the session is given up, or
// replaced by the next login.
type vaultSession struct {
	secret *vault.Secret
	since  time.Time
	// gone is closed when the session is given up or replaced.
	gone chan struct{}
}

// vaultMountPattern is the path of a mount of Vault: segments like the names of keys.
var vaultMountPattern = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_])?(/[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_])?)*$`)

// validVaultMount reports whether mount can be the path of a mount of Vault in a request
// and in a key reference.
func validVaultMount(mount string) bool {
	return len(mount) <= MaxKeyNameLength && vaultMountPattern.MatchString(mount)
}

// NewVaultClient returns the client of the Vault that cfg describes. It reads the CA
// certificate file and makes no request: an address where no Vault answers is found by
// the first call, or by Run.
//
// Where Vault is, how it is trusted and who the manager is come from cfg only: the VAULT_*
// environment variables that the command line of Vault reads (VAULT_ADDR, VAULT_CACERT,
// VAULT_SKIP_VERIFY, VAULT_NAMESPACE, VAULT_TOKEN, ...) do not change the client. The
// library of Vault still reads them: one that it cannot read is an error here, and
// VAULT_HEADERS adds its headers to the requests.
func NewVaultClient(cfg VaultConfig) (*VaultClient, error) {
	address, err := url.Parse(cfg.Address)
	if err != nil || (address.Scheme != "http" && address.Scheme != "https") || address.Host == "" ||
		address.User != nil || address.RawQuery != "" || address.Fragment != "" {
		return nil, errors.New("vault: the address must be an http or https URL without credentials")
	}
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = DefaultVaultRequestTimeout
	}
	if cfg.RequestTimeout < 0 {
		return nil, errors.New("vault: the request timeout must be positive")
	}
	switch cfg.AuthMethod {
	case VaultAuthKubernetes:
		if cfg.KubernetesRole == "" {
			return nil, errors.New("vault: the kubernetes auth method needs a role")
		}
		if !validVaultMount(cfg.KubernetesMount) {
			return nil, errors.New("vault: the mount of the kubernetes auth method is not a mount path")
		}
		if cfg.ServiceAccountTokenFile == "" {
			return nil, errors.New("vault: the kubernetes auth method needs the file of the service account token")
		}
	case VaultAuthToken:
		if cfg.Token == "" || strings.IndexFunc(cfg.Token, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }) >= 0 {
			return nil, errors.New("vault: the token auth method needs a token, without white space")
		}
	default:
		return nil, errors.New("vault: the auth method must be kubernetes or token")
	}

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CACertFile != "" {
		//#nosec G304 - only files specified by the person running the application will be loaded
		pemData, err := os.ReadFile(cfg.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("vault: reading the CA certificate file: %w", err)
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(pemData) {
			return nil, errors.New("vault: the CA certificate file holds no certificate")
		}
	}
	httpClient := &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: cfg.RequestTimeout, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: cfg.RequestTimeout,
			TLSClientConfig:     tlsConfig,
		},
		// the client of Vault follows the one redirect of a standby node itself
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	client, err := vault.NewClient(&vault.Config{
		Address:    cfg.Address,
		HttpClient: httpClient,
		Timeout:    cfg.RequestTimeout,
		// MaxRetries stays 0: every request is sent once
	})
	if err != nil {
		return nil, fmt.Errorf("vault: creating the client: %w", err)
	}
	// what the client took from the environment (VAULT_TOKEN, VAULT_NAMESPACE) is replaced
	// by what the configuration says
	client.SetMaxRetries(0)
	client.ClearToken()
	client.ClearNamespace()
	if cfg.Namespace != "" {
		client.SetNamespace(cfg.Namespace)
	}
	if cfg.AuthMethod == VaultAuthToken {
		client.SetToken(cfg.Token)
	}

	return &VaultClient{
		cfg:             cfg,
		client:          client,
		now:             time.Now,
		loginRetryPause: vaultLoginRetryPause,
		loginRetryMax:   vaultLoginRetryMax,
		minSessionAge:   vaultMinSessionAge,
		loginLock:       make(chan struct{}, 1),
	}, nil
}

// Run keeps the login of the client alive until ctx ends: it logs in, renews the token
// while Vault allows it, and logs in again when the token is about to end or was given
// up. A login that fails is logged and tried again, first after 5 seconds and then after
// twice the time of the try before, a minute at most: the keys in Vault cannot be used
// meanwhile (a token that is about to end is used until Vault refuses it), and everything
// else in the manager goes on. With VaultAuthToken there is nothing to keep alive and Run
// returns at once.
func (c *VaultClient) Run(ctx context.Context) {
	if c.cfg.AuthMethod != VaultAuthKubernetes {
		return
	}
	var wait time.Duration
	retry := c.loginRetryPause
	// the session whose token is about to end, which the next login replaces
	var ending *vaultSession
	for {
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			return
		}

		started := c.now()
		loginCtx, cancel := c.bound(ctx)
		session, err := c.sessionAfter(loginCtx, ending)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Error("vault: the manager is not logged in: the keys in Vault cannot be used until a login succeeds",
				"address", c.cfg.Address, "retry_in", retry.String(), "err", err)
			wait = retry
			retry = min(2*retry, c.loginRetryMax)
			continue
		}
		retry = c.loginRetryPause

		c.watch(ctx, session)
		if ctx.Err() != nil {
			return
		}
		ending = session
		// never more than one login in the pause, whatever ended the session
		wait = max(0, c.loginRetryPause-c.now().Sub(started))
	}
}

// watch returns when the session has to be replaced by a new login (its token is about to
// end and Vault does not renew it further, or it was given up) or ctx ended. Until then
// it renews the token.
func (c *VaultClient) watch(ctx context.Context, session *vaultSession) {
	if session.secret.Auth.LeaseDuration <= 0 {
		// a token that does not end: nothing to renew
		select {
		case <-ctx.Done():
		case <-session.gone:
		}
		return
	}
	watcher, err := c.client.NewLifetimeWatcher(&vault.LifetimeWatcherInput{Secret: session.secret})
	if err != nil {
		slog.Error("vault: the token of the manager cannot be watched: logging in again", "err", err)
		return
	}
	go watcher.Start()
	defer watcher.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-session.gone:
			return
		case err := <-watcher.DoneCh():
			if err != nil {
				_, detail := describeVaultError(err)
				slog.Warn("vault: the token of the manager could not be renewed: logging in again", "err", detail)
			} else {
				slog.Info("vault: the token of the manager is about to end: logging in again")
			}
			return
		case renewal := <-watcher.RenewCh():
			if renewal != nil && renewal.Secret != nil && renewal.Secret.Auth != nil {
				slog.Debug("vault: renewed the token of the manager", "ttl_s", renewal.Secret.Auth.LeaseDuration)
			}
		}
	}
}

// bound returns ctx with the request timeout: what a call of a key manager may take as a
// whole.
func (c *VaultClient) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.cfg.RequestTimeout)
}

// authenticate makes sure that the client has a token, with a login when it has none, and
// returns the session of the token (nil with VaultAuthToken).
func (c *VaultClient) authenticate(ctx context.Context) (*vaultSession, error) {
	return c.sessionAfter(ctx, nil)
}

// sessionAfter returns the session of the client, after a login when the client has none
// or has the session ending, whose token is about to end: that one is replaced by the
// login, and stays when the login fails. One caller logs in at a time; the others wait
// for it and use its session.
func (c *VaultClient) sessionAfter(ctx context.Context, ending *vaultSession) (*vaultSession, error) {
	if c.cfg.AuthMethod != VaultAuthKubernetes {
		return nil, nil
	}
	current := func() (*vaultSession, error) {
		session, err := c.state()
		if session != nil && session == ending {
			// to be replaced, whatever the login before made of it
			return nil, nil
		}
		return session, err
	}
	if session, _ := current(); session != nil {
		return session, nil
	}
	select {
	case c.loginLock <- struct{}{}:
		defer func() { <-c.loginLock }()
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: waiting for the login to Vault: %w", ErrKeyBackendUnavailable, ctx.Err())
	}
	// the caller that held the lock may have logged in, or failed to a moment ago
	session, err := current()
	if session != nil || err != nil {
		return session, err
	}

	secret, err := c.login(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		// a login that its caller gave up says nothing about Vault: it is not held against
		// the next caller
		if !errors.Is(ctx.Err(), context.Canceled) {
			c.loginErr, c.loginFailedAt = err, c.now()
		}
		return nil, err
	}
	c.loginErr = nil
	if c.session != nil {
		// the session that this login replaces
		close(c.session.gone)
	}
	c.session = &vaultSession{secret: secret, since: c.now(), gone: make(chan struct{})}
	return c.session, nil
}

// state returns the session of the client, or without one the error of a login that
// failed less than the retry pause ago.
func (c *VaultClient) state() (*vaultSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != nil {
		return c.session, nil
	}
	if c.loginErr != nil && c.now().Sub(c.loginFailedAt) < c.loginRetryPause {
		return nil, c.loginErr
	}
	return nil, nil
}

// login logs in with the token of the Kubernetes service account, which makes the token
// that Vault answers the token of the client.
func (c *VaultClient) login(ctx context.Context) (*vault.Secret, error) {
	const doing = "logging in"
	path := "auth/" + c.cfg.KubernetesMount + "/login"
	//#nosec G304 - only files specified by the person running the application will be loaded
	jwt, err := os.ReadFile(c.cfg.ServiceAccountTokenFile)
	if err == nil && strings.TrimSpace(string(jwt)) == "" {
		err = errors.New("the file is empty")
	}
	if err != nil {
		slog.Warn("vault: the token of the service account cannot be read", "file", c.cfg.ServiceAccountTokenFile, "err", err)
		return nil, fmt.Errorf("%w: %s to Vault: the token of the service account cannot be read", ErrKeyBackendUnavailable, doing)
	}
	method, err := kubernetes.NewKubernetesAuth(c.cfg.KubernetesRole,
		kubernetes.WithMountPath(c.cfg.KubernetesMount),
		kubernetes.WithServiceAccountToken(strings.TrimSpace(string(jwt))))
	if err != nil {
		return nil, fmt.Errorf("%w: %s to Vault: %w", ErrKeyBackendUnavailable, doing, err)
	}
	secret, err := c.client.Auth().Login(ctx, method)
	if err != nil {
		return nil, vaultFailure(ctx, doing, path, err)
	}
	slog.Info("vault: the manager is logged in", "address", c.cfg.Address, "role", c.cfg.KubernetesRole,
		"ttl_s", secret.Auth.LeaseDuration, "renewable", secret.Auth.Renewable)
	return secret, nil
}

// giveUp ends a session: the next call logs in again, and Run stops renewing its token.
func (c *VaultClient) giveUp(session *vaultSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == session {
		c.session = nil
		close(session.gone)
	}
}

// read reads a path of Vault. What Vault does not have is nil without an error.
func (c *VaultClient) read(ctx context.Context, doing, path string) (map[string]any, error) {
	secret, err := c.call(ctx, doing, path, func() (*vault.Secret, error) {
		return c.client.Logical().ReadWithContext(ctx, path)
	})
	if err != nil || secret == nil {
		return nil, err
	}
	if secret.Data == nil {
		return map[string]any{}, nil
	}
	return secret.Data, nil
}

// MaxVaultSecretPathLength is the most characters of the path of a secret under the mount
// of its KV engine.
const MaxVaultSecretPathLength = 512

// ReadKVv2 reads the current version of a secret of a KV engine of version 2: the engine
// that is mounted at mount (as in "secret"), the secret at path under it (as in
// "maeve/files"). It returns the keys of the secret with their values, and nil without an
// error when Vault has no such secret, or when its current version was deleted.
//
// The client asks with the token of its login, the one that the key manager uses: the
// policy of that login must allow reading the secret. The values go to the caller and
// nowhere else: neither the log nor an error has them. An error says what failed without
// the mount and the path, which are in the log.
func (c *VaultClient) ReadKVv2(ctx context.Context, mount, path string) (map[string]any, error) {
	const doing = "reading a secret"
	if !validVaultMount(mount) {
		return nil, errors.New("vault: the mount of the secret is not a mount path")
	}
	// the same segments as a mount: no "..", no query and nothing to escape
	if len(path) > MaxVaultSecretPathLength || !vaultMountPattern.MatchString(path) {
		return nil, errors.New("vault: the path of the secret is not a secret path")
	}
	ctx, cancel := c.bound(ctx)
	defer cancel()
	answer, err := c.read(ctx, doing, mount+"/data/"+path)
	if err != nil || answer == nil {
		return nil, err
	}
	// the secret itself is under "data", next to its metadata; a version that was
	// deleted has none
	secret, ok := answer["data"].(map[string]any)
	if !ok {
		return nil, nil
	}
	return secret, nil
}

// write writes data to a path of Vault and returns what Vault answers, which can be
// nothing.
func (c *VaultClient) write(ctx context.Context, doing, path string, data map[string]any) (map[string]any, error) {
	secret, err := c.call(ctx, doing, path, func() (*vault.Secret, error) {
		return c.client.Logical().WriteWithContext(ctx, path, data)
	})
	if err != nil || secret == nil {
		return nil, err
	}
	return secret.Data, nil
}

// call sends one request with the token of the client, after a login when there is none.
func (c *VaultClient) call(ctx context.Context, doing, path string, request func() (*vault.Secret, error)) (*vault.Secret, error) {
	session, err := c.authenticate(ctx)
	if err != nil {
		return nil, err
	}
	secret, err := request()
	if err != nil {
		status, _ := describeVaultError(err)
		if status == http.StatusForbidden && session != nil && c.now().Sub(session.since) >= c.minSessionAge {
			// the token may have been revoked: the next call logs in again
			c.giveUp(session)
		}
		return nil, vaultFailure(ctx, doing, path, err)
	}
	return secret, nil
}

// vaultFailure logs a request to Vault that failed, with its path and what Vault or the
// network said, and returns the error for the caller, which has neither.
func vaultFailure(ctx context.Context, doing, path string, err error) error {
	status, detail := describeVaultError(err)
	slog.Warn("vault: "+doing+" failed", "path", path, "status", status, "err", detail)
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return fmt.Errorf("%w: %s: the call was cancelled: %w", ErrKeyBackendUnavailable, doing, context.Canceled)
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %s: Vault did not answer in time: %w", ErrKeyBackendUnavailable, doing, context.DeadlineExceeded)
	case status != 0:
		// also a 404 of a login or of a write: the auth method or the Transit engine is
		// not mounted there (a key that is not there is found by reading it)
		return fmt.Errorf("%w: %s: Vault answered %d", ErrKeyBackendUnavailable, doing, status)
	default:
		return fmt.Errorf("%w: %s: Vault cannot be reached", ErrKeyBackendUnavailable, doing)
	}
}

// describeVaultError returns the HTTP status that Vault answered with (0 when it did not
// answer) and what there is to log about the failure: the errors that Vault names, never
// the body of an answer, and never more than a few hundred characters.
func describeVaultError(err error) (status int, detail string) {
	var respErr *vault.ResponseError
	if errors.As(err, &respErr) {
		if respErr.RawError {
			return respErr.StatusCode, "an answer that is not the JSON of Vault"
		}
		return respErr.StatusCode, truncateDetail(strings.Join(respErr.Errors, "; "))
	}
	return 0, truncateDetail(err.Error())
}

func truncateDetail(detail string) string {
	detail = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, detail)
	if len(detail) > maxVaultErrorDetail {
		return strings.ToValidUTF8(detail[:maxVaultErrorDetail], "") + "..."
	}
	return detail
}
