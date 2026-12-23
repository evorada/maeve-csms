// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The OCPI 2.2.1 headers of a request.
const (
	HeaderRequestID       = "X-Request-ID"
	HeaderCorrelationID   = "X-Correlation-ID"
	HeaderFromCountryCode = "OCPI-from-country-code"
	HeaderFromPartyId     = "OCPI-from-party-id"
	HeaderToCountryCode   = "OCPI-to-country-code"
	HeaderToPartyId       = "OCPI-to-party-id"
	headerAuthorization   = "Authorization"
	contentTypeJSON       = "application/json"
)

type correlationKey struct{}

// WithCorrelationID returns a context whose outbound requests carry the correlation id:
// the one of the inbound request that causes them.
func WithCorrelationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, correlationKey{}, id)
}

// CorrelationIDFrom returns the correlation id of the context, "" when it has none.
func CorrelationIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(correlationKey{}).(string)
	return id
}

// ClientConfig configures the outbound client.
type ClientConfig struct {
	// EgressProxyURL is the proxy that every request goes through; "" sends them directly
	// (development only: the configuration refuses it without allow_direct).
	EgressProxyURL string
	// AllowHTTP allows http:// peer URLs (development only).
	AllowHTTP bool
	// Timeout bounds a request with its answer.
	Timeout time.Duration
	// MaxResponseBytes is the largest body of an answer that is read.
	MaxResponseBytes int64
}

// Request is a request to a peer.
type Request struct {
	Connection    *store.OcpiConnection  // the token source unless Token is set
	From          *store.OcpiTenantParty // OCPI-from-*; only for functional modules
	ToCountryCode string                 // OCPI-to-*; "" leaves the header out
	ToPartyId     string
	Module        v221.ModuleID // v221.ModuleVersions for the version information
	Method        string
	URL           string // absolute
	Body          any    // encoded as JSON; nil is no body
	Token         string // set during a handshake; "" is the sealed outbound token of Connection
}

// Response is the answer of a peer, whatever its HTTP status.
type Response struct {
	HTTPStatus int
	Header     http.Header
	Envelope   *v221.RawResponse // nil when the body is not an OCPI envelope
}

// ErrInvalidPeerURL is returned for a URL that the client does not call.
var ErrInvalidPeerURL = errors.New("invalid peer url")

// TransportError is a request that got no answer: the connection, TLS, the proxy or the
// timeout failed.
type TransportError struct{ Err error }

func (e *TransportError) Error() string { return "ocpi peer transport: " + e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// ProtocolError is an answer that cannot be read, e.g. a body larger than allowed.
type ProtocolError struct {
	HTTPStatus int
	Err        error
}

func (e *ProtocolError) Error() string {
	return fmt.Sprintf("ocpi peer answer (HTTP %d): %v", e.HTTPStatus, e.Err)
}
func (e *ProtocolError) Unwrap() error { return e.Err }

// Client sends the requests to the peers.
type Client struct {
	http   *http.Client
	sealer *TokenSealer
	cfg    ClientConfig
}

// NewClient makes the client. sealer opens the outbound tokens of the connections.
func NewClient(cfg ClientConfig, sealer *TokenSealer) (*Client, error) {
	if cfg.Timeout <= 0 || cfg.MaxResponseBytes <= 0 {
		return nil, errors.New("ocpi peer client: the timeout and the largest answer must be positive")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if cfg.EgressProxyURL != "" {
		proxy, err := url.Parse(cfg.EgressProxyURL)
		if err != nil || proxy.Host == "" || (proxy.Scheme != "http" && proxy.Scheme != "https") {
			return nil, errors.New("ocpi peer client: the egress proxy is not an http or https URL with a host")
		}
		transport.Proxy = http.ProxyURL(proxy)
	}
	return &Client{
		http: &http.Client{
			Transport: otelhttp.NewTransport(transport, otelhttp.WithFilter(func(r *http.Request) bool { return r.Context().Value(untraced{}) == nil })),
			Timeout:   cfg.Timeout,
			// a redirect could lead past the policy of the proxy: the answer is returned as it is
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		sealer: sealer,
		cfg:    cfg,
	}, nil
}

// CheckURL returns the URL when the client calls it: absolute, https (http only with
// AllowHTTP), with a host, without credentials and without a fragment.
func (c *Client) CheckURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: it cannot be read", ErrInvalidPeerURL)
	case u.Scheme != "https" && !(c.cfg.AllowHTTP && u.Scheme == "http"):
		return nil, fmt.Errorf("%w: the scheme must be https", ErrInvalidPeerURL)
	case u.Host == "" || u.Opaque != "":
		return nil, fmt.Errorf("%w: it has no host", ErrInvalidPeerURL)
	case u.User != nil:
		return nil, fmt.Errorf("%w: it must not carry credentials", ErrInvalidPeerURL)
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return nil, fmt.Errorf("%w: it must not have a fragment", ErrInvalidPeerURL)
	}
	return u, nil
}

// CheckResponseURL checks a URL that the peer gave for an answer (response_url): one that
// CheckURL takes, with the scheme, the host and the port of the versions URL or of an
// endpoint of the connection. The call carries the token of the connection, which nobody
// else may get.
func (c *Client) CheckResponseURL(conn *store.OcpiConnection, raw string) error {
	u, err := c.CheckURL(raw)
	if err != nil {
		return err
	}
	own := []string{conn.PeerVersionsUrl}
	for _, e := range conn.PeerEndpoints {
		own = append(own, e.Url)
	}
	if !slices.ContainsFunc(own, func(raw string) bool {
		o, err := url.Parse(raw)
		return err == nil && o.Scheme == u.Scheme && strings.EqualFold(o.Hostname(), u.Hostname()) && port(o) == port(u)
	}) {
		return fmt.Errorf("%w: it is not at the host of this connection", ErrInvalidPeerURL)
	}
	return nil
}

func port(u *url.URL) string {
	switch {
	case u.Port() != "":
		return u.Port()
	case u.Scheme == "https":
		return "443"
	}
	return "80"
}

// untraced marks the context of a call without a span: a span has the whole URL.
type untraced struct{}

// Do sends the request and returns the answer whatever its HTTP status: the caller
// classifies it (Classify). The token goes as "Token base64(token)"; the routing headers
// only with a functional module.
func (c *Client) Do(ctx context.Context, req Request) (*Response, error) {
	u, err := c.CheckURL(req.URL)
	if err != nil {
		return nil, err
	}
	token := req.Token
	if token == "" {
		if req.Connection == nil || req.Connection.OutboundToken == nil {
			return nil, errors.New("ocpi peer request: no token")
		}
		if c.sealer == nil {
			return nil, errors.New("ocpi peer request: no sealer for the outbound token")
		}
		if token, err = c.sealer.Open(*req.Connection.OutboundToken); err != nil {
			return nil, fmt.Errorf("ocpi peer request of connection %s: %w", req.Connection.Id, err)
		}
	}
	var body io.Reader
	if req.Body != nil {
		payload, err := json.Marshal(req.Body)
		if err != nil {
			return nil, fmt.Errorf("ocpi peer request: encode the body: %w", err)
		}
		body = bytes.NewReader(payload)
	}
	if req.Module == v221.ModuleCommands || (req.Module == v221.ModuleTokens && req.Method == http.MethodPost) {
		// the response_url of an eMSP can hold a secret, and the URL of a real-time
		// authorization has the uid of the card of a driver
		ctx = context.WithValue(ctx, untraced{}, true)
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("ocpi peer request: %w", err)
	}
	httpReq.Header.Set(headerAuthorization, EncodeAuthorization(token))
	httpReq.Header.Set(HeaderRequestID, uuid.NewString())
	correlationID := CorrelationIDFrom(ctx)
	if correlationID == "" {
		correlationID = uuid.NewString()
	}
	httpReq.Header.Set(HeaderCorrelationID, correlationID)
	httpReq.Header.Set("Accept", contentTypeJSON)
	if body != nil {
		httpReq.Header.Set("Content-Type", contentTypeJSON)
	}
	if req.Module.Functional() {
		if req.From != nil {
			httpReq.Header.Set(HeaderFromCountryCode, req.From.CountryCode)
			httpReq.Header.Set(HeaderFromPartyId, req.From.PartyId)
		}
		if req.ToCountryCode != "" && req.ToPartyId != "" {
			httpReq.Header.Set(HeaderToCountryCode, req.ToCountryCode)
			httpReq.Header.Set(HeaderToPartyId, req.ToPartyId)
		}
	}

	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		// without the URL, which can name a token of a driver
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return nil, &TransportError{Err: err}
	}
	defer func() { _ = httpResp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(httpResp.Body, c.cfg.MaxResponseBytes+1))
	if err != nil {
		return nil, &TransportError{Err: err}
	}
	if int64(len(payload)) > c.cfg.MaxResponseBytes {
		return nil, &ProtocolError{HTTPStatus: httpResp.StatusCode, Err: fmt.Errorf("the body is larger than %d bytes", c.cfg.MaxResponseBytes)}
	}
	return &Response{HTTPStatus: httpResp.StatusCode, Header: httpResp.Header, Envelope: decodeEnvelope(payload)}, nil
}

// decodeEnvelope reads an OCPI envelope: a JSON object with a status code. Nil for
// anything else.
func decodeEnvelope(payload []byte) *v221.RawResponse {
	var probe struct {
		StatusCode *int `json:"status_code"`
	}
	if json.Unmarshal(payload, &probe) != nil || probe.StatusCode == nil {
		return nil
	}
	var envelope v221.RawResponse
	if json.Unmarshal(payload, &envelope) != nil {
		return nil
	}
	return &envelope
}

// Outcome is what an answer means for the caller.
type Outcome int

const (
	// Success is a 2xx answer with the status code 1000 (or another 1xxx).
	Success Outcome = iota
	// Unknown is HTTP 404 or the status code 2003 or 2004: the peer does not know the object.
	Unknown
	// Unauthorized is HTTP 401 or 403: the peer does not take the token.
	Unauthorized
	// ClientError is another 2xxx or 4xx answer, a redirect, or a URL that the client does
	// not call: sending it again does not help.
	ClientError
	// Retryable is no answer, an answer that cannot be read, HTTP 5xx, a 3xxx or 4xxx
	// status code, or a 2xx answer without an envelope.
	Retryable
)

func (o Outcome) String() string {
	return [...]string{"success", "unknown", "unauthorized", "client_error", "retryable"}[o]
}

// Classify says what the answer of Do (or its error) means.
func Classify(resp *Response, err error) Outcome {
	switch {
	case errors.Is(err, ErrInvalidPeerURL):
		return ClientError
	case err != nil || resp == nil:
		return Retryable
	case resp.HTTPStatus == http.StatusUnauthorized || resp.HTTPStatus == http.StatusForbidden:
		return Unauthorized
	case resp.Envelope != nil && resp.Envelope.StatusCode >= 4000 && resp.Envelope.StatusCode < 5000:
		// also with HTTP 404: the hub does not reach the party, which says nothing of the object
		return Retryable
	case resp.HTTPStatus == http.StatusNotFound:
		return Unknown
	case resp.HTTPStatus >= 500:
		return Retryable
	case resp.HTTPStatus >= 300 && resp.HTTPStatus < 400:
		return ClientError
	case resp.Envelope == nil:
		if resp.HTTPStatus >= 400 {
			return ClientError
		}
		return Retryable
	}
	code := resp.Envelope.StatusCode
	switch {
	case code == v221.StatusUnknownLocation || code == v221.StatusUnknownToken:
		return Unknown
	case code >= 3000 && code < 5000:
		return Retryable
	case resp.HTTPStatus >= 400 || code >= 2000:
		return ClientError
	case code >= 1000:
		return Success
	}
	return ClientError
}

// Failure says why a call failed (the answer of Do, or its error), in words that hold no
// token of the connection.
func Failure(resp *Response, err error) string {
	switch {
	case err != nil:
		return err.Error()
	case resp.Envelope != nil:
		return fmt.Sprintf("the peer answered HTTP %d with the OCPI status %d: %s", resp.HTTPStatus, resp.Envelope.StatusCode, resp.Envelope.StatusMessage)
	default:
		return fmt.Sprintf("the peer answered HTTP %d (%s) without an OCPI answer", resp.HTTPStatus, http.StatusText(resp.HTTPStatus))
	}
}
