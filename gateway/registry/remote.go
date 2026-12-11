// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

const (
	// internalApiPath is where the manager serves the lookups on its internal listener.
	internalApiPath = "/_internal/v1"

	// defaultRequestTimeout is the timeout of a request when no HTTP client is given.
	defaultRequestTimeout = 5 * time.Second

	// maxResponseBytes limits how much of a response of the manager is read.
	maxResponseBytes = 1 << 20

	// maxTrustResponseBytes limits how much of the answer of a trust lookup is read. That
	// answer is complete, without pages: up to about 0.5 MiB of trust anchors, and about
	// 150 bytes for each revoked certificate of the org that has not expired, without a
	// limit. A longer answer is an error, never a trust with a part of the revoked
	// certificates.
	maxTrustResponseBytes = 32 << 20

	// the reasons that the manager gives for a charge station that is not found
	reasonUnknownHost    = "unknown_host"
	reasonUnknownStation = "unknown_station"
)

var defaultHTTPClient = &http.Client{Timeout: defaultRequestTimeout}

// RemoteRegistry looks up charge stations, certificates and the trust of the orgs with the
// internal API of the manager.
type RemoteRegistry struct {
	// ManagerApiAddr is the address of the internal listener of the manager,
	// e.g. http://127.0.0.1:9412, or https://manager:9412 for a manager with internal TLS
	ManagerApiAddr string
	// HTTPClient makes every request: the lookups of charge stations, certificates and
	// trust, and the onboarding records. For a manager with internal TLS it is the client
	// of NewMTLSClient, which presents the client certificate of the gateway. When it is
	// nil a client with a timeout of 5 seconds and without a client certificate is used.
	HTTPClient *http.Client
}

type stationAuthResponse struct {
	OrgId      string `json:"orgId"`
	OrgKey     string `json:"orgKey"`
	StationKey string `json:"stationKey"`
	// SecurityProfile is left out for a station that is not known and may connect for
	// its onboarding.
	SecurityProfile             *int                `json:"securityProfile"`
	Base64SHA256Password        string              `json:"base64SHA256Password"`
	PendingBase64SHA256Password string              `json:"pendingBase64SHA256Password"`
	InvalidUsernameAllowed      bool                `json:"invalidUsernameAllowed"`
	Onboarding                  *onboardingResponse `json:"onboarding"`
	// AcceptedCertOrgNames is nil when the manager has no list of a tenant for the
	// station, which is not the same as an empty list.
	AcceptedCertOrgNames *[]string `json:"acceptedCertOrgNames"`
}

type onboardingResponse struct {
	OpenSP1              bool   `json:"openSp1"`
	Base64SHA256Password string `json:"base64SHA256Password"`
}

type onboardingConnectionRequest struct {
	Transport  string `json:"transport"`
	Credential string `json:"credential"`
}

type statusResponse struct {
	Status string `json:"status"`
	Error  string `json:"error"`
}

type tenantTrustResponse struct {
	OrgId   string                       `json:"orgId"`
	Anchors []trustAnchorResponse        `json:"anchors"`
	Revoked []revokedCertificateResponse `json:"revoked"`
}

type trustAnchorResponse struct {
	Id  string `json:"id"`
	Pem string `json:"pem"`
}

type revokedCertificateResponse struct {
	SerialNumber            string `json:"serialNumber"`
	IssuerFingerprintSHA256 string `json:"issuerFingerprintSha256"`
}

func (r RemoteRegistry) LookupChargeStation(ctx context.Context, host, clientId string) (*ChargeStation, error) {
	query := url.Values{}
	query.Set("host", host)
	query.Set("stationId", clientId)

	status, body, err := r.get(ctx, "/station-auth?"+query.Encode())
	if err != nil {
		return nil, err
	}

	switch status {
	case http.StatusOK:
		return chargeStationFromResponse(clientId, body)
	case http.StatusNotFound:
		reason := errorOfResponse(body)
		if reason != reasonUnknownHost && reason != reasonUnknownStation {
			// not an answer of the internal API: refuse it instead of reporting (and
			// caching) every charge station as unknown
			return nil, fmt.Errorf("looking up charge station: http status %d without a known reason: is %q the internal address of the manager?",
				status, r.ManagerApiAddr)
		}
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("cs.lookup.error", reason))
		return nil, nil
	default:
		if reason := errorOfResponse(body); reason != "" {
			return nil, fmt.Errorf("looking up charge station: http status %d: %s", status, reason)
		}
		return nil, fmt.Errorf("looking up charge station: http status %d", status)
	}
}

// chargeStationFromResponse reads the answer of the manager. It refuses an answer whose
// station key does not belong to the station that was asked for, so that a charge station
// can never be given the identity of another one.
func chargeStationFromResponse(clientId string, body []byte) (*ChargeStation, error) {
	var resp stationAuthResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("unmarshaling data: %w", err)
	}
	// only a station that may connect for its onboarding has no security profile
	if resp.SecurityProfile == nil && resp.Onboarding == nil {
		return nil, errors.New("station auth has no security profile")
	}
	if resp.OrgKey != "" && !validOrgKey(resp.OrgKey) {
		return nil, fmt.Errorf("station auth has the invalid org key %q", resp.OrgKey)
	}
	wantKey := clientId
	if resp.OrgKey != "" {
		wantKey = resp.OrgKey + "." + clientId
	}
	if resp.StationKey != wantKey {
		return nil, fmt.Errorf("station auth has the station key %q, want %q", resp.StationKey, wantKey)
	}

	cs := &ChargeStation{
		ClientId:                    clientId,
		StationKey:                  resp.StationKey,
		OrgId:                       resp.OrgId,
		OrgKey:                      resp.OrgKey,
		Base64SHA256Password:        resp.Base64SHA256Password,
		PendingBase64SHA256Password: resp.PendingBase64SHA256Password,
		InvalidUsernameAllowed:      resp.InvalidUsernameAllowed,
	}
	if resp.SecurityProfile != nil {
		cs.SecurityProfile = SecurityProfile(*resp.SecurityProfile)
	}
	if resp.Onboarding != nil {
		cs.Onboarding = &Onboarding{
			OpenSP1:              resp.Onboarding.OpenSP1,
			Base64SHA256Password: resp.Onboarding.Base64SHA256Password,
		}
	}
	if resp.AcceptedCertOrgNames != nil {
		cs.HasTenantOrgNames = true
		cs.AcceptedCertOrgNames = append([]string{}, *resp.AcceptedCertOrgNames...)
	}
	return cs, nil
}

// validOrgKey reports whether the org key is 4 to 8 characters of a-z and 0-9.
func validOrgKey(orgKey string) bool {
	if len(orgKey) < 4 || len(orgKey) > 8 {
		return false
	}
	for _, c := range []byte(orgKey) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// errorOfResponse returns the error of a response of the manager that is not successful,
// or "" when it has none.
func errorOfResponse(body []byte) string {
	var resp statusResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return ""
	}
	return resp.Error
}

// RecordOnboardingConnection records the connection with PUT /station-onboarding of the
// internal API. A 429 of the manager is ErrPendingLimitReached; any other answer than 200
// is an error.
func (r RemoteRegistry) RecordOnboardingConnection(ctx context.Context, host, clientId, transport, credential string) error {
	query := url.Values{}
	query.Set("host", host)
	query.Set("stationId", clientId)
	body, err := json.Marshal(onboardingConnectionRequest{Transport: transport, Credential: credential})
	if err != nil {
		return fmt.Errorf("recording onboarding connection: %w", err)
	}

	status, respBody, err := r.do(ctx, http.MethodPut, "/station-onboarding?"+query.Encode(), body)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusTooManyRequests:
		return ErrPendingLimitReached
	default:
		if reason := errorOfResponse(respBody); reason != "" {
			return fmt.Errorf("recording onboarding connection: http status %d: %s", status, reason)
		}
		return fmt.Errorf("recording onboarding connection: http status %d", status)
	}
}

type CertificateResponse struct {
	Certificate string `json:"certificate"`
}

func (r RemoteRegistry) LookupCertificate(ctx context.Context, certHash string) (*x509.Certificate, error) {
	certHash = strings.Replace(certHash, "/", "_", -1)
	certHash = strings.Replace(certHash, "+", "-", -1)

	status, body, err := r.get(ctx, "/certificates/"+url.PathEscape(certHash))
	if err != nil {
		return nil, err
	}

	switch status {
	case http.StatusOK:
		var certificateResponse CertificateResponse
		err = json.Unmarshal(body, &certificateResponse)
		if err != nil {
			return nil, fmt.Errorf("unmarshaling data: %w", err)
		}

		block, _ := pem.Decode([]byte(certificateResponse.Certificate))
		if block == nil {
			return nil, fmt.Errorf("no pem data found")
		}
		if block.Type == "CERTIFICATE" {
			return x509.ParseCertificate(block.Bytes)
		} else {
			return nil, fmt.Errorf("no certificate found in PEM data")
		}
	case http.StatusNotFound:
		return nil, nil
	default:
		return nil, fmt.Errorf("looking up certificate: http status %d", status)
	}
}

// LookupTrust reads the trust of the org with GET /tenants/{orgId}/trust of the internal
// API. A manager whose storage engine keeps no trust anchors (501), and a manager from
// before this lookup (404: an org that is not known is answered with empty lists, so a
// 404 only says that the manager has no such route) have no trust per org: nil, nil. Any
// other answer than 200 is an error, and so is an answer that is too long to be read.
func (r RemoteRegistry) LookupTrust(ctx context.Context, orgId string) (*TenantTrust, error) {
	if orgId == "" {
		// a manager that names no org for a station has no trust per org either
		return nil, nil
	}

	status, body, truncated, err := r.doLimited(ctx, http.MethodGet, "/tenants/"+url.PathEscape(orgId)+"/trust", nil, maxTrustResponseBytes)
	if err != nil {
		return nil, err
	}

	switch status {
	case http.StatusOK:
		if truncated {
			return nil, fmt.Errorf("looking up trust of org %s: the answer of the manager is longer than %d bytes and is not read: "+
				"the org has more trust anchors and revoked certificates than the gateway takes in one answer", orgId, maxTrustResponseBytes)
		}
		return tenantTrustFromResponse(orgId, body)
	case http.StatusNotImplemented:
		return nil, nil
	case http.StatusNotFound:
		slog.Warn("the manager has no trust lookup (it is older than the gateway): no org has trust anchors of its own",
			"org", orgId, "managerApiAddr", r.ManagerApiAddr)
		return nil, nil
	default:
		if reason := errorOfResponse(body); reason != "" {
			return nil, fmt.Errorf("looking up trust of org %s: http status %d: %s", orgId, status, reason)
		}
		return nil, fmt.Errorf("looking up trust of org %s: http status %d", orgId, status)
	}
}

// tenantTrustFromResponse reads the answer of the manager. It refuses an answer that is
// not for the org that was asked for, so that an org is never given the trust of another
// one. An anchor that cannot be used is left out and logged: the other anchors of the org
// stay usable, and an org whose anchors are all left out trusts nothing.
func tenantTrustFromResponse(orgId string, body []byte) (*TenantTrust, error) {
	var resp tenantTrustResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("looking up trust of org %s: unmarshaling data: %w", orgId, err)
	}
	if !strings.EqualFold(resp.OrgId, orgId) {
		return nil, fmt.Errorf("looking up trust of org %s: the answer is for the org %q", orgId, resp.OrgId)
	}

	anchors := make([]*x509.Certificate, 0, len(resp.Anchors))
	for _, anchor := range resp.Anchors {
		cert, err := anchorCertificate(anchor.Pem)
		if err != nil {
			slog.Warn("a trust anchor of an org cannot be used and is left out", "org", orgId, "anchor", anchor.Id, "err", err)
			continue
		}
		anchors = append(anchors, cert)
	}
	revoked := make([]RevokedCertificate, 0, len(resp.Revoked))
	for _, cert := range resp.Revoked {
		revoked = append(revoked, RevokedCertificate{
			IssuerFingerprint: cert.IssuerFingerprintSHA256,
			SerialNumber:      cert.SerialNumber,
		})
	}
	return newTenantTrust(orgId, len(resp.Anchors) > 0, anchors, revoked), nil
}

// anchorCertificate reads the certificate of a trust anchor: one PEM block of the type
// CERTIFICATE with a CA certificate. A certificate that is not a CA is refused, because
// the chain verification would let it sign the certificates of charge stations anyway.
func anchorCertificate(pemText string) (*x509.Certificate, error) {
	block, rest := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("no pem data found")
	}
	if block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("pem block of the type %q, want CERTIFICATE", block.Type)
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("more than one pem block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, errors.New("not a CA certificate")
	}
	return cert, nil
}

// get requests a path of the internal API and returns the status code and the body.
func (r RemoteRegistry) get(ctx context.Context, path string) (int, []byte, error) {
	return r.do(ctx, http.MethodGet, path, nil)
}

// do sends a request with a JSON body (none when body is nil) to a path of the internal
// API and returns the status code and the body of the response, of which at most
// maxResponseBytes are read.
func (r RemoteRegistry) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	status, respBody, _, err := r.doLimited(ctx, method, path, body, maxResponseBytes)
	return status, respBody, err
}

// doLimited is do with the number of bytes of the body of the response that are read at
// most; truncated says that the body is longer, and respBody is then its start.
func (r RemoteRegistry) doLimited(ctx context.Context, method, path string, body []byte, limit int64) (status int, respBody []byte, truncated bool, err error) {
	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(r.ManagerApiAddr, "/")+internalApiPath+path, reqBody)
	if err != nil {
		return 0, nil, false, fmt.Errorf("creating http request: %w", err)
	}
	req.Header.Set("accept", "application/json")
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}

	client := r.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, false, fmt.Errorf("making http request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// one byte more than the limit shows that the body is longer
	respBody, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return 0, nil, false, fmt.Errorf("reading http body: %w", err)
	}
	if int64(len(respBody)) > limit {
		return resp.StatusCode, respBody[:limit], true, nil
	}
	return resp.StatusCode, respBody, false, nil
}
