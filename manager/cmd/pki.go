// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"k8s.io/utils/clock"
)

// pkiConfigFile is the config file of the manager that the pki commands read.
var pkiConfigFile string

const (
	// maxPKIFileSize is the largest file that a pki command reads.
	maxPKIFileSize = 1 << 20
	// keyBackendFile is the [pki] key_backend that keeps keys in files.
	keyBackendFile = "file"
	// devIssuingKeyName names the key of the issuing CA that pki dev-bootstrap creates.
	devIssuingKeyName = "station-issuing-dev"
	// The files that pki dev-bootstrap writes.
	devRootFile       = "root.pem"
	devRootKeyFile    = "root-key.pem"
	devIssuingCAFile  = "issuing-ca.pem"
	devRootYears      = 20
	devIssuingCAYears = 10
	// maxSubjectValueLength is the most characters of an attribute of a subject.
	maxSubjectValueLength = 64
	// timeFormat is how the commands print a time.
	timeFormat = "2006-01-02 15:04 MST"
)

// pkiEnv is what the pki commands work with: the station PKI in the storage of the
// manager, its keys, and where the commands write what they have to say.
type pkiEnv struct {
	Trust store.TrustStore
	// Keys creates the keys of the CAs and signs with them.
	Keys pki.KeyManager
	// Provisioner creates, renews and revokes the CAs of the tenants.
	Provisioner *pki.TenantCAProvisioner
	// Clock is the real clock when nil.
	Clock clock.PassiveClock
	Out   io.Writer
	// KeyBackend is [pki] key_backend: where new keys are created.
	KeyBackend string
	// Dev says that the manager is set up for development (ENVIRONMENT=dev).
	Dev bool

	// outErr is the first error of a write to Out.
	outErr error
}

// pkiOpener creates what the pki commands work with, and what gives it back.
type pkiOpener func(ctx context.Context, out io.Writer) (*pkiEnv, func(), error)

// openPKIEnv reads the config file of the manager and opens its storage and its key
// management. Nothing else of the manager is started.
func openPKIEnv(ctx context.Context, out io.Writer) (*pkiEnv, func(), error) {
	cfg := config.DefaultConfig
	if pkiConfigFile != "" {
		if err := cfg.LoadFromFile(pkiConfigFile); err != nil {
			return nil, nil, err
		}
	}
	commands, err := config.ConfigurePKICommands(ctx, &cfg)
	if err != nil {
		return nil, nil, err
	}
	return &pkiEnv{
		Trust:       commands.Storage,
		Keys:        commands.PKI.Keys,
		Provisioner: commands.PKI.Provisioner,
		Clock:       clock.RealClock{},
		Out:         out,
		KeyBackend:  cfg.PKI.KeyBackend,
		Dev:         config.DevEnvironment(),
	}, commands.Close, nil
}

func (e *pkiEnv) now() time.Time {
	if e.Clock == nil {
		return time.Now()
	}
	return e.Clock.Now()
}

// printf writes to the output of the command. The first write that fails is kept, and
// is the error of the command when nothing else is.
func (e *pkiEnv) printf(format string, args ...any) {
	if e.outErr == nil {
		_, e.outErr = fmt.Fprintf(e.Out, format, args...)
	}
}

// newPKICmd returns the pki command with its subcommands, which work with what open
// gives them.
func newPKICmd(open pkiOpener) *cobra.Command {
	pkiCmd := &cobra.Command{
		Use:   "pki",
		Short: "Manage the CAs of the station PKI",
		Long: `Manages the CAs that sign the certificates of the charge stations: the issuing
CAs of the platform, which an offline root signs, and the CAs of the tenants, which
the active issuing CA signs.

The commands read the config file of the manager and work on its PostgreSQL storage
and its key management ([vault], [pki]). They start nothing else of the manager and
never run database migrations. Keys are created and used where the key management
keeps them: no command reads, prints or writes a key of a CA.`,
	}
	pkiCmd.PersistentFlags().StringVarP(&pkiConfigFile, "config-file", "c", "/config/config.toml",
		"The config file of the manager")

	issuingCACmd := &cobra.Command{
		Use:   "issuing-ca",
		Short: "Manage the issuing CAs of the platform",
		Long: `An issuing CA signs the CAs of the tenants. The offline root signs its certificate
in a ceremony, away from the manager:

  1. manager pki issuing-ca create-csr --name station-issuing-g2 \
       --subject "CN=Station Issuing CA G2,O=Example" --out issuing-g2.csr
  2. the root signs issuing-g2.csr as a CA: basic constraints CA:true with a path
     length of 1, key usage keyCertSign and cRLSign
  3. manager pki issuing-ca import --cert issuing-g2.pem --root root.pem \
       --key-ref <the key reference that step 1 printed> --activate`,
	}
	issuingCACmd.AddCommand(newIssuingCACreateCSRCmd(open), newIssuingCAImportCmd(open), newIssuingCAListCmd(open),
		newIssuingCAActivateCmd(open), newIssuingCARevokeCmd(open))

	tenantCACmd := &cobra.Command{
		Use:   "tenant-ca",
		Short: "Manage the CAs of the tenants",
		Long: `The CA of a tenant signs the certificates of its charge stations. The manager
creates and renews these CAs by itself: the commands are for what it does not do
by itself, like revoking one.`,
	}
	tenantCACmd.AddCommand(newTenantCAEnsureCmd(open), newTenantCARotateCmd(open), newTenantCAListCmd(open),
		newTenantCARevokeCmd(open))

	pkiCmd.AddCommand(subcommandsOnly(issuingCACmd), subcommandsOnly(tenantCACmd), newDevBootstrapCmd(open))
	return subcommandsOnly(pkiCmd)
}

// subcommandsOnly makes a command that only groups other commands fail for what is none
// of them, instead of showing its help as if nothing was wrong: a command with a typing
// mistake in it did not do what was asked.
func subcommandsOnly(cmd *cobra.Command) *cobra.Command {
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return cmd.Help()
		}
		return fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())
	}
	return cmd
}

// pkiRun returns the RunE of a pki command: it opens what the command works with, runs
// it, and gives it back.
func pkiRun(open pkiOpener, run func(ctx context.Context, env *pkiEnv) error) func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		// what goes wrong from here on is not a wrong use of the command
		cmd.SilenceUsage = true
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		env, closeEnv, err := open(ctx, cmd.OutOrStdout())
		if err != nil {
			return err
		}
		defer closeEnv()
		if err := run(ctx, env); err != nil {
			return err
		}
		return env.outErr
	}
}

// requireFlags makes the flags required. A name that is no flag of the command is a
// mistake in this file.
func requireFlags(cmd *cobra.Command, names ...string) {
	for _, name := range names {
		if err := cmd.MarkFlagRequired(name); err != nil {
			panic(err)
		}
	}
}

func newIssuingCACreateCSRCmd(open pkiOpener) *cobra.Command {
	var name, subject, out string
	cmd := &cobra.Command{
		Use:   "create-csr",
		Short: "Create the key of a new issuing CA and a certificate request for the root",
		Long: `Creates a signing key with the name where [pki] key_backend keeps keys, and writes
a certificate request (PKCS #10, PEM) that this key signed. A name that has a key
already gives a request for that key.

The subject is a list of attributes like "CN=Station Issuing CA G2,O=Example":
CN, O, OU, C, L and ST are known.`,
		Example: `  manager pki issuing-ca create-csr --name station-issuing-g2 \
    --subject "CN=Station Issuing CA G2,O=Example" --out issuing-g2.csr`,
		Args: cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.createIssuingCACSR(ctx, name, subject, out)
		}),
	}
	cmd.Flags().StringVar(&name, "name", "", "The name of the key of the issuing CA")
	cmd.Flags().StringVar(&subject, "subject", "", "The subject of the certificate that is asked for")
	cmd.Flags().StringVar(&out, "out", "", "The file that the certificate request is written to")
	requireFlags(cmd, "name", "subject", "out")
	return cmd
}

func newIssuingCAImportCmd(open pkiOpener) *cobra.Command {
	var certFile, rootFile, keyRef string
	var activate bool
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Store the certificate that the root signed for an issuing CA",
		Long: `Checks the certificate of an issuing CA and stores it with the certificate of the
root and the reference to its key. It is refused unless the root signed it, it is
valid now, it is a CA that may sign certificates and that allows a CA below it
(path length 1 at least, or none), and the key reference gives the key of the
certificate, with which the manager can sign.

The issuing CA signs nothing before it is activated (--activate, or the activate
command).`,
		Example: `  manager pki issuing-ca import --cert issuing-g2.pem --root root.pem \
    --key-ref "vault-transit://transit/station-issuing-g2?version=1" --activate`,
		Args: cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.importIssuingCA(ctx, certFile, rootFile, keyRef, activate)
		}),
	}
	cmd.Flags().StringVar(&certFile, "cert", "", "The file with the certificate of the issuing CA (PEM)")
	cmd.Flags().StringVar(&rootFile, "root", "", "The file with the certificate of the root that signed it (PEM)")
	cmd.Flags().StringVar(&keyRef, "key-ref", "", "The reference to the key of the issuing CA, as create-csr printed it")
	cmd.Flags().BoolVar(&activate, "activate", false, "Make it the issuing CA that signs the CAs of the tenants")
	requireFlags(cmd, "cert", "root", "key-ref")
	return cmd
}

func newIssuingCAListCmd(open pkiOpener) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the issuing CAs",
		Args:  cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.listIssuingCAs(ctx)
		}),
	}
}

func newIssuingCAActivateCmd(open pkiOpener) *cobra.Command {
	var id string
	cmd := &cobra.Command{
		Use:   "activate",
		Short: "Make an issuing CA the one that signs the CAs of the tenants",
		Long: `Makes the issuing CA the active one: it signs the CAs of the tenants from then on,
and the one that was active does not any more. The manager then renews the CAs
that the other issuing CAs signed under the active one (job pki-rotate); the CAs
that they replace stay trusted until they end.`,
		Args: cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			ca, err := env.issuingCA(ctx, id)
			if err != nil {
				return err
			}
			return env.activateIssuingCA(ctx, ca)
		}),
	}
	cmd.Flags().StringVar(&id, "id", "", "The id of the issuing CA")
	requireFlags(cmd, "id")
	return cmd
}

func newIssuingCARevokeCmd(open pkiOpener) *cobra.Command {
	var id string
	var yes bool
	cmd := &cobra.Command{
		Use:   "revoke",
		Short: "Revoke an issuing CA and every tenant CA that it signed",
		Long: `Revokes the issuing CA and every CA of a tenant that it signed: the certificates of
the charge stations that these CAs signed are refused from then on, until the
charge stations have new ones. The tenants that are left without a CA get a new
one under the active issuing CA, here and by the manager (job pki-rotate).

Without --yes the command only says what it would revoke.`,
		Args: cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.revokeIssuingCA(ctx, id, yes)
		}),
	}
	cmd.Flags().StringVar(&id, "id", "", "The id of the issuing CA")
	cmd.Flags().BoolVar(&yes, "yes", false, "Revoke: without it nothing is changed")
	requireFlags(cmd, "id")
	return cmd
}

func newTenantCAEnsureCmd(open pkiOpener) *cobra.Command {
	var orgId string
	cmd := &cobra.Command{
		Use:   "ensure",
		Short: "Create the CA of a tenant that has none",
		Args:  cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.ensureTenantCA(ctx, orgId)
		}),
	}
	cmd.Flags().StringVar(&orgId, "org-id", "", "The org id of the tenant")
	requireFlags(cmd, "org-id")
	return cmd
}

func newTenantCARotateCmd(open pkiOpener) *cobra.Command {
	var orgId string
	cmd := &cobra.Command{
		Use:   "rotate",
		Short: "Give a tenant the next generation of its CA",
		Long: `Creates the next generation of the CA of the tenant and signs the new certificates
of its charge stations with it. The CA that signed before stays trusted until it
ends: nothing is revoked.`,
		Args: cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.rotateTenantCA(ctx, orgId)
		}),
	}
	cmd.Flags().StringVar(&orgId, "org-id", "", "The org id of the tenant")
	requireFlags(cmd, "org-id")
	return cmd
}

func newTenantCAListCmd(open pkiOpener) *cobra.Command {
	var orgId string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the CAs that the certificates of the charge stations of a tenant may chain to",
		Args:  cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.listTenantCAs(ctx, orgId)
		}),
	}
	cmd.Flags().StringVar(&orgId, "org-id", "", "The org id of the tenant")
	requireFlags(cmd, "org-id")
	return cmd
}

func newTenantCARevokeCmd(open pkiOpener) *cobra.Command {
	var orgId, anchorId, reason string
	var yes bool
	cmd := &cobra.Command{
		Use:   "revoke",
		Short: "Revoke a CA of a tenant",
		Long: `Revokes one CA of the tenant (list shows their ids): the certificates of the charge
stations that it signed are refused from then on, until the charge stations have
new ones. A tenant that is left without a CA gets the next generation at once.

Without --yes the command only says what it would revoke.`,
		Args: cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.revokeTenantCA(ctx, orgId, anchorId, reason, yes)
		}),
	}
	cmd.Flags().StringVar(&orgId, "org-id", "", "The org id of the tenant")
	cmd.Flags().StringVar(&anchorId, "anchor-id", "", "The id of the CA")
	cmd.Flags().StringVar(&reason, "reason", "", "Why it is revoked, for the record")
	cmd.Flags().BoolVar(&yes, "yes", false, "Revoke: without it nothing is changed")
	requireFlags(cmd, "org-id", "anchor-id", "reason")
	return cmd
}

func newDevBootstrapCmd(open pkiOpener) *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "dev-bootstrap",
		Short: "Create a root and an active issuing CA for development",
		Long: `Sets up a station PKI for development in one step: it creates a root and an issuing
CA, and stores and activates the issuing CA. The key of the issuing CA is a file
of the "file" key backend; the certificates and the key of the root are written
to the directory as root.pem, issuing-ca.pem and root-key.pem.

It only runs with ENVIRONMENT=dev and [pki] key_backend = "file", on a station PKI
that has no issuing CA: keys in files are no keys for anything else.`,
		Args: cobra.NoArgs,
		RunE: pkiRun(open, func(ctx context.Context, env *pkiEnv) error {
			return env.devBootstrap(ctx, dir)
		}),
	}
	cmd.Flags().StringVar(&dir, "dir", "", "The directory that the certificates and the key of the root are written to")
	requireFlags(cmd, "dir")
	return cmd
}

// createIssuingCACSR creates the key of an issuing CA (or finds the key of the name) and
// writes a certificate request that it signed.
func (e *pkiEnv) createIssuingCACSR(ctx context.Context, name, subject, outFile string) error {
	if err := pki.ValidateKeyName(name); err != nil {
		return fmt.Errorf("--name: %w", err)
	}
	// the keys of the tenant CAs have their own names: an issuing CA never shares one
	if prefix := e.Provisioner.Config.TenantKeyPrefix; prefix != "" && strings.HasPrefix(name, prefix) {
		return fmt.Errorf("--name: a name that starts with %q is the name of the key of a tenant CA ([pki] tenant_key_prefix)", prefix)
	}
	subjectName, err := parseSubject(subject)
	if err != nil {
		return fmt.Errorf("--subject: %w", err)
	}
	// before a key is created
	if err := checkNoFile(outFile); err != nil {
		return fmt.Errorf("--out: %w", err)
	}

	keyRef, err := e.Keys.CreateSigningKey(ctx, name)
	if err != nil {
		return fmt.Errorf("create the key %s: %w", name, err)
	}
	signer, err := e.Keys.Signer(ctx, keyRef)
	if err != nil {
		return fmt.Errorf("the key %s: %w", name, err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: subjectName}, signer)
	if err != nil {
		return fmt.Errorf("sign the certificate request with the key %s: %w", name, err)
	}
	request, err := x509.ParseCertificateRequest(der)
	if err == nil {
		err = request.CheckSignature()
	}
	if err != nil {
		return fmt.Errorf("the key %s gave a certificate request that does not verify: %w", name, err)
	}
	if err := writeNewFile(outFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), 0o644); err != nil {
		return fmt.Errorf("--out: %w", err)
	}

	e.printf("certificate request written to %s\n", outFile)
	e.printf("  subject:        %s\n", request.Subject.String())
	e.printf("  public key:     sha256 %s\n", publicKeyFingerprint(request.RawSubjectPublicKeyInfo))
	e.printf("  key reference:  %s\n", keyRef)
	e.printf("\nHave the offline root sign the request as a CA (basic constraints CA:true with a path\n")
	e.printf("length of 1, key usage keyCertSign and cRLSign), then store the certificate:\n\n")
	e.printf("  manager pki issuing-ca import --cert <certificate> --root <root certificate> \\\n")
	e.printf("    --key-ref %q\n", keyRef)
	return nil
}

// importIssuingCA checks and stores the certificate of an issuing CA, and activates it
// when asked. An issuing CA that is stored already, with the same key reference, is
// found again: so the command can be run again after it failed half way.
func (e *pkiEnv) importIssuingCA(ctx context.Context, certFile, rootFile, keyRef string, activate bool) error {
	cert, err := readCertificateFile(certFile)
	if err != nil {
		return fmt.Errorf("--cert: %w", err)
	}
	root, err := readCertificateFile(rootFile)
	if err != nil {
		return fmt.Errorf("--root: %w", err)
	}
	if err := store.ValidateKeyRef(keyRef); err != nil {
		return fmt.Errorf("--key-ref: %w", err)
	}
	if err := checkIssuingCACertificate(cert, root, e.now()); err != nil {
		return err
	}
	if err := e.checkIssuingCAKey(ctx, cert, keyRef); err != nil {
		return fmt.Errorf("--key-ref: %w", err)
	}

	ca := &store.PlatformIssuingCA{
		CertificatePem:     store.EncodeCertificatePEM(cert),
		RootCertificatePem: store.EncodeCertificatePEM(root),
		KeyRef:             keyRef,
	}
	err = e.Trust.AddPlatformIssuingCA(ctx, ca)
	switch {
	case errors.Is(err, store.ErrAlreadyExists):
		stored, findErr := e.issuingCAByFingerprint(ctx, store.CertificateFingerprint(cert))
		if findErr != nil {
			return findErr
		}
		if stored == nil {
			return fmt.Errorf("store the issuing CA: %w", err)
		}
		if stored.KeyRef != keyRef {
			return fmt.Errorf("the certificate is the one of issuing CA %s, which is stored with another key reference", stored.Id)
		}
		ca = stored
		e.printf("the issuing CA is stored already\n")
	case err != nil:
		return fmt.Errorf("store the issuing CA: %w", err)
	default:
		e.printf("issuing CA stored\n")
	}
	e.printIssuingCA(ca)

	if !activate {
		if !ca.Active {
			e.printf("\nIt signs nothing yet. To have it sign the CAs of the tenants:\n\n")
			e.printf("  manager pki issuing-ca activate --id %s\n", ca.Id)
		}
		return nil
	}
	e.printf("\n")
	return e.activateIssuingCA(ctx, ca)
}

// issuingCA returns the issuing CA of the id.
func (e *pkiEnv) issuingCA(ctx context.Context, id string) (*store.PlatformIssuingCA, error) {
	ca, err := e.Trust.GetPlatformIssuingCA(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("issuing CA %s: %w", id, err)
	}
	if ca == nil {
		return nil, fmt.Errorf("there is no issuing CA %s (manager pki issuing-ca list shows the ids)", id)
	}
	return ca, nil
}

func (e *pkiEnv) issuingCAByFingerprint(ctx context.Context, fingerprint string) (*store.PlatformIssuingCA, error) {
	cas, err := e.Trust.ListPlatformIssuingCAs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the issuing CAs: %w", err)
	}
	for _, ca := range cas {
		if ca.FingerprintSHA256 == fingerprint {
			return ca, nil
		}
	}
	return nil, nil
}

// activateIssuingCA makes the issuing CA the active one, after checking that the manager
// can sign with it: an issuing CA whose key cannot be used would stop every tenant CA
// from being created.
func (e *pkiEnv) activateIssuingCA(ctx context.Context, ca *store.PlatformIssuingCA) error {
	if ca.RevokedAt != nil {
		return fmt.Errorf("issuing CA %s is revoked: a revoked issuing CA signs nothing", ca.Id)
	}
	cert, err := store.ParseCertificatePEM(ca.CertificatePem)
	if err != nil {
		return fmt.Errorf("issuing CA %s: its certificate %w", ca.Id, err)
	}
	if now := e.now(); now.After(cert.NotAfter) {
		return fmt.Errorf("issuing CA %s ended at %s", ca.Id, cert.NotAfter.UTC().Format(timeFormat))
	}
	if err := e.checkIssuingCAKey(ctx, cert, ca.KeyRef); err != nil {
		return fmt.Errorf("issuing CA %s: %w", ca.Id, err)
	}

	previous, err := e.Trust.GetActivePlatformIssuingCA(ctx)
	if err != nil {
		return fmt.Errorf("the active issuing CA: %w", err)
	}
	if previous != nil && previous.Id == ca.Id {
		e.printf("issuing CA %s is the active one already\n", ca.Id)
		return nil
	}
	if err := e.Trust.SetActivePlatformIssuingCA(ctx, ca.Id); err != nil {
		return fmt.Errorf("activate issuing CA %s: %w", ca.Id, err)
	}
	e.printf("issuing CA %s is active: it signs the CAs of the tenants from now on\n", ca.Id)
	if previous != nil {
		e.printf("The manager renews the CAs that issuing CA %s signed under it (job %s, every %s);\n",
			previous.Id, pki.RotateJobName, pki.RotateJobInterval)
		e.printf("the CAs that they replace stay trusted until they end.\n")
	}
	return nil
}

func (e *pkiEnv) listIssuingCAs(ctx context.Context) error {
	cas, err := e.Trust.ListPlatformIssuingCAs(ctx)
	if err != nil {
		return fmt.Errorf("list the issuing CAs: %w", err)
	}
	if len(cas) == 0 {
		e.printf("there is no issuing CA\n")
		return nil
	}
	now := e.now()
	return e.table(func(row func(cells ...string)) {
		row("ID", "STATE", "VALID UNTIL", "FINGERPRINT (SHA-256)", "KEY REFERENCE", "SUBJECT")
		for _, ca := range cas {
			row(ca.Id, issuingCAState(ca, now), ca.NotAfter.UTC().Format(timeFormat), ca.FingerprintSHA256, ca.KeyRef, ca.Subject)
		}
	})
}

// issuingCAState says in a word what an issuing CA is at the time.
func issuingCAState(ca *store.PlatformIssuingCA, now time.Time) string {
	switch {
	case ca.RevokedAt != nil:
		return "revoked"
	case now.After(ca.NotAfter):
		return "ended"
	case ca.Active:
		return "active"
	}
	return "not active"
}

func (e *pkiEnv) printIssuingCA(ca *store.PlatformIssuingCA) {
	e.printf("  id:             %s\n", ca.Id)
	e.printf("  state:          %s\n", issuingCAState(ca, e.now()))
	e.printf("  subject:        %s\n", ca.Subject)
	e.printf("  fingerprint:    sha256 %s\n", ca.FingerprintSHA256)
	e.printf("  valid until:    %s\n", ca.NotAfter.UTC().Format(timeFormat))
	e.printf("  key reference:  %s\n", ca.KeyRef)
}

// revokeIssuingCA says what a revocation of the issuing CA touches and, when confirmed,
// revokes it with every tenant CA that it signed.
func (e *pkiEnv) revokeIssuingCA(ctx context.Context, id string, confirmed bool) error {
	ca, err := e.issuingCA(ctx, id)
	if err != nil {
		return err
	}
	impact, err := e.Provisioner.ImpactOfIssuingCA(ctx, ca.Id)
	if err != nil {
		return err
	}
	active, err := e.Trust.GetActivePlatformIssuingCA(ctx)
	if err != nil {
		return fmt.Errorf("the active issuing CA: %w", err)
	}

	e.printf("issuing CA\n")
	e.printIssuingCA(ca)
	e.printf("\nRevoking it revokes %s that it signed, of %s: the certificates of the charge\n",
		count(impact.Intermediates, "tenant CA"), count(impact.Orgs, "org"))
	e.printf("stations that these CAs signed are refused from then on.\n")
	signing, get := countVerb(impact.SigningOrgs, "org", "signs", "sign"), "get"
	if impact.SigningOrgs == 1 {
		get = "gets"
	}
	switch {
	case active != nil && active.Id != ca.Id:
		e.printf("%s with one of them and %s a new CA under the active issuing CA %s.\n", signing, get, active.Id)
	default:
		e.printf("%s with one of them. No other issuing CA is active: no org gets a new CA, and no\n", signing)
		e.printf("tenant its first one, until another issuing CA is imported and activated.\n")
	}
	if ca.RevokedAt != nil {
		e.printf("It was revoked at %s: revoking it again finishes what was left then.\n", ca.RevokedAt.UTC().Format(timeFormat))
	}
	if !confirmed {
		e.printf("\nNothing was revoked. Run the command again with --yes to revoke.\n")
		return nil
	}

	result, err := e.Provisioner.RevokeIssuingCA(ctx, ca.Id)
	if err != nil && !errors.Is(err, pki.ErrNoIssuingCA) {
		if result.Revoked || result.IntermediatesRevoked > 0 {
			e.printf("\nBefore the error: the issuing CA is revoked, and %s.\n", count(result.IntermediatesRevoked, "tenant CA"))
		}
		return err
	}
	if result.Revoked {
		e.printf("\nissuing CA %s is revoked\n", ca.Id)
	} else {
		e.printf("\nissuing CA %s was revoked before\n", ca.Id)
	}
	e.printf("  tenant CAs revoked now:    %d\n", result.IntermediatesRevoked)
	e.printf("  orgs with a new CA:        %d\n", result.Reprovisioned)
	e.printf("  orgs without a CA so far:  %d\n", result.Pending)
	if result.Pending > 0 && err == nil {
		e.printf("The manager creates the CAs that are missing (job %s, every %s).\n", pki.RotateJobName, pki.RotateJobInterval)
	}
	return err
}

func (e *pkiEnv) ensureTenantCA(ctx context.Context, orgId string) error {
	before, err := e.Trust.GetSigningIntermediate(ctx, orgId)
	if err != nil {
		return fmt.Errorf("the CA of org %s: %w", orgId, err)
	}
	anchor, err := e.Provisioner.EnsureTenantIntermediate(ctx, orgId)
	if err != nil {
		return err
	}
	if before != nil && before.Id == anchor.Id {
		e.printf("org %s has its CA already\n", anchor.OrgId)
	} else {
		e.printf("org %s has a new CA\n", anchor.OrgId)
	}
	e.printTenantCA(anchor)
	return nil
}

func (e *pkiEnv) rotateTenantCA(ctx context.Context, orgId string) error {
	before, err := e.Trust.GetSigningIntermediate(ctx, orgId)
	if err != nil {
		return fmt.Errorf("the CA of org %s: %w", orgId, err)
	}
	anchor, err := e.Provisioner.Rotate(ctx, orgId, pki.RotationManual)
	if err != nil {
		return err
	}
	e.printf("org %s has a new CA\n", anchor.OrgId)
	e.printTenantCA(anchor)
	if before != nil {
		e.printf("The CA that signed before (generation %d, id %s) stays trusted until it ends.\n", before.Generation, before.Id)
	}
	return nil
}

func (e *pkiEnv) listTenantCAs(ctx context.Context, orgId string) error {
	anchors, err := e.Trust.ListTrustAnchors(ctx, orgId)
	if err != nil {
		return fmt.Errorf("the CAs of org %s: %w", orgId, err)
	}
	if len(anchors) == 0 {
		e.printf("org %s has no CA\n", orgId)
		return nil
	}
	now := e.now()
	return e.table(func(row func(cells ...string)) {
		row("ID", "KIND", "GENERATION", "STATE", "VALID UNTIL", "FINGERPRINT (SHA-256)", "SUBJECT")
		for _, anchor := range anchors {
			generation := "-"
			if anchor.Kind == store.TrustAnchorPlatformIntermediate {
				generation = fmt.Sprintf("%d", anchor.Generation)
			}
			row(anchor.Id, string(anchor.Kind), generation, tenantCAState(anchor, now),
				anchor.NotAfter.UTC().Format(timeFormat), anchor.FingerprintSHA256, anchor.Subject)
		}
	})
}

// tenantCAState says in a word what a trust anchor of an org is at the time.
func tenantCAState(anchor *store.TrustAnchor, now time.Time) string {
	switch {
	case anchor.RevokedAt != nil:
		return "revoked"
	case now.After(anchor.NotAfter):
		return "ended"
	case anchor.Signing:
		return "signing"
	}
	return "trusted"
}

func (e *pkiEnv) printTenantCA(anchor *store.TrustAnchor) {
	e.printf("  id:             %s\n", anchor.Id)
	e.printf("  generation:     %d\n", anchor.Generation)
	e.printf("  state:          %s\n", tenantCAState(anchor, e.now()))
	e.printf("  subject:        %s\n", anchor.Subject)
	e.printf("  fingerprint:    sha256 %s\n", anchor.FingerprintSHA256)
	e.printf("  valid until:    %s\n", anchor.NotAfter.UTC().Format(timeFormat))
	if anchor.KeyRef != nil {
		e.printf("  key reference:  %s\n", *anchor.KeyRef)
	}
}

// revokeTenantCA says what a revocation of a CA of the org touches and, when confirmed,
// revokes it.
func (e *pkiEnv) revokeTenantCA(ctx context.Context, orgId, anchorId, reason string, confirmed bool) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New("--reason: say why the CA is revoked")
	}
	anchor, err := e.Trust.GetTrustAnchor(ctx, orgId, anchorId)
	if err != nil {
		return fmt.Errorf("CA %s of org %s: %w", anchorId, orgId, err)
	}
	if anchor == nil {
		return fmt.Errorf("org %s has no CA %s (manager pki tenant-ca list --org-id %s shows the ids)", orgId, anchorId, orgId)
	}
	if anchor.Kind != store.TrustAnchorPlatformIntermediate {
		return fmt.Errorf("CA %s was uploaded by org %s: the org takes it away itself, the platform does not revoke it", anchor.Id, anchor.OrgId)
	}

	e.printf("CA of org %s\n", anchor.OrgId)
	e.printTenantCA(anchor)
	e.printf("\nRevoking it touches 1 org: the certificates of its charge stations that this CA signed\n")
	e.printf("are refused from then on.\n")
	switch {
	case anchor.RevokedAt != nil:
		e.printf("It was revoked at %s.\n", anchor.RevokedAt.UTC().Format(timeFormat))
	case anchor.Signing:
		e.printf("It is the CA that signs for the org: the org gets the next generation at once.\n")
	}
	if !confirmed {
		e.printf("\nNothing was revoked. Run the command again with --yes to revoke.\n")
		return nil
	}

	result, err := e.Provisioner.RevokeIntermediate(ctx, anchor.OrgId, anchor.Id, reason)
	switch {
	case result.Revoked:
		e.printf("\nCA %s of org %s is revoked\n", anchor.Id, anchor.OrgId)
	case err == nil:
		e.printf("\nCA %s of org %s was revoked before\n", anchor.Id, anchor.OrgId)
	}
	if result.Replacement != nil {
		e.printf("org %s has a new CA\n", anchor.OrgId)
		e.printTenantCA(result.Replacement)
	}
	return err
}

// devBootstrap creates a root and an issuing CA for development, and stores and
// activates the issuing CA.
func (e *pkiEnv) devBootstrap(ctx context.Context, dir string) error {
	if !e.Dev {
		return errors.New("pki dev-bootstrap only runs for development (ENVIRONMENT=dev): it creates CAs whose keys are files")
	}
	if e.KeyBackend != keyBackendFile {
		return fmt.Errorf("pki dev-bootstrap needs [pki] key_backend = %q: the key of its issuing CA is a file", keyBackendFile)
	}
	existing, err := e.Trust.ListPlatformIssuingCAs(ctx)
	if err != nil {
		return fmt.Errorf("list the issuing CAs: %w", err)
	}
	if len(existing) > 0 {
		return fmt.Errorf("the station PKI has %s already: pki dev-bootstrap only sets up one that has none", count(len(existing), "issuing CA"))
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("--dir: %w", err)
	}
	rootFile, rootKeyFile, issuingCAFile := filepath.Join(dir, devRootFile), filepath.Join(dir, devRootKeyFile), filepath.Join(dir, devIssuingCAFile)
	for _, file := range []string{rootFile, rootKeyFile, issuingCAFile} {
		if err := checkNoFile(file); err != nil {
			return fmt.Errorf("--dir: %w", err)
		}
	}

	keyRef, err := e.Keys.CreateSigningKey(ctx, devIssuingKeyName)
	if err != nil {
		return fmt.Errorf("create the key %s: %w", devIssuingKeyName, err)
	}
	signer, err := e.Keys.Signer(ctx, keyRef)
	if err != nil {
		return fmt.Errorf("the key %s: %w", devIssuingKeyName, err)
	}

	now := e.now()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("create the key of the root: %w", err)
	}
	rootTemplate, err := devCATemplate("Station Root CA (development)", now, devRootYears)
	if err != nil {
		return err
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTemplate, rootTemplate, &rootKey.PublicKey, rootKey)
	if err != nil {
		return fmt.Errorf("sign the certificate of the root: %w", err)
	}
	root, err := x509.ParseCertificate(rootDER)
	if err != nil {
		return fmt.Errorf("the certificate of the root: %w", err)
	}
	issuingTemplate, err := devCATemplate("Station Issuing CA (development)", now, devIssuingCAYears)
	if err != nil {
		return err
	}
	// the CAs of the tenants are the only CAs below it
	issuingTemplate.MaxPathLen = 1
	issuingDER, err := x509.CreateCertificate(rand.Reader, issuingTemplate, root, signer.Public(), rootKey)
	if err != nil {
		return fmt.Errorf("sign the certificate of the issuing CA: %w", err)
	}
	rootKeyDER, err := x509.MarshalPKCS8PrivateKey(rootKey)
	if err != nil {
		return fmt.Errorf("the key of the root: %w", err)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("--dir: %w", err)
	}
	written := []string{}
	// what was written is taken away again when the issuing CA is not stored, so that the
	// command can be run again
	stored := false
	defer func() {
		if stored {
			return
		}
		for _, file := range written {
			_ = os.Remove(file)
		}
	}()
	for _, file := range []struct {
		name string
		data []byte
		perm os.FileMode
	}{
		{rootKeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rootKeyDER}), 0o600},
		{rootFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}), 0o644},
		{issuingCAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuingDER}), 0o644},
	} {
		if err := writeNewFile(file.name, file.data, file.perm); err != nil {
			return fmt.Errorf("--dir: %w", err)
		}
		written = append(written, file.name)
	}

	// stored and activated as a certificate from a ceremony is: with every check
	if err := e.importIssuingCA(ctx, issuingCAFile, rootFile, keyRef, true); err != nil {
		return err
	}
	stored = true
	e.printf("\nThe certificate of the root is %s: the charge stations and whoever checks their\n", rootFile)
	e.printf("certificates trust it. Its key is %s.\n", rootKeyFile)
	return nil
}

// devCATemplate returns the certificate of a CA for development that is valid for the
// years from now.
func devCATemplate(commonName string, now time.Time, years int) (*x509.Certificate, error) {
	serial, err := pki.NewSerialNumber()
	if err != nil {
		return nil, err
	}
	return &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(years, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}, nil
}

// checkIssuingCACertificate checks a certificate that is to be an issuing CA of the
// station PKI, and the certificate of the root that signed it, at the time now.
func checkIssuingCACertificate(cert, root *x509.Certificate, now time.Time) error {
	if err := store.CheckCACertificate(root); err != nil {
		return fmt.Errorf("--root: the certificate %w", err)
	}
	if err := root.CheckSignatureFrom(root); err != nil {
		return errors.New("--root: the certificate is not self-signed: it is not the certificate of a root")
	}
	if now.Before(root.NotBefore) || now.After(root.NotAfter) {
		return fmt.Errorf("--root: the certificate is not valid now: it is valid from %s to %s",
			root.NotBefore.UTC().Format(timeFormat), root.NotAfter.UTC().Format(timeFormat))
	}
	if bytes.Equal(cert.Raw, root.Raw) {
		return errors.New("--cert: the certificate is the one of the root: an issuing CA is a CA that the root signed")
	}
	if err := store.CheckCACertificate(cert); err != nil {
		return fmt.Errorf("--cert: the certificate %w", err)
	}
	if err := cert.CheckSignatureFrom(root); err != nil {
		return errors.New("--cert: the certificate was not signed by the root of --root")
	}
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return fmt.Errorf("--cert: the certificate is not valid now: it is valid from %s to %s",
			cert.NotBefore.UTC().Format(timeFormat), cert.NotAfter.UTC().Format(timeFormat))
	}
	// the CA of a tenant is a CA below the issuing CA, which is a CA below the root
	if length, limited := pathLength(cert); limited && length < 1 {
		return errors.New("--cert: the certificate allows no CA below it (path length 0): the CAs of the tenants are CAs below the issuing CA, so it needs a path length of 1 at least, or none")
	}
	if length, limited := pathLength(root); limited && length < 2 {
		return fmt.Errorf("--root: the certificate has a path length of %d: the issuing CA and the CAs of the tenants below it need 2 at least, or none", length)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return fmt.Errorf("--cert: the certificate does not chain to the root of --root: %w", err)
	}
	// a CA that names what its certificates are for must allow what a charge station
	// does with its certificate
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return errors.New("--cert: the certificate, or the one of the root, limits what the certificates below it are used for (extended key usage) and leaves out client authentication, which is what a charge station does with its certificate")
	}
	return nil
}

// pathLength returns how many CAs the certificate of a CA allows in a chain below it, and
// whether it sets a limit at all.
func pathLength(cert *x509.Certificate) (int, bool) {
	switch {
	case !cert.BasicConstraintsValid:
		return 0, false
	case cert.MaxPathLen > 0:
		return cert.MaxPathLen, true
	case cert.MaxPathLen == 0 && cert.MaxPathLenZero:
		return 0, true
	}
	return 0, false
}

// checkIssuingCAKey checks that the key reference gives the key of the certificate and
// that the manager can sign with it: a reference to a key that it may see and not use
// is found here, and not when the first tenant needs its CA.
func (e *pkiEnv) checkIssuingCAKey(ctx context.Context, cert *x509.Certificate, keyRef string) error {
	signer, err := e.Keys.Signer(ctx, keyRef)
	if err != nil {
		return fmt.Errorf("the key reference gives no key: %w", err)
	}
	if !pki.SignerMatchesCertificate(signer, cert) {
		return errors.New("the key reference names another key than the one of the certificate")
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "key check"}}, signer)
	if err != nil {
		return fmt.Errorf("the key of the key reference does not sign: %w", err)
	}
	request, err := x509.ParseCertificateRequest(der)
	if err == nil {
		err = request.CheckSignature()
	}
	if err != nil {
		return fmt.Errorf("the key of the key reference gives a signature that does not verify: %w", err)
	}
	return nil
}

// parseSubject reads the subject of a certificate from a list of attributes like
// "CN=Station Issuing CA G2,O=Example". The attributes are separated by commas; a comma,
// a plus sign, an equals sign or a backslash in a value has a backslash in front. CN is
// required and is there once, like C; O, OU, L and ST may be there more than once.
func parseSubject(subject string) (pkix.Name, error) {
	var name pkix.Name
	if !utf8.ValidString(subject) {
		return name, errors.New("is no text")
	}
	if strings.TrimSpace(subject) == "" {
		return name, errors.New(`is empty: give the attributes like "CN=Station Issuing CA G2,O=Example"`)
	}

	var attributes [][2]string
	var key, value strings.Builder
	inValue := false
	end := func() error {
		attribute, text := strings.ToUpper(strings.TrimSpace(key.String())), strings.TrimSpace(value.String())
		switch {
		case !inValue:
			return fmt.Errorf("%q is no attribute: an attribute is a type and a value, like CN=name", strings.TrimSpace(key.String()))
		case attribute == "":
			return errors.New("an attribute has no type")
		case text == "":
			return fmt.Errorf("the attribute %s has no value", attribute)
		case utf8.RuneCountInString(text) > maxSubjectValueLength:
			return fmt.Errorf("the value of the attribute %s has more than %d characters", attribute, maxSubjectValueLength)
		}
		attributes = append(attributes, [2]string{attribute, text})
		key.Reset()
		value.Reset()
		inValue = false
		return nil
	}
	escaped := false
	for _, r := range subject {
		switch {
		case unicode.IsControl(r):
			return name, errors.New("holds a control character")
		case escaped:
			escaped = false
			if !inValue {
				return name, errors.New("a backslash is only allowed in the value of an attribute")
			}
			value.WriteRune(r)
		case r == '\\':
			escaped = true
		case r == '+':
			if inValue {
				return name, errors.New(`a plus sign joins two attributes, which is not supported: write "\+" for a plus sign in a value`)
			}
			return name, errors.New("a plus sign is not allowed in the type of an attribute")
		case r == ',':
			if err := end(); err != nil {
				return name, err
			}
		case r == '=' && !inValue:
			inValue = true
		case inValue:
			value.WriteRune(r)
		default:
			key.WriteRune(r)
		}
	}
	if escaped {
		return name, errors.New("ends with a backslash")
	}
	if err := end(); err != nil {
		return name, err
	}

	for _, attribute := range attributes {
		text := attribute[1]
		switch attribute[0] {
		case "CN":
			if name.CommonName != "" {
				return name, errors.New("has more than one CN")
			}
			name.CommonName = text
		case "O":
			name.Organization = append(name.Organization, text)
		case "OU":
			name.OrganizationalUnit = append(name.OrganizationalUnit, text)
		case "C":
			if len(name.Country) > 0 {
				return name, errors.New("has more than one C")
			}
			if len(text) != 2 || strings.ToUpper(text) != text || strings.Trim(text, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
				return name, errors.New("the country (C) is a code of two capital letters")
			}
			name.Country = []string{text}
		case "L":
			name.Locality = append(name.Locality, text)
		case "ST":
			name.Province = append(name.Province, text)
		default:
			return name, fmt.Errorf("the attribute type %s is not known: CN, O, OU, C, L and ST are", attribute[0])
		}
	}
	if name.CommonName == "" {
		return name, errors.New("has no CN: the certificate of a CA needs a common name")
	}
	return name, nil
}

// publicKeyFingerprint returns the SHA-256 hash of a public key (its
// SubjectPublicKeyInfo) in hex, which names the key without being it.
func publicKeyFingerprint(subjectPublicKeyInfo []byte) string {
	sum := sha256.Sum256(subjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// readCertificateFile reads the one certificate of a PEM file.
func readCertificateFile(name string) (*x509.Certificate, error) {
	//#nosec G304 - only files specified by the person running the command are read
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxPKIFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if len(data) > maxPKIFileSize {
		return nil, fmt.Errorf("the file %s is larger than %d bytes: that is no certificate", name, maxPKIFileSize)
	}
	cert, err := store.ParseCertificatePEM(string(data))
	if err != nil {
		return nil, fmt.Errorf("the file %s %w", name, err)
	}
	return cert, nil
}

// checkNoFile refuses the name of a file that exists: no command overwrites a file.
func checkNoFile(name string) error {
	_, err := os.Lstat(name)
	switch {
	case err == nil:
		return fmt.Errorf("the file %s exists already: it is not overwritten", name)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}
	return err
}

// writeNewFile writes a file that does not exist yet.
func writeNewFile(name string, data []byte, perm os.FileMode) error {
	//#nosec G304 - only files specified by the person running the command are written
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("the file %s exists already: it is not overwritten", name)
		}
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// table writes rows in columns to the output of the command.
func (e *pkiEnv) table(rows func(row func(cells ...string))) error {
	if e.outErr != nil {
		return e.outErr
	}
	var buffer bytes.Buffer
	writer := tabwriter.NewWriter(&buffer, 0, 4, 2, ' ', 0)
	rows(func(cells ...string) {
		// a write to the buffer does not fail
		_, _ = writer.Write([]byte(strings.Join(cells, "\t") + "\n"))
	})
	if err := writer.Flush(); err != nil {
		return err
	}
	e.printf("%s", buffer.String())
	return nil
}

// count returns the number with the noun, in the plural unless the number is 1.
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// countVerb is count with the verb that follows the noun.
func countVerb(n int, noun, singular, plural string) string {
	if n == 1 {
		return count(n, noun) + " " + singular
	}
	return count(n, noun) + " " + plural
}

func init() {
	rootCmd.AddCommand(newPKICmd(openPKIEnv))
}
