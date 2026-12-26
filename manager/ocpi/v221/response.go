// SPDX-License-Identifier: Apache-2.0

package v221

import (
	"encoding/json"
	"net/http"
	"time"
)

// Response is the envelope of every OCPI answer.
type Response struct {
	Data          any      `json:"data,omitempty"`
	StatusCode    int      `json:"status_code"`
	StatusMessage string   `json:"status_message,omitempty"`
	Timestamp     DateTime `json:"timestamp"`
}

// RawResponse is the envelope of an answer of a peer, with its data still encoded.
type RawResponse struct {
	Data          json.RawMessage `json:"data"`
	StatusCode    int             `json:"status_code"`
	StatusMessage string          `json:"status_message"`
	Timestamp     DateTime        `json:"timestamp"`
}

// WriteData answers 200 with the status code 1000 and the data.
func WriteData(w http.ResponseWriter, now time.Time, data any) {
	write(w, http.StatusOK, Response{Data: data, StatusCode: StatusSuccess, Timestamp: DateTime{now}})
}

// WriteError answers with the status code and the HTTP status that goes with it.
func WriteError(w http.ResponseWriter, now time.Time, code int, msg string) {
	WriteHTTPError(w, now, HTTPStatus(code), code, msg)
}

// WriteHTTPError answers with an HTTP status that the status code alone does not give,
// e.g. 400, 401, 404, 405 or 413.
func WriteHTTPError(w http.ResponseWriter, now time.Time, httpStatus, code int, msg string) {
	write(w, httpStatus, Response{StatusCode: code, StatusMessage: msg, Timestamp: DateTime{now}})
}

func write(w http.ResponseWriter, httpStatus int, body Response) {
	// what counts the answers by their status code (cpo's metrics) is told it
	if recorder, ok := w.(interface{ SetOcpiStatusCode(int) }); ok {
		recorder.SetOcpiStatusCode(body.StatusCode)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		httpStatus = http.StatusInternalServerError
		payload, _ = json.Marshal(Response{StatusCode: StatusServerError, StatusMessage: "the answer cannot be encoded", Timestamp: body.Timestamp})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_, _ = w.Write(payload)
}
