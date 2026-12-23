// SPDX-License-Identifier: Apache-2.0

package v221

import "net/http"

// The status codes of the OCPI response envelope.
const (
	StatusSuccess = 1000

	StatusClientError          = 2000 // generic client error
	StatusInvalidParameters    = 2001 // invalid or missing parameters
	StatusNotEnoughInfo        = 2002 // not enough information, e.g. an authorization request
	StatusUnknownLocation      = 2003 // unknown location
	StatusUnknownToken         = 2004 // unknown token
	StatusServerError          = 3000 // generic server error
	StatusUnableToUseClient    = 3001 // unable to use the client's API
	StatusUnsupportedVersion   = 3002 // unsupported version
	StatusNoMatchingEndpoints  = 3003 // no matching endpoints or expected endpoints missing
	StatusHubError             = 4000 // generic error of a hub
	StatusUnknownReceiver      = 4001 // unknown receiver (OCPI-to-* of a hub)
	StatusHubTimeout           = 4002 // timeout on a forwarded request
	StatusHubConnectionProblem = 4003 // connection problem of a hub
)

// HTTPStatus is the HTTP status that an answer with the OCPI status code has. A request
// with valid JSON to an existing resource must not get an HTTP error (OCPI 2.2.1, status
// codes): the 2xxx codes go with 200, and so do 3001 to 3003, which describe the API of
// the other party. A failure of ours is 500, so that a peer that looks at the HTTP status
// alone sends the request again. WriteHTTPError is for what fails before the OCPI layer: a
// body that is not JSON, a URL of nothing that exists, a token that is not known.
func HTTPStatus(code int) int {
	switch {
	case code >= 1000 && code < 2000:
		return http.StatusOK
	case code >= 2000 && code < 3000:
		return http.StatusOK
	case code == StatusUnableToUseClient || code == StatusUnsupportedVersion || code == StatusNoMatchingEndpoints:
		return http.StatusOK
	case code >= 4000 && code < 5000:
		return http.StatusBadGateway
	}
	return http.StatusInternalServerError
}
