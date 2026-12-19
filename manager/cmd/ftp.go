// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"crypto/tls"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/files/ftp"
	"github.com/thoughtworks/maeve-csms/manager/server"
)

// ftpConfigFile is the config file of the manager that the ftp command reads.
var ftpConfigFile string

// ftpHealthStopTimeout bounds the wait for the health listener to stop.
const ftpHealthStopTimeout = 5 * time.Second

var ftpCmd = &cobra.Command{
	Use:   "ftp",
	Short: "Start the FTP ingress of the file service",
	Long: `Starts the FTP and FTPS server through which the charge stations that cannot use
HTTPS upload their diagnostics and logs and download firmware, with the one-time
credentials that the manager puts into their FTP URLs.

It reads the config file of the manager ([files] and [files.ftp]) and works on its
PostgreSQL storage and its object store; it starts nothing else of the manager and
never runs database migrations. Run one instance per public address: a passive data
connection must reach the process that holds its control connection.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runFTP(ftpConfigFile)
	},
}

func init() {
	rootCmd.AddCommand(ftpCmd)
	ftpCmd.Flags().StringVarP(&ftpConfigFile, "config-file", "c", "/config/config.toml",
		"The config file of the manager")
}

// runFTP runs the FTP ingress until SIGTERM or until a listener fails.
func runFTP(configFile string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.DefaultConfig
	if configFile != "" {
		if err := cfg.LoadFromFile(configFile); err != nil {
			return err
		}
	}
	settings, err := config.ConfigureFTP(ctx, &cfg)
	if err != nil {
		return err
	}
	defer settings.Close()

	// the files of the certificate are read before anything listens: a pair that cannot
	// be used stops the ingress here
	var tlsConfig *tls.Config
	if settings.TLSCertFile != "" {
		tlsConfig, err = server.NewReloadingTLSConfig(settings.TLSCertFile, settings.TLSKeyFile,
			"the FTP ingress", "files.ftp.tls_cert_file and files.ftp.tls_key_file")
		if err != nil {
			return err
		}
	}

	// the login to Vault is kept alive, and a file service that waits for a secret of
	// Vault is tried again until it is made: new connections are answered with 421
	// meanwhile
	if settings.Vault != nil {
		go settings.Vault.Run(ctx)
	}
	go settings.Files.Run(ctx)

	ingress := &ftp.Server{Files: settings.Files, Config: settings.Server, TLS: tlsConfig}
	if err := ingress.Listen(); err != nil {
		return err
	}
	errCh := make(chan error, 1)
	var health *server.Server
	if settings.HealthAddr != "" {
		health = server.New("ftp-health", settings.HealthAddr, nil, ingress.HealthHandler())
		health.Start(errCh)
	}
	serveCtx, stopServing := context.WithCancel(ctx)
	defer stopServing()
	served := make(chan error, 1)
	go func() { served <- ingress.Serve(serveCtx) }()

	// as in serve: a second signal ends the process at once
	signals, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	select {
	case err = <-errCh:
	case err = <-served:
		served <- err
	case <-signals.Done():
		slog.Info("stop signal received, shutting down")
	}
	stopSignals()

	// no new connection; the transfers that run get their grace
	stopServing()
	if serveErr := <-served; err == nil {
		err = serveErr
	}
	if health != nil {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), ftpHealthStopTimeout)
		defer cancelStop()
		if stopErr := health.Stop(stopCtx); stopErr != nil {
			slog.Warn("stopping the health listener of the FTP ingress", "err", stopErr)
		}
	}
	return err
}
