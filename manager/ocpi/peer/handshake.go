// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

// AnswerError is an answer of a peer that is not a success: not 2xx, or without the
// status code 1000. It holds the statuses only: the message of the peer is not kept.
type AnswerError struct {
	HTTPStatus int
	StatusCode int // the OCPI status code of the answer; 0 when it has no envelope
}

func (e *AnswerError) Error() string {
	if e.StatusCode == 0 {
		return fmt.Sprintf("the peer answered HTTP %d without an OCPI answer", e.HTTPStatus)
	}
	return fmt.Sprintf("the peer answered HTTP %d with the OCPI status code %d", e.HTTPStatus, e.StatusCode)
}

// FetchVersions reads the versions list of a peer.
func (c *Client) FetchVersions(ctx context.Context, url, token string) ([]v221.Version, error) {
	var versions []v221.Version
	return versions, c.call(ctx, v221.ModuleVersions, http.MethodGet, url, token, nil, &versions)
}

// SelectVersion returns the version want of the list.
func SelectVersion(versions []v221.Version, want string) (v221.Version, bool) {
	for _, v := range versions {
		if v.Version == want {
			return v, true
		}
	}
	return v221.Version{}, false
}

// FetchVersionDetails reads the endpoints of a version of a peer.
func (c *Client) FetchVersionDetails(ctx context.Context, url, token string) (*v221.VersionDetail, error) {
	detail := new(v221.VersionDetail)
	return detail, c.call(ctx, v221.ModuleVersions, http.MethodGet, url, token, nil, detail)
}

// PostCredentials registers with a peer: token is its token A, creds ours.
func (c *Client) PostCredentials(ctx context.Context, url, token string, creds v221.Credentials) (*v221.Credentials, error) {
	answer := new(v221.Credentials)
	return answer, c.call(ctx, v221.ModuleCredentials, http.MethodPost, url, token, creds, answer)
}

// PutCredentials gives a peer new credentials of ours.
func (c *Client) PutCredentials(ctx context.Context, url, token string, creds v221.Credentials) (*v221.Credentials, error) {
	answer := new(v221.Credentials)
	return answer, c.call(ctx, v221.ModuleCredentials, http.MethodPut, url, token, creds, answer)
}

// DeleteCredentials ends the registration with a peer.
func (c *Client) DeleteCredentials(ctx context.Context, url, token string) error {
	return c.call(ctx, v221.ModuleCredentials, http.MethodDelete, url, token, nil, nil)
}

// call sends a request of the registration and decodes the data of its answer into data
// (nil: none). Any 2xx with the status code 1000 is a success, not only the status that
// the method suggests (e.g. 201).
func (c *Client) call(ctx context.Context, module v221.ModuleID, method, url, token string, body, data any) error {
	if token == "" {
		return fmt.Errorf("%s %s: no token", method, module)
	}
	resp, err := c.Do(ctx, Request{Module: module, Method: method, URL: url, Token: token, Body: body})
	if err != nil {
		return err
	}
	if resp.HTTPStatus < 200 || resp.HTTPStatus > 299 || resp.Envelope == nil || resp.Envelope.StatusCode != v221.StatusSuccess {
		answer := &AnswerError{HTTPStatus: resp.HTTPStatus}
		if resp.Envelope != nil {
			answer.StatusCode = resp.Envelope.StatusCode
		}
		return answer
	}
	if data != nil {
		if err := json.Unmarshal(resp.Envelope.Data, data); err != nil {
			return fmt.Errorf("the data of the answer of the peer cannot be read: %w", err)
		}
	}
	return nil
}
