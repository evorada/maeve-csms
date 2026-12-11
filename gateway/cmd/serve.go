// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/subnova/slog-exporter/slogtrace"
	"github.com/thoughtworks/maeve-csms/gateway/registry"
	"github.com/thoughtworks/maeve-csms/gateway/server"
	"github.com/thoughtworks/maeve-csms/gateway/transport"
	"github.com/thoughtworks/maeve-csms/gateway/transport/mqtt"
	natstransport "github.com/thoughtworks/maeve-csms/gateway/transport/nats"
	"go.opentelemetry.io/contrib/detectors/gcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	oteltrace "go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// transportSettings are the flags that choose and configure the transport to the CSMS.
type transportSettings struct {
	kind              string
	mqttAddr          string
	mqttPrefix        string
	natsUrls          []string
	natsCreds         string
	natsTlsCa         string
	natsName          string
	natsSubjectPrefix string
}

// socketSettings are the flags of the keepalive and the connection events of the
// station sockets, and of the shutdown.
type socketSettings struct {
	gatewayId       string
	pingInterval    time.Duration
	pongTimeout     time.Duration
	aliveInterval   time.Duration
	shutdownTimeout time.Duration
}

// validate rejects negative durations, and a ping without a pong timeout.
func (s socketSettings) validate() error {
	for flag, d := range map[string]time.Duration{
		"--ws-ping-interval":    s.pingInterval,
		"--ws-pong-timeout":     s.pongTimeout,
		"--conn-alive-interval": s.aliveInterval,
		"--shutdown-timeout":    s.shutdownTimeout,
	} {
		if d < 0 {
			return fmt.Errorf("%s must not be negative", flag)
		}
	}
	if s.pingInterval > 0 && s.pongTimeout == 0 {
		return fmt.Errorf("--ws-pong-timeout must be positive while --ws-ping-interval is")
	}
	return nil
}

// options are the options of the websocket handler for the settings.
func (s socketSettings) options() []server.WebsocketOpt {
	return []server.WebsocketOpt{
		server.WithGatewayId(s.gatewayId),
		server.WithPing(s.pingInterval, s.pongTimeout),
		server.WithAliveInterval(s.aliveInterval),
	}
}

// trustSettings are the flags that say whose client certificates and whose proxy headers
// the gateway trusts.
type trustSettings struct {
	// tlsTrustCert are the files with the CA certificates of single-tenant mode.
	tlsTrustCert []string
	// trustProxy turns the TLS offload headers on, for the networks of trustedProxyCidrs.
	trustProxy        bool
	trustedProxyCidrs []string
	// trustCacheTTL is how long the trust of an org is kept.
	trustCacheTTL time.Duration
}

// trustedProxies returns the networks of the proxies whose TLS offload headers the
// gateway honours: none without --trust-proxy. With --trust-proxy the networks must be
// named: the headers say that a charge station connected with TLS and which client
// certificate it presented, so they must never be taken from whoever connects.
func (s trustSettings) trustedProxies() ([]netip.Prefix, error) {
	networks := make([]netip.Prefix, 0, len(s.trustedProxyCidrs))
	for _, cidr := range s.trustedProxyCidrs {
		network, err := netip.ParsePrefix(strings.TrimSpace(cidr))
		if err != nil {
			return nil, fmt.Errorf("--trusted-proxy-cidrs: %q is not a network in CIDR notation (e.g. 10.0.0.0/8 or fd00::/8; one address is 10.0.0.5/32): %v", cidr, err)
		}
		networks = append(networks, network.Masked())
	}
	if !s.trustProxy {
		if len(networks) > 0 {
			slog.Warn("--trusted-proxy-cidrs is not used without --trust-proxy: the gateway reads no proxy headers")
		}
		return nil, nil
	}
	if len(networks) == 0 {
		return nil, errors.New("--trust-proxy needs --trusted-proxy-cidrs: the networks of the proxies whose headers " +
			"(X-Forwarded-Proto, X-Forwarded-For, X-Client-Cert*) are honoured, e.g. --trusted-proxy-cidrs 10.0.0.0/8; " +
			"without them every client could claim a TLS connection and a client certificate")
	}
	for _, network := range networks {
		if network.Bits() == 0 {
			slog.Warn("--trusted-proxy-cidrs names every address: whoever reaches the gateway can claim a TLS connection and a client certificate",
				"network", network.String())
		}
	}
	return networks, nil
}

// fallbackTrustRoots reads the CA certificates of --tls-trust-cert: what the client
// certificate of a charge station may chain to in single-tenant mode, when its org has no
// trust anchors in the manager. It returns nil when no file is given.
func (s trustSettings) fallbackTrustRoots() (*x509.CertPool, error) {
	if len(s.tlsTrustCert) == 0 {
		return nil, nil
	}
	trustedCerts := x509.NewCertPool()
	for _, tc := range s.tlsTrustCert {
		//#nosec G304 - only files specified by the person running the application will be loaded
		tcb, err := os.ReadFile(tc)
		if err != nil {
			return nil, fmt.Errorf("reading trusted certs from %s: %v", tc, err)
		}
		if ok := trustedCerts.AppendCertsFromPEM(tcb); !ok {
			return nil, fmt.Errorf("processing trusted certs from %s: no certificate found", tc)
		}
	}
	return trustedCerts, nil
}

// managerClientSettings are the flags of the calls to the internal API of the manager.
type managerClientSettings struct {
	// addr is the internal address of the manager: http:// or https://.
	addr string
	// clientCert and clientKey are the files of the client certificate for https://.
	clientCert string
	clientKey  string
	// caCert is the file of the CAs of the certificate of the manager; the CAs of the
	// system when it is empty.
	caCert string
	// requestTimeout bounds a request to the manager.
	requestTimeout time.Duration
}

// httpClient returns the client for the calls to the manager. With an https:// address
// it presents the client certificate, which the manager needs for its internal API, and
// reads the certificate again when the files change. With http:// nothing is encrypted
// or authenticated; that is allowed, with a warning, because the gateway does not know
// whether the manager runs in multi-tenant mode.
func (s managerClientSettings) httpClient() (*http.Client, error) {
	if s.requestTimeout <= 0 {
		return nil, errors.New("--manager-request-timeout must be positive")
	}
	addr, err := url.Parse(s.addr)
	if err != nil || addr.Host == "" {
		return nil, fmt.Errorf("--manager-api-addr %q is not an address such as https://manager:9412", s.addr)
	}

	switch addr.Scheme {
	case "https":
		if s.clientCert == "" || s.clientKey == "" {
			return nil, errors.New("--manager-api-addr is https://, which needs --manager-client-cert and --manager-client-key: " +
				"the manager answers its internal API only to the client certificate of the gateway")
		}
		clientCert, err := registry.NewKeyPairReloader(s.clientCert, s.clientKey, registry.DefaultCertificateReloadInterval, nil)
		if err != nil {
			return nil, fmt.Errorf("--manager-client-cert and --manager-client-key: %w", err)
		}
		client, err := registry.NewMTLSClient(clientCert, s.caCert, s.requestTimeout)
		if err != nil {
			return nil, fmt.Errorf("--manager-ca-cert: %w", err)
		}
		attrs := []any{"client_cert", s.clientCert, "not_after", clientCert.Leaf().NotAfter.UTC().Format(time.RFC3339)}
		if s.caCert == "" {
			attrs = append(attrs, "manager_ca", "the CAs of the system (no --manager-ca-cert)")
		} else {
			attrs = append(attrs, "manager_ca", s.caCert)
		}
		slog.Info("calling the manager over mutually authenticated TLS", attrs...)
		return client, nil
	case "http":
		if s.clientCert != "" || s.clientKey != "" || s.caCert != "" {
			slog.Warn("--manager-client-cert, --manager-client-key and --manager-ca-cert are not used: --manager-api-addr is http://, " +
				"so the calls to the manager use no TLS and no client certificate; use an https:// address to use them")
		}
		slog.Warn("the calls to the internal API of the manager are not encrypted and not authenticated (--manager-api-addr is http://): " +
			"a manager in multi-tenant mode needs https:// and the client certificate of the gateway")
		return &http.Client{Timeout: s.requestTimeout}, nil
	default:
		return nil, fmt.Errorf("--manager-api-addr %q must start with https:// or http://", s.addr)
	}
}

// routerSettings are the flags of the listener that OCPP routers connect to, to forward
// the connections of charge stations.
type routerSettings struct {
	// addr is the address of the listener; empty when there is none
	addr string
	// caCerts are the files of the CAs of the client certificates of the routers
	caCerts []string
	// clientNames are the identities of the routers: URI SANs, DNS SANs or common names
	clientNames []string
	// assertionKeys is where the keys that sign the station assertions are:
	// file:///… or https://…
	assertionKeys string
	// issuers are the accepted "iss" values of the station assertions
	issuers []string
}

// validate checks the flags: --router-wss-addr needs every other router flag, and the
// names and issuers must be exact. The router flags are not used without
// --router-wss-addr, which a warning says.
func (s routerSettings) validate() error {
	if s.addr == "" {
		if len(s.caCerts) > 0 || len(s.clientNames) > 0 || s.assertionKeys != "" || len(s.issuers) > 0 {
			slog.Warn("the --router-* flags are not used without --router-wss-addr: the gateway has no router listener")
		}
		return nil
	}
	var missing []string
	if len(s.caCerts) == 0 {
		missing = append(missing, "--router-ca-cert")
	}
	if len(s.clientNames) == 0 {
		missing = append(missing, "--router-client-names")
	}
	if s.assertionKeys == "" {
		missing = append(missing, "--router-assertion-keys")
	}
	if len(s.issuers) == 0 {
		missing = append(missing, "--router-issuers")
	}
	if len(missing) > 0 {
		return fmt.Errorf("--router-wss-addr needs %s: a router is admitted only with a client certificate of an allowed identity "+
			"and a station assertion that one of its keys signed", strings.Join(missing, ", "))
	}
	for _, name := range s.clientNames {
		if name == "" || strings.TrimSpace(name) != name {
			return fmt.Errorf("--router-client-names: %q is empty or has spaces around it; the identities are compared exactly", name)
		}
	}
	for _, issuer := range s.issuers {
		if issuer == "" || strings.TrimSpace(issuer) != issuer {
			return fmt.Errorf("--router-issuers: %q is empty or has spaces around it; the issuers are compared exactly", issuer)
		}
	}
	return nil
}

// clientCAs reads the CA certificates of --router-ca-cert.
func (s routerSettings) clientCAs() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	for _, file := range s.caCerts {
		//#nosec G304 - only files specified by the person running the application will be loaded
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("--router-ca-cert: reading %s: %v", file, err)
		}
		if ok := pool.AppendCertsFromPEM(data); !ok {
			return nil, fmt.Errorf("--router-ca-cert: %s has no PEM certificate", file)
		}
	}
	return pool, nil
}

// listener returns the TLS configuration and the assertion verifier of the router
// listener. serverCert is the certificate of the wss listener (nil when there is none,
// which is an error: the router listener speaks TLS with the same certificate). With an
// https:// key set URL the keys are fetched now; a fetch that fails only logs a warning.
func (s routerSettings) listener(ctx context.Context, serverCert *tls.Certificate) (*tls.Config, *server.AssertionVerifier, error) {
	if serverCert == nil {
		return nil, nil, errors.New("--router-wss-addr needs --tls-server-cert and --tls-server-key: the router listener uses the certificate of the wss listener")
	}
	clientCAs, err := s.clientCAs()
	if err != nil {
		return nil, nil, err
	}
	keys, err := server.OpenAssertionKeys(ctx, s.assertionKeys)
	if err != nil {
		return nil, nil, fmt.Errorf("--router-assertion-keys: %w", err)
	}
	verifier, err := server.NewAssertionVerifier(server.AssertionVerifierConfig{
		Keys:     keys,
		Issuers:  s.issuers,
		Audience: server.RouterAudience,
	})
	if err != nil {
		return nil, nil, err
	}
	slog.Info("the router listener admits routers with a client certificate and a station assertion",
		"addr", s.addr, "client_names", s.clientNames, "issuers", s.issuers, "assertion_keys", s.assertionKeys)
	return server.RouterTLSConfig(clientCAs, *serverCert), verifier, nil
}

// loadServerCertificate reads the certificate and the key of the TLS listeners.
func loadServerCertificate(certFile, keyFile string) (*tls.Certificate, error) {
	if certFile == "" {
		return nil, errors.New("no tls server cert specified (--tls-server-cert)")
	}
	if keyFile == "" {
		return nil, errors.New("no tls server key specified (--tls-server-key)")
	}
	//#nosec G304 - only files specified by the person running the application will be loaded
	cb, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("reading tls cert from %s: %v", certFile, err)
	}
	//#nosec G304 - only files specified by the person running the application will be loaded
	kb, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("reading tls key from %s: %v", keyFile, err)
	}
	tlsCert, err := tls.X509KeyPair(cb, kb)
	if err != nil {
		return nil, fmt.Errorf("processing tls key pair: %v", err)
	}
	return &tlsCert, nil
}

// shutdownAll returns a function that runs every shutdown function at the same time, with
// the same deadline, and returns their errors.
func shutdownAll(shutdowns ...func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		errs := make([]error, len(shutdowns))
		var wg sync.WaitGroup
		for i, shutdown := range shutdowns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = shutdown(ctx)
			}()
		}
		wg.Wait()
		return errors.Join(errs...)
	}
}

var (
	transportFlags           transportSettings
	socketFlags              socketSettings
	wsAddr                   string
	wssAddr                  string
	statusAddr               string
	tlsServerCert            string
	tlsServerKey             string
	trustFlags               trustSettings
	orgNames                 []string
	managerFlags             managerClientSettings
	routerFlags              routerSettings
	registryCacheTTL         time.Duration
	registryNegativeCacheTTL time.Duration
	otelCollectorAddr        string
	logFormat                string
)

// Initializes an OTLP exporter, and configures the corresponding trace and
// metric providers.
func initProvider(collectorAddr string) (func(context.Context) error, error) {
	ctx := context.Background()

	var err error
	var res *resource.Resource
	var traceExporter trace.SpanExporter

	if collectorAddr != "" {
		res, err = resource.New(ctx,
			resource.WithDetectors(gcp.NewDetector()),
			resource.WithTelemetrySDK(),
			resource.WithAttributes(
				// the service name used to display traces in backends
				semconv.ServiceName("maeve-csms-gateway"),
			),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create resource: %w", err)
		}

		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		// grpc.DialContext and grpc.WithBlock are deprecated in favour of grpc.NewClient, which
		// does not wait for the connection. They stay (grpc supports them throughout 1.x) so that
		// start-up still waits up to a second for the collector and fails when it is not there.
		//lint:ignore SA1019 see the comment above
		conn, err := grpc.DialContext(ctx, collectorAddr, //nolint:staticcheck
			// Note the use of insecure transport here. TLS is recommended in production.
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			//lint:ignore SA1019 see the comment above
			grpc.WithBlock(), //nolint:staticcheck
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create gRPC connection to collector: %w", err)
		}

		// Set up a trace exporter
		traceExporter, err = otlptracegrpc.New(ctx, otlptracegrpc.WithGRPCConn(conn))
		if err != nil {
			return nil, fmt.Errorf("failed to create trace exporter: %w", err)
		}
	} else {
		res, err = resource.New(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to create resource: %w", err)
		}

		traceExporter, err = slogtrace.New()
		if err != nil {
			return nil, err
		}
	}

	// Register the trace exporter with a TracerProvider, using a batch
	// span processor to aggregate spans before export.
	bsp := trace.NewBatchSpanProcessor(traceExporter)
	tracerProvider := trace.NewTracerProvider(
		trace.WithSampler(trace.AlwaysSample()),
		trace.WithResource(res),
		trace.WithSpanProcessor(bsp),
	)
	otel.SetTracerProvider(tracerProvider)

	// set global propagator to tracecontext (the default is no-op).
	otel.SetTextMapPropagator(propagation.TraceContext{})

	// Shutdown will flush any remaining spans and shut down the exporter.
	return tracerProvider.Shutdown, nil
}

// newTransport builds the transport that the settings choose: "nats" (one shared
// connection) or "mqtt" (one broker connection per station socket).
func newTransport(settings transportSettings, tracer oteltrace.Tracer) (transport.Transport, error) {
	switch settings.kind {
	case "nats":
		if err := natstransport.ValidatePrefix(settings.natsSubjectPrefix); err != nil {
			return nil, err
		}
		conn, err := natstransport.Connect(settings.natsUrls, settings.natsName, settings.natsCreds, settings.natsTlsCa)
		if err != nil {
			return nil, err
		}
		return natstransport.New(conn,
			natstransport.WithSubjectPrefix(settings.natsSubjectPrefix),
			natstransport.WithTracer(tracer)), nil
	case "mqtt":
		brokerUrl, err := url.Parse(settings.mqttAddr)
		if err != nil {
			return nil, fmt.Errorf("parsing mqtt broker url: %v", err)
		}
		return mqtt.New(
			mqtt.WithBrokerURLs(brokerUrl),
			mqtt.WithTopicPrefix(settings.mqttPrefix),
			mqtt.WithTracer(tracer)), nil
	default:
		return nil, fmt.Errorf("unknown transport %q: must be nats or mqtt", settings.kind)
	}
}

// serveUntilDone waits until a server fails or ctx is done (SIGINT or SIGTERM). Then it
// stops accepting connections, closes the station sockets and waits for their
// disconnected events, all within shutdownTimeout. The caller closes the transport
// afterwards.
func serveUntilDone(ctx context.Context, errCh <-chan error, shutdownSockets func(context.Context) error, shutdownTimeout time.Duration, wsServers ...*server.Server) error {
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	slog.Info("shutting down: closing the station sockets", "timeout", shutdownTimeout)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	for _, srv := range wsServers {
		if err := srv.Stop(shutdownCtx); err != nil {
			slog.Warn("stopping the websocket server", "error", err)
		}
	}
	if err := shutdownSockets(shutdownCtx); err != nil {
		slog.Warn("closing the station sockets", "error", err)
	}
	return nil
}

// serveCmd represents the serve command
var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the gateway server",
	RunE: func(cmd *cobra.Command, args []string) error {
		if logFormat == "json" {
			slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
		}

		shutdown, err := initProvider(otelCollectorAddr)
		if err != nil {
			return err
		}
		defer func() {
			err := shutdown(context.Background())
			if err != nil {
				slog.Error("shutting down OTLP exporter", "error", err)
			}
		}()

		tracer := otel.Tracer("gateway")

		if registryCacheTTL < 0 || registryNegativeCacheTTL < 0 {
			return fmt.Errorf("the registry cache TTLs must not be negative")
		}
		if trustFlags.trustCacheTTL < 0 {
			return errors.New("--trust-cache-ttl must not be negative")
		}
		if err := socketFlags.validate(); err != nil {
			return err
		}
		trustedProxies, err := trustFlags.trustedProxies()
		if err != nil {
			return err
		}
		fallbackTrustRoots, err := trustFlags.fallbackTrustRoots()
		if err != nil {
			return err
		}
		// every call of the gateway to the manager (the lookups of charge stations,
		// certificates and trust, the onboarding records) goes through this client
		managerClient, err := managerFlags.httpClient()
		if err != nil {
			return err
		}
		if err := routerFlags.validate(); err != nil {
			return err
		}
		// the wss listener and the router listener present the same certificate
		var serverCert *tls.Certificate
		if wssAddr != "" || routerFlags.addr != "" {
			if serverCert, err = loadServerCertificate(tlsServerCert, tlsServerKey); err != nil {
				if wssAddr == "" {
					return fmt.Errorf("--router-wss-addr needs the certificate of the wss listener: %w", err)
				}
				return fmt.Errorf("--wss-addr: %w", err)
			}
		}

		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		var routerTLSConfig *tls.Config
		var routerVerifier *server.AssertionVerifier
		if routerFlags.addr != "" {
			routerTLSConfig, routerVerifier, err = routerFlags.listener(ctx, serverCert)
			if err != nil {
				return err
			}
		}

		csmsTransport, err := newTransport(transportFlags, tracer)
		if err != nil {
			return err
		}
		defer func() {
			err := csmsTransport.Close()
			if err != nil {
				slog.Error("closing the transport", "error", err)
			}
		}()

		deviceRegistry := &registry.CachingRegistry{
			Inner: registry.RemoteRegistry{
				ManagerApiAddr: managerFlags.addr,
				HTTPClient:     managerClient,
			},
			TTL:         registryCacheTTL,
			NegativeTTL: registryNegativeCacheTTL,
			TrustTTL:    trustFlags.trustCacheTTL,
		}
		statusServer := server.New("status", statusAddr, nil, server.NewStatusHandler())
		websocketHandler, shutdownSockets := server.NewWebsocketHandlerWithShutdown(append(socketFlags.options(),
			server.WithTransport(csmsTransport),
			server.WithDeviceRegistry(deviceRegistry),
			server.WithOrgNames(orgNames),
			server.WithFallbackTrustRoots(fallbackTrustRoots),
			server.WithTrustedProxies(trustedProxies),
			server.WithOtelTracer(tracer))...)
		wsServer := server.New("ws", wsAddr, nil, websocketHandler)
		wsServers := []*server.Server{wsServer}

		if wssAddr != "" {
			wsServers = append(wsServers, server.New("wss", wssAddr, server.StationTLSConfig(*serverCert), websocketHandler))
		}

		if routerFlags.addr != "" {
			// a handler of its own: it admits routers, which assert the charge stations, and
			// reads neither the Host header nor the proxy headers
			routerHandler, shutdownRouterSockets := server.NewWebsocketHandlerWithShutdown(append(socketFlags.options(),
				server.WithTransport(csmsTransport),
				server.WithDeviceRegistry(deviceRegistry),
				server.WithOrgNames(orgNames),
				server.WithFallbackTrustRoots(fallbackTrustRoots),
				server.WithRouterMode(routerVerifier, routerFlags.clientNames),
				server.WithOtelTracer(tracer))...)
			wsServers = append(wsServers, server.New("router-wss", routerFlags.addr, routerTLSConfig, routerHandler))
			shutdownSockets = shutdownAll(shutdownSockets, shutdownRouterSockets)
		}

		// room for an error of every server: none of them waits to report one
		errCh := make(chan error, len(wsServers)+1)
		for _, srv := range wsServers {
			srv.Start(errCh)
		}
		statusServer.Start(errCh)

		return serveUntilDone(ctx, errCh, shutdownSockets, socketFlags.shutdownTimeout, wsServers...)
	},
}

func init() {
	rootCmd.AddCommand(serveCmd)

	serveCmd.Flags().StringVar(&transportFlags.kind, "transport", "nats",
		"How the gateway exchanges messages with the CSMS manager, one of [nats, mqtt]; the manager must use the same (its [transport] type)")
	serveCmd.Flags().StringSliceVar(&transportFlags.natsUrls, "nats-url", []string{natstransport.DefaultURL},
		"A comma-separated list of NATS server URLs, e.g. nats://127.0.0.1:4222 (with --transport nats)")
	serveCmd.Flags().StringVar(&transportFlags.natsCreds, "nats-creds", "",
		"A file with the user JWT and nkey seed to authenticate to NATS (with --transport nats)")
	serveCmd.Flags().StringVar(&transportFlags.natsTlsCa, "nats-tls-ca", "",
		"A file with the PEM encoded CA certificates that sign the certificate of the NATS server (with --transport nats)")
	serveCmd.Flags().StringVar(&transportFlags.natsName, "nats-name", natstransport.DefaultConnectionName,
		"The client name of the gateway that NATS monitoring shows (with --transport nats)")
	serveCmd.Flags().StringVar(&transportFlags.natsSubjectPrefix, "nats-subject-prefix", natstransport.DefaultSubjectPrefix,
		"The first token of the NATS subjects; the manager must use the same (its transport.nats.subject_prefix) (with --transport nats)")
	serveCmd.Flags().StringVarP(&transportFlags.mqttAddr, "mqtt-addr", "m", "mqtt://127.0.0.1:1883",
		"The address of the MQTT broker, e.g. mqtt://127.0.0.1:1883 (with --transport mqtt)")
	serveCmd.Flags().StringVar(&transportFlags.mqttPrefix, "mqtt-prefix", "cs",
		"The first level of the MQTT topics; the manager must use the same (its transport.mqtt.prefix) (with --transport mqtt)")
	serveCmd.Flags().StringVarP(&wsAddr, "ws-addr", "a", "127.0.0.1:9310",
		"The address that the insecure websocket server will listen on for connections, e.g. 127.0.0.1:9310")
	serveCmd.Flags().StringVarP(&wssAddr, "wss-addr", "w", "",
		"The address that the secure websocket server will listen on for connections, e.g. 127.0.0.1:9311")
	serveCmd.Flags().StringVarP(&statusAddr, "status-addr", "s", "127.0.0.1:9312",
		"The address that the status server will listen on for connections, e.g. 127.0.0.1:9312")
	serveCmd.Flags().StringVarP(&tlsServerCert, "tls-server-cert", "c", "",
		"A file that contains a PEM encoded certificate to use as the TLS server cert")
	serveCmd.Flags().StringVarP(&tlsServerKey, "tls-server-key", "k", "",
		"A file that contains a PEM encoded private key to use as the TLS server key")
	serveCmd.Flags().StringArrayVarP(&trustFlags.tlsTrustCert, "tls-trust-cert", "t", []string{},
		"A file that contains PEM encoded CA certificates that the client certificate of a charge station may chain to. "+
			"Single-tenant mode only, and only while the org has no trust anchors in the manager: the charge station of a tenant is checked against the trust anchors of its tenant")
	serveCmd.Flags().StringSliceVarP(&orgNames, "org-name", "o", []string{"Thoughtworks"},
		"A comma-separated list of organisation names that are valid in client certificates. "+
			"Deprecated: single-tenant mode only. It is only used for a charge station whose tenant has no list of its own (accepted_cert_org_names of the tenant config)")
	serveCmd.Flags().StringVarP(&managerFlags.addr, "manager-api-addr", "r", "http://127.0.0.1:9412",
		"The internal address of the CSMS manager (its [api] internal_addr, not the public API), e.g. http://127.0.0.1:9412, "+
			"or https://manager:9412 when the manager has [api.internal_tls] (needs --manager-client-cert and --manager-client-key)")
	serveCmd.Flags().StringVar(&managerFlags.clientCert, "manager-client-cert", "",
		"A file with the PEM encoded client certificate that the gateway presents to the manager (with an https:// --manager-api-addr); "+
			"read again when it changes")
	serveCmd.Flags().StringVar(&managerFlags.clientKey, "manager-client-key", "",
		"A file with the PEM encoded private key of --manager-client-cert")
	serveCmd.Flags().StringVar(&managerFlags.caCert, "manager-ca-cert", "",
		"A file with the PEM encoded CA certificates that sign the certificate of the manager (with an https:// --manager-api-addr); "+
			"the CAs of the system when it is not set")
	serveCmd.Flags().DurationVar(&managerFlags.requestTimeout, "manager-request-timeout", 5*time.Second,
		"How long a request to the manager may take")
	serveCmd.Flags().DurationVar(&registryCacheTTL, "registry-cache-ttl", 10*time.Second,
		"How long the auth details of a charge station that the manager returned are kept, 0 to always ask the manager")
	serveCmd.Flags().DurationVar(&registryNegativeCacheTTL, "registry-negative-cache-ttl", 2*time.Second,
		"How long it is kept that the manager does not know a host or a charge station, 0 to always ask the manager")
	serveCmd.Flags().BoolVar(&trustFlags.trustProxy, "trust-proxy", false,
		"Take the TLS status, the client certificate and the address of a charge station from the headers of a proxy that terminates TLS "+
			"(X-Forwarded-Proto, X-Client-Cert*, X-Forwarded-For); needs --trusted-proxy-cidrs")
	serveCmd.Flags().StringSliceVar(&trustFlags.trustedProxyCidrs, "trusted-proxy-cidrs", []string{},
		"A comma-separated list of the networks of the proxies whose headers are honoured with --trust-proxy, e.g. 10.0.0.0/8,fd00::/8; "+
			"the headers of every other client are removed")
	serveCmd.Flags().StringVar(&routerFlags.addr, "router-wss-addr", "",
		"The address of a TLS listener for OCPP routers that forward the connections of charge stations, e.g. 0.0.0.0:9313; "+
			"empty for none. Needs --router-ca-cert, --router-client-names, --router-assertion-keys, --router-issuers, "+
			"--tls-server-cert and --tls-server-key")
	serveCmd.Flags().StringArrayVar(&routerFlags.caCerts, "router-ca-cert", []string{},
		"A file with the PEM encoded CA certificates that the client certificate of a router must chain to (with --router-wss-addr)")
	serveCmd.Flags().StringSliceVar(&routerFlags.clientNames, "router-client-names", []string{},
		"A comma-separated list of the identities of the routers: a URI SAN, a DNS SAN or the common name of the client certificate, "+
			"compared exactly, e.g. spiffe://example.org/ocpp-router (with --router-wss-addr)")
	serveCmd.Flags().StringVar(&routerFlags.assertionKeys, "router-assertion-keys", "",
		"The Ed25519 public keys that sign the station assertions of the routers: file:///path/jwks.json (read at startup) "+
			"or https://…/jwks.json (fetched and kept up to date) (with --router-wss-addr)")
	serveCmd.Flags().StringSliceVar(&routerFlags.issuers, "router-issuers", []string{},
		"A comma-separated list of the accepted issuers (iss) of the station assertions (with --router-wss-addr)")
	serveCmd.Flags().DurationVar(&trustFlags.trustCacheTTL, "trust-cache-ttl", 60*time.Second,
		"How long the trust anchors and the revoked certificates of an org that the manager returned are kept, 0 to always ask the manager; "+
			"a revocation takes effect for new connections within this time")
	serveCmd.Flags().StringVar(&otelCollectorAddr, "otel-collector-addr", "",
		"The address of the open telemetry collector that will receive traces, e.g. localhost:4317")
	serveCmd.Flags().StringVar(&logFormat, "log-format", "text",
		"The format of the logs, one of [text, json]")
	serveCmd.Flags().StringVar(&socketFlags.gatewayId, "gateway-id", server.DefaultGatewayId(),
		"The id of this gateway in the connection events of the station sockets (default: the host name, the pod name on Kubernetes)")
	serveCmd.Flags().DurationVar(&socketFlags.pingInterval, "ws-ping-interval", server.DefaultPingInterval,
		"How often the gateway pings each charge station over its websocket, 0 to send no pings")
	serveCmd.Flags().DurationVar(&socketFlags.pongTimeout, "ws-pong-timeout", server.DefaultPongTimeout,
		"How long the gateway waits for the pong of a charge station before it closes the websocket")
	serveCmd.Flags().DurationVar(&socketFlags.aliveInterval, "conn-alive-interval", server.DefaultAliveInterval,
		"How often the gateway publishes an alive event for each open station websocket, 0 to publish none; must be well below the manager's connectivity.stale_after")
	serveCmd.Flags().DurationVar(&socketFlags.shutdownTimeout, "shutdown-timeout", 10*time.Second,
		"How long the gateway waits on SIGINT or SIGTERM for the station websockets to close and their disconnected events to be published")
}
