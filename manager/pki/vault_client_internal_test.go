// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
)

// testVault is a client of a fake Vault whose pauses and clock the tests change.
type testVault struct {
	*VaultClient
	vault     *pkitest.Vault
	keys      *VaultTransitKeyManager
	tokenFile string
	// what the clock of the client is ahead of the time
	ahead atomic.Int64
}

// newTestVault returns a client that logs in to the fake with the token of a service
// account, with the pauses of the manager.
func newTestVault(t *testing.T, vault *pkitest.Vault) *testVault {
	t.Helper()
	tv := &testVault{vault: vault, tokenFile: filepath.Join(t.TempDir(), "token")}
	require.NoError(t, os.WriteFile(tv.tokenFile, []byte(pkitest.VaultServiceAccountToken), 0o600))
	client, err := NewVaultClient(VaultConfig{
		Address:                 vault.URL,
		AuthMethod:              VaultAuthKubernetes,
		KubernetesRole:          pkitest.VaultRole,
		KubernetesMount:         pkitest.VaultAuthMount,
		ServiceAccountTokenFile: tv.tokenFile,
		RequestTimeout:          5 * time.Second,
	})
	require.NoError(t, err)
	client.now = func() time.Time { return time.Now().Add(time.Duration(tv.ahead.Load())) }
	tv.VaultClient = client
	tv.keys, err = NewVaultTransitKeyManager(client, pkitest.VaultTransitMount, "ecdsa-p256")
	require.NoError(t, err)
	return tv
}

// quick shortens the pauses between the logins of Run.
func (tv *testVault) quick() *testVault {
	tv.loginRetryPause = 20 * time.Millisecond
	tv.loginRetryMax = 80 * time.Millisecond
	return tv
}

// later moves the clock of the client ahead.
func (tv *testVault) later(d time.Duration) {
	tv.ahead.Add(int64(d))
}

// useKey asks Vault for something with the token of the client.
func (tv *testVault) useKey() error {
	_, err := tv.keys.CreateSigningKey(context.Background(), "k1")
	return err
}

// keyToken uses a key and returns the token that Vault was asked with, "" when the key
// could not be used.
func (tv *testVault) keyToken() string {
	if err := tv.useKey(); err != nil {
		return ""
	}
	requests := tv.vault.RequestsTo("transit/keys/k1")
	return requests[len(requests)-1].Token
}

// loginRequests returns how many logins were asked of the fake, successful or not.
func (tv *testVault) loginRequests() int {
	return len(tv.vault.RequestsTo("auth/kubernetes/login"))
}

// run runs the client in the background and returns what stops it, which fails the test
// when it does not stop. It is stopped at the end of the test at the latest.
func (tv *testVault) run(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tv.Run(ctx)
	}()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}

func TestVaultClientRunKeepsTheLoginAlive(t *testing.T) {
	vault := pkitest.NewVault(t)
	tv := newTestVault(t, vault).quick()
	stop := tv.run(t)

	// it logs in without being asked for a key, and renews the token
	require.Eventually(t, func() bool {
		return vault.Logins() == 1 && len(vault.RequestsTo("auth/token/renew-self")) > 0
	}, 5*time.Second, 5*time.Millisecond)
	for _, renewal := range vault.RequestsTo("auth/token/renew-self") {
		assert.Equal(t, "token-of-login-1", renewal.Token)
	}

	// a key is used with the token of that login
	require.NoError(t, tv.useKey())
	assert.Equal(t, "token-of-login-1", vault.RequestsTo("transit/keys/k1")[0].Token)

	// and while Vault renews the token there is no other login
	time.Sleep(10 * tv.loginRetryPause)
	assert.Equal(t, 1, tv.loginRequests())

	stop()
	requests := len(vault.Requests())
	time.Sleep(5 * tv.loginRetryPause)
	assert.Len(t, vault.Requests(), requests, "nothing is asked after it was stopped")
}

func TestVaultClientRunLogsInAgainWhenTheTokenEnds(t *testing.T) {
	vault := pkitest.NewVault(t)
	// a token of a second that Vault does not renew
	vault.SetTokenLifetime(1, false)
	tv := newTestVault(t, vault).quick()
	tv.run(t)

	require.Eventually(t, func() bool { return vault.Logins() == 1 }, 5*time.Second, 5*time.Millisecond)
	// Kubernetes replaces the token of the service account while the pod runs: the next
	// login reads the file again
	vault.SetServiceAccountToken("the-next-jwt-of-the-service-account")
	require.NoError(t, os.WriteFile(tv.tokenFile, []byte("the-next-jwt-of-the-service-account\n"), 0o600))

	require.Eventually(t, func() bool { return vault.Logins() >= 2 }, 10*time.Second, 10*time.Millisecond,
		"no login before the token ended")
	assert.Empty(t, vault.RequestsTo("auth/token/renew-self"), "a token that cannot be renewed is not renewed")

	// the keys are used with the token of the latest login, once the manager has it
	require.Eventually(t, func() bool {
		token := tv.keyToken()
		return token != "" && token != "token-of-login-1"
	}, 5*time.Second, 5*time.Millisecond)
	assert.Contains(t, tv.keyToken(), "token-of-login-")
}

func TestVaultClientRunKeepsATokenUntilItsNextLoginSucceeds(t *testing.T) {
	vault := pkitest.NewVault(t)
	vault.SetTokenLifetime(1, false)
	tv := newTestVault(t, vault).quick()
	tv.run(t)
	require.Eventually(t, func() bool { return vault.Logins() == 1 }, 5*time.Second, 5*time.Millisecond)

	// from now on Vault refuses the logins, as when it cannot reach Kubernetes
	vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
		if r.Path != "auth/kubernetes/login" {
			return false
		}
		pkitest.VaultErrors(w, http.StatusInternalServerError, "the token review failed")
		return true
	})
	require.Eventually(t, func() bool { return tv.loginRequests() >= 3 }, 10*time.Second, 10*time.Millisecond,
		"no login before the token ended")

	// the token that is about to end is used for as long as Vault accepts it
	assert.Equal(t, "token-of-login-1", tv.keyToken())

	// and the next login that succeeds replaces it
	vault.Intercept(nil)
	require.Eventually(t, func() bool {
		token := tv.keyToken()
		return token != "" && token != "token-of-login-1"
	}, 5*time.Second, 5*time.Millisecond)
	assert.GreaterOrEqual(t, vault.Logins(), 2)
}

func TestVaultClientRunWithATokenThatDoesNotEnd(t *testing.T) {
	vault := pkitest.NewVault(t)
	vault.SetTokenLifetime(0, false)
	tv := newTestVault(t, vault).quick()
	tv.run(t)

	require.Eventually(t, func() bool { return vault.Logins() == 1 }, 5*time.Second, 5*time.Millisecond)
	time.Sleep(15 * tv.loginRetryPause)
	assert.Equal(t, 1, tv.loginRequests(), "it does not log in again and again")
	assert.Empty(t, vault.RequestsTo("auth/token/renew-self"))
	require.NoError(t, tv.useKey())
}

func TestVaultClientRunRetriesALoginThatFailed(t *testing.T) {
	vault := pkitest.NewVault(t)
	vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
		if r.Path != "auth/kubernetes/login" {
			return false
		}
		pkitest.VaultErrors(w, http.StatusServiceUnavailable, "Vault is sealed")
		return true
	})
	tv := newTestVault(t, vault).quick()
	started := time.Now()
	tv.run(t)

	// it tries again, and waits longer after every try: 20, 40 and 80 milliseconds before
	// the second, the third and the fourth
	require.Eventually(t, func() bool { return tv.loginRequests() >= 4 }, 10*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(started), 140*time.Millisecond, "it waits longer after every try")
	assert.Zero(t, vault.Logins())

	// meanwhile the keys cannot be used, and the callers are told so
	err := tv.useKey()
	require.ErrorIs(t, err, ErrKeyBackendUnavailable)

	// and when Vault is back, so are the keys
	vault.Intercept(nil)
	require.Eventually(t, func() bool { return vault.Logins() == 1 }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, tv.useKey())
	assert.Equal(t, 1, vault.Logins())
}

func TestVaultClientRunStops(t *testing.T) {
	t.Run("while it waits to log in again", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.Intercept(func(w http.ResponseWriter, _ pkitest.VaultRequest) bool {
			pkitest.VaultErrors(w, http.StatusServiceUnavailable, "Vault is sealed")
			return true
		})
		tv := newTestVault(t, vault)
		tv.loginRetryPause, tv.loginRetryMax = time.Hour, time.Hour
		stop := tv.run(t)
		require.Eventually(t, func() bool { return tv.loginRequests() == 1 }, 5*time.Second, 5*time.Millisecond)
		stop()
	})

	t.Run("while it keeps a token alive", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		tv := newTestVault(t, vault)
		stop := tv.run(t)
		require.Eventually(t, func() bool { return vault.Logins() == 1 }, 5*time.Second, 5*time.Millisecond)
		stop()
	})

	t.Run("before it started", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		tv := newTestVault(t, vault)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		tv.Run(ctx)
		assert.Empty(t, vault.Requests())
	})

	t.Run("while Vault does not answer", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		release := make(chan struct{})
		// before the fake is closed, which waits for its requests
		t.Cleanup(func() { close(release) })
		vault.Intercept(func(http.ResponseWriter, pkitest.VaultRequest) bool {
			<-release
			return false
		})
		tv := newTestVault(t, vault)
		stop := tv.run(t)
		require.Eventually(t, func() bool { return tv.loginRequests() == 1 }, 5*time.Second, 5*time.Millisecond)
		stop()
	})
}

func TestVaultClientGivesUpATokenThatVaultRefuses(t *testing.T) {
	t.Run("the next call logs in again", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		tv := newTestVault(t, vault)
		require.NoError(t, tv.useKey())
		require.Equal(t, 1, vault.Logins())

		// someone revokes the tokens of the manager
		vault.RevokeTokens()
		// a token that was just issued and is refused lacks a permission: it is kept
		require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
		require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
		assert.Equal(t, 1, tv.loginRequests())

		// an older one may have been revoked: the call that learns it fails, the next
		// logs in again
		tv.later(vaultMinSessionAge)
		require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
		assert.Equal(t, 1, tv.loginRequests())
		require.NoError(t, tv.useKey())
		assert.Equal(t, 2, vault.Logins())

		// and its token is as young as its login
		vault.RevokeTokens()
		require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
		require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
		assert.Equal(t, 2, tv.loginRequests())
	})

	t.Run("Run logs in again without a call", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		tv := newTestVault(t, vault).quick()
		tv.run(t)
		// until the client has its session, and not only until Vault answered the login:
		// the age of the session counts from the moment at which the client got it, which
		// must be before the clock is moved
		require.Eventually(t, func() bool {
			session, _ := tv.state()
			return session != nil
		}, 5*time.Second, 5*time.Millisecond)
		require.Equal(t, 1, vault.Logins())

		vault.RevokeTokens()
		tv.later(vaultMinSessionAge)
		require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
		require.Eventually(t, func() bool { return vault.Logins() == 2 }, 5*time.Second, 5*time.Millisecond)
		require.NoError(t, tv.useKey())
	})

	t.Run("an error that is no refusal keeps the token", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		tv := newTestVault(t, vault)
		require.NoError(t, tv.useKey())
		tv.later(time.Hour)

		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			if r.Path != "transit/keys/k1" {
				return false
			}
			pkitest.VaultErrors(w, http.StatusInternalServerError, "internal error")
			return true
		})
		require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
		vault.Intercept(nil)
		require.NoError(t, tv.useKey())
		assert.Equal(t, 1, tv.loginRequests())
	})
}

func TestVaultClientRemembersALoginThatFailed(t *testing.T) {
	vault := pkitest.NewVault(t)
	vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
		if r.Path != "auth/kubernetes/login" {
			return false
		}
		pkitest.VaultErrors(w, http.StatusServiceUnavailable, "Vault is sealed")
		return true
	})
	tv := newTestVault(t, vault)

	// the calls of the next seconds fail with the error of the login, without another
	for range 4 {
		require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
	}
	assert.Equal(t, 1, tv.loginRequests())

	tv.later(vaultLoginRetryPause - time.Second)
	require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
	assert.Equal(t, 1, tv.loginRequests())

	// then a call tries again
	tv.later(time.Second)
	require.ErrorIs(t, tv.useKey(), ErrKeyBackendUnavailable)
	assert.Equal(t, 2, tv.loginRequests())

	// and a login that succeeds is the end of it
	vault.Intercept(nil)
	tv.later(vaultLoginRetryPause)
	require.NoError(t, tv.useKey())
	require.NoError(t, tv.useKey())
	assert.Equal(t, 3, tv.loginRequests())
	assert.Equal(t, 1, vault.Logins())
}

func TestTruncateDetail(t *testing.T) {
	assert.Equal(t, "permission denied", truncateDetail("permission denied"))
	assert.Equal(t, "1 error occurred:  * permission denied  ", truncateDetail("1 error occurred:\n\t* permission denied\n\n"),
		"what Vault says cannot start a line of the log")

	long := truncateDetail(strings.Repeat("x", 2*maxVaultErrorDetail))
	assert.Equal(t, strings.Repeat("x", maxVaultErrorDetail)+"...", long)

	// cut inside a character
	cut := truncateDetail(strings.Repeat("x", maxVaultErrorDetail-1) + "é" + strings.Repeat("x", 10))
	assert.Equal(t, strings.Repeat("x", maxVaultErrorDetail-1)+"...", cut)
}
