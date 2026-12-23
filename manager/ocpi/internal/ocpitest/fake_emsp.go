// SPDX-License-Identifier: Apache-2.0

// Package ocpitest has test helpers of the OCPI packages: a fake eMSP that the manager
// registers with and pushes to, and that registers with the manager. Only tests import it.
package ocpitest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

// Prefix is the path of the OCPI API of the fake eMSP.
const Prefix = "/ocpi"

// Scripted is an answer that the fake gives instead of its own.
type Scripted struct {
	HTTPStatus    int           // 0 is 200
	StatusCode    int           // 0 is 1000
	StatusMessage string        //
	Data          any           // the data of the answer
	Delay         time.Duration // waits before it answers (or until the request is cancelled)
	Times         int           // how many requests it answers; 0 is all of them
	Header        http.Header   // headers of the answer, e.g. Location
}

// Request is a request that the fake received.
type Request struct {
	Method string
	Path   string // below Prefix, e.g. /2.2.1/locations/NL/EMS/LOC1
	Query  string
	Header http.Header
	Token  string // the decoded token of the Authorization header
	Body   []byte
}

// FakeEMSP is an eMSP of OCPI 2.2.1: versions, version details, the credentials module
// in both directions, and receivers (and senders) of the functional modules that record
// what they get and answer 1000. A request needs "Authorization: Token base64(token)"
// with a token it issued or got (401 otherwise); a functional module also needs all four
// routing headers, and hubclientinfo none of them (400 with 2001 otherwise).
//
// The tokens: IssueTokenA is the token that the manager registers with; the token in the
// credentials of the fake (its token B when it registers, its token C when the manager
// registers) is the one the manager calls it with from then on. OurToken is the token
// that the manager gave it.
type FakeEMSP struct {
	Server *httptest.Server

	mu sync.Mutex
	// Base is the URL that the fake gives in its versions, endpoints and credentials;
	// the URL of Server unless set (e.g. a host behind a proxy).
	Base string
	// Versions are its versions; nil is 2.2.1 alone.
	Versions []v221.Version
	// Endpoints are its 2.2.1 endpoints; nil is DefaultEndpoints.
	Endpoints []v221.Endpoint
	// Roles are the roles of its credentials; nil is one EMSP role NL*EMS.
	Roles []v221.CredentialsRole
	// AnswerURL is the versions URL of its answer to a POST or PUT; "" is its own.
	AnswerURL string
	// CheckOurVersions, when set, reads the versions of the manager with the token of a
	// POST or PUT before it answers, as some eMSPs do, and refuses (3001) when it cannot.
	CheckOurVersions *http.Client

	accepted map[string]bool
	ours     *v221.Credentials
	deleted  bool
	scripts  map[string][]*Scripted
	requests []Request
}

// NewFakeEMSP starts the fake; it stops with Close.
func NewFakeEMSP() *FakeEMSP {
	f := &FakeEMSP{accepted: map[string]bool{}, scripts: map[string][]*Scripted{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the server.
func (f *FakeEMSP) Close() { f.Server.Close() }

func (f *FakeEMSP) base() string {
	if f.Base != "" {
		return f.Base
	}
	return f.Server.URL
}

// VersionsURL is the URL of its versions.
func (f *FakeEMSP) VersionsURL() string { return f.base() + Prefix + "/versions" }

// VersionURL is the URL of its 2.2.1 version details.
func (f *FakeEMSP) VersionURL() string { return f.base() + Prefix + "/" + v221.Version221 }

// ModuleURL is the URL of a module of its 2.2.1.
func (f *FakeEMSP) ModuleURL(m v221.ModuleID) string { return f.VersionURL() + "/" + string(m) }

// DefaultEndpoints are the endpoints of an eMSP that a CPO talks to.
func (f *FakeEMSP) DefaultEndpoints() []v221.Endpoint {
	ep := func(m v221.ModuleID, r v221.InterfaceRole) v221.Endpoint {
		return v221.Endpoint{Identifier: m, Role: r, Url: f.ModuleURL(m)}
	}
	return []v221.Endpoint{
		ep(v221.ModuleCredentials, v221.InterfaceRoleSender), ep(v221.ModuleCredentials, v221.InterfaceRoleReceiver),
		ep(v221.ModuleLocations, v221.InterfaceRoleReceiver), ep(v221.ModuleSessions, v221.InterfaceRoleReceiver),
		ep(v221.ModuleCdrs, v221.InterfaceRoleReceiver), ep(v221.ModuleTariffs, v221.InterfaceRoleReceiver),
		ep(v221.ModuleTokens, v221.InterfaceRoleSender), ep(v221.ModuleCommands, v221.InterfaceRoleSender),
	}
}

// Credentials are the credentials of the fake with the token.
func (f *FakeEMSP) Credentials(token string) v221.Credentials {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.credentialsLocked(token)
}

func (f *FakeEMSP) credentialsLocked(token string) v221.Credentials {
	roles := f.Roles
	if roles == nil {
		roles = []v221.CredentialsRole{{
			Role: v221.RoleEMSP, CountryCode: "NL", PartyId: "EMS",
			BusinessDetails: v221.BusinessDetails{Name: "Fake eMSP", Website: "https://emsp.example.com"},
		}}
	}
	return v221.Credentials{Token: token, Url: f.VersionsURL(), Roles: roles}
}

// IssueTokenA makes a token that the fake accepts, for the manager to register with.
func (f *FakeEMSP) IssueTokenA() string { return f.issue() }

// Accept makes the fake accept the token, e.g. that of a recorded request body.
func (f *FakeEMSP) Accept(token string) {
	f.mu.Lock()
	f.accepted[token] = true
	f.mu.Unlock()
}

func (f *FakeEMSP) issue() string {
	token := newToken()
	f.mu.Lock()
	f.accepted[token] = true
	f.mu.Unlock()
	return token
}

// Accepts reports whether the fake accepts the token.
func (f *FakeEMSP) Accepts(token string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accepted[token]
}

// OurToken is the token that the manager gave the fake last ("" before).
func (f *FakeEMSP) OurToken() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ours == nil {
		return ""
	}
	return f.ours.Token
}

// Ours are the credentials that the manager gave the fake last (nil before).
func (f *FakeEMSP) Ours() *v221.Credentials {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ours == nil {
		return nil
	}
	c := *f.ours
	return &c
}

// Deleted reports whether the manager deleted its credentials at the fake.
func (f *FakeEMSP) Deleted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleted
}

// Script makes the fake answer the requests of method (or any, "") to path (below Prefix,
// e.g. "/versions" or "/2.2.1/credentials") with s, in turn with the earlier scripts of
// the route.
func (f *FakeEMSP) Script(method, path string, s Scripted) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := method + " " + path
	f.scripts[key] = append(f.scripts[key], &s)
}

// Requests are the requests that the fake received, in their order.
func (f *FakeEMSP) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Request(nil), f.requests...)
}

// RequestsTo are the requests of the method to the path (below Prefix).
func (f *FakeEMSP) RequestsTo(method, path string) []Request {
	var out []Request
	for _, r := range f.Requests() {
		if r.Method == method && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (f *FakeEMSP) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path := strings.TrimPrefix(r.URL.Path, Prefix)
	token := tokenOf(r.Header.Get("Authorization"))
	f.mu.Lock()
	f.requests = append(f.requests, Request{Method: r.Method, Path: path, Query: r.URL.RawQuery, Header: r.Header.Clone(), Token: token, Body: body})
	known := token != "" && f.accepted[token]
	script := f.scriptLocked(r.Method, path)
	f.mu.Unlock()

	if !strings.HasPrefix(r.URL.Path, Prefix+"/") {
		http.NotFound(w, r)
		return
	}
	if !known {
		writeEnvelope(w, http.StatusUnauthorized, v221.Response{StatusCode: v221.StatusClientError, StatusMessage: "Unauthorized"})
		return
	}
	if script != nil {
		select {
		case <-time.After(script.Delay):
		case <-r.Context().Done():
			return
		}
		code := script.StatusCode
		if code == 0 {
			code = v221.StatusSuccess
		}
		status := script.HTTPStatus
		if status == 0 {
			status = http.StatusOK
		}
		for name, values := range script.Header {
			w.Header()[name] = values
		}
		writeEnvelope(w, status, v221.Response{Data: script.Data, StatusCode: code, StatusMessage: script.StatusMessage})
		return
	}

	switch {
	case path == "/versions" && r.Method == http.MethodGet:
		versions := f.Versions
		if versions == nil {
			versions = []v221.Version{{Version: v221.Version221, Url: f.VersionURL()}}
		}
		writeData(w, versions)
	case path == "/"+v221.Version221 && r.Method == http.MethodGet:
		endpoints := f.Endpoints
		if endpoints == nil {
			endpoints = f.DefaultEndpoints()
		}
		writeData(w, v221.VersionDetail{Version: v221.Version221, Endpoints: endpoints})
	case path == "/"+v221.Version221+"/"+string(v221.ModuleCredentials):
		f.credentials(w, r, token, body)
	default:
		routed := !strings.HasPrefix(path, "/"+v221.Version221+"/"+string(v221.ModuleHubClientInfo))
		for _, h := range []string{"OCPI-from-country-code", "OCPI-from-party-id", "OCPI-to-country-code", "OCPI-to-party-id"} {
			if (r.Header.Get(h) != "") != routed {
				writeEnvelope(w, http.StatusBadRequest, v221.Response{StatusCode: v221.StatusInvalidParameters, StatusMessage: "missing or unexpected " + h})
				return
			}
		}
		writeData(w, nil)
	}
}

// scriptLocked takes the next script of the request, if any.
func (f *FakeEMSP) scriptLocked(method, path string) *Scripted {
	for _, key := range []string{method + " " + path, " " + path} {
		if len(f.scripts[key]) == 0 {
			continue
		}
		s := f.scripts[key][0]
		if s.Times > 0 {
			if s.Times--; s.Times == 0 {
				f.scripts[key] = f.scripts[key][1:]
			}
		}
		return s
	}
	return nil
}

// credentials is the credentials module of the fake: POST (with token A) and PUT (with
// its current token) take the credentials of the manager and answer with a new token of
// the fake, which replaces the one of the request; DELETE forgets the token.
func (f *FakeEMSP) credentials(w http.ResponseWriter, r *http.Request, token string, body []byte) {
	switch r.Method {
	case http.MethodGet:
		writeData(w, f.Credentials(token))
	case http.MethodPost, http.MethodPut:
		var ours v221.Credentials
		if err := json.Unmarshal(body, &ours); err != nil || ours.Token == "" || ours.Url == "" {
			writeEnvelope(w, http.StatusBadRequest, v221.Response{StatusCode: v221.StatusInvalidParameters, StatusMessage: "invalid credentials"})
			return
		}
		if f.CheckOurVersions != nil {
			if answer, err := Call(r.Context(), f.CheckOurVersions, http.MethodGet, ours.Url, ours.Token, nil); err != nil || answer.StatusCode != v221.StatusSuccess {
				writeEnvelope(w, http.StatusOK, v221.Response{StatusCode: v221.StatusUnableToUseClient, StatusMessage: "the versions cannot be read"})
				return
			}
		}
		next := newToken()
		f.mu.Lock()
		delete(f.accepted, token)
		f.accepted[next] = true
		f.ours, f.deleted = &ours, false
		answer := f.credentialsLocked(next)
		if f.AnswerURL != "" {
			answer.Url = f.AnswerURL
		}
		f.mu.Unlock()
		writeData(w, answer)
	case http.MethodDelete:
		f.mu.Lock()
		delete(f.accepted, token)
		f.deleted = true
		f.mu.Unlock()
		writeData(w, nil)
	default:
		writeEnvelope(w, http.StatusMethodNotAllowed, v221.Response{StatusCode: v221.StatusClientError, StatusMessage: "method not allowed"})
	}
}

// ----- The fake as the client of the manager -----

// Answer is an answer of the manager.
type Answer struct {
	HTTPStatus    int
	Header        http.Header
	StatusCode    int
	StatusMessage string
	Data          json.RawMessage
}

// Decode decodes the data of the answer.
func (a *Answer) Decode(v any) error { return json.Unmarshal(a.Data, v) }

// Call sends a request with "Authorization: Token base64(token)" (none for "") and body
// as JSON (none for nil), and decodes the OCPI envelope of the answer.
func Call(ctx context.Context, client *http.Client, method, url, token string, body any, headers ...string) (*Answer, error) {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(token)))
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var env v221.RawResponse
	if err := json.Unmarshal(payload, &env); err != nil {
		return nil, fmt.Errorf("HTTP %d without an OCPI envelope: %s", resp.StatusCode, payload)
	}
	return &Answer{HTTPStatus: resp.StatusCode, Header: resp.Header, StatusCode: env.StatusCode, StatusMessage: env.StatusMessage, Data: env.Data}, nil
}

// Register registers the fake with the manager as an eMSP does: the versions of the
// manager with token A, its 2.2.1 endpoints, and POST of the credentials of the fake
// with a new token of the fake. It returns the answer of the POST; on success the token
// of the answer is OurToken. An error when the steps before the POST fail.
func (f *FakeEMSP) Register(ctx context.Context, client *http.Client, versionsURL, tokenA string) (*Answer, error) {
	credentialsURL, err := CredentialsURL(ctx, client, versionsURL, tokenA)
	if err != nil {
		return nil, err
	}
	return f.SendCredentials(ctx, client, http.MethodPost, credentialsURL, tokenA)
}

// SendCredentials sends the credentials of the fake with a new token of the fake (POST or
// PUT) with the token of the manager, and keeps the token of a successful answer as
// OurToken.
func (f *FakeEMSP) SendCredentials(ctx context.Context, client *http.Client, method, credentialsURL, token string) (*Answer, error) {
	mine := f.issue()
	answer, err := Call(ctx, client, method, credentialsURL, token, f.Credentials(mine))
	if err != nil {
		return nil, err
	}
	if answer.StatusCode == v221.StatusSuccess {
		var ours v221.Credentials
		if err := answer.Decode(&ours); err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.ours, f.deleted = &ours, false
		f.mu.Unlock()
	}
	return answer, nil
}

// CredentialsURL reads the versions of the manager and the endpoints of its 2.2.1 with the
// token and returns the URL of its credentials module.
func CredentialsURL(ctx context.Context, client *http.Client, versionsURL, token string) (string, error) {
	answer, err := Call(ctx, client, http.MethodGet, versionsURL, token, nil)
	if err != nil {
		return "", err
	}
	var versions []v221.Version
	if answer.StatusCode != v221.StatusSuccess || answer.Decode(&versions) != nil {
		return "", fmt.Errorf("versions: HTTP %d, status %d", answer.HTTPStatus, answer.StatusCode)
	}
	for _, v := range versions {
		if v.Version != v221.Version221 {
			continue
		}
		answer, err := Call(ctx, client, http.MethodGet, v.Url, token, nil)
		if err != nil {
			return "", err
		}
		var detail v221.VersionDetail
		if answer.StatusCode != v221.StatusSuccess || answer.Decode(&detail) != nil {
			return "", fmt.Errorf("version details: HTTP %d, status %d", answer.HTTPStatus, answer.StatusCode)
		}
		for _, e := range detail.Endpoints {
			if e.Identifier == v221.ModuleCredentials {
				return e.Url, nil
			}
		}
		return "", fmt.Errorf("no credentials endpoint")
	}
	return "", fmt.Errorf("no version 2.2.1")
}

// ClientTo is an HTTP client that sends every request to the server, whatever the host
// of its URL: the manager's URLs name the host of a tenant.
func ClientTo(server *httptest.Server) *http.Client {
	addr := server.Listener.Addr().String()
	transport := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

func writeData(w http.ResponseWriter, data any) {
	writeEnvelope(w, http.StatusOK, v221.Response{Data: data, StatusCode: v221.StatusSuccess})
}

func writeEnvelope(w http.ResponseWriter, status int, body v221.Response) {
	body.Timestamp = v221.DateTime{Time: time.Now().UTC()}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// tokenOf decodes "Token base64(token)"; "" for anything else.
func tokenOf(authorization string) string {
	encoded, found := strings.CutPrefix(authorization, "Token ")
	if !found {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return ""
	}
	return string(decoded)
}

func newToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
