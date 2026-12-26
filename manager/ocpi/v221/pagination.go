// SPDX-License-Identifier: Apache-2.0

package v221

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// PageRequest is what a paginated GET asks for.
type PageRequest struct {
	DateFrom, DateTo *time.Time
	Offset, Limit    int
}

// ParsePageRequest reads date_from, date_to, offset and limit. The limit is defaultLimit
// when it is missing or 0, and maxLimit at most. An error (answered with 2001) for a value
// that cannot be read and for a negative offset or limit.
func ParsePageRequest(r *http.Request, defaultLimit, maxLimit int) (PageRequest, error) {
	query := r.URL.Query()
	req := PageRequest{Limit: defaultLimit}
	for _, date := range []struct {
		name string
		into **time.Time
	}{{"date_from", &req.DateFrom}, {"date_to", &req.DateTo}} {
		if text := query.Get(date.name); text != "" {
			t, err := ParseDateTime(text)
			if err != nil {
				return PageRequest{}, fmt.Errorf("%s: %w", date.name, err)
			}
			*date.into = &t
		}
	}
	for _, number := range []struct {
		name string
		into *int
	}{{"offset", &req.Offset}, {"limit", &req.Limit}} {
		text := query.Get(number.name)
		if text == "" {
			continue
		}
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 {
			return PageRequest{}, fmt.Errorf("%s must be a number of zero or more: %q", number.name, text)
		}
		*number.into = n
	}
	if req.Limit == 0 {
		// a limit of 0 would make a next page that is the same page
		req.Limit = defaultLimit
	}
	req.Limit = min(req.Limit, maxLimit)
	return req, nil
}

// WritePageHeaders sets X-Total-Count and X-Limit and, when offset+returned < total, a
// Link to the next page: self with offset+limit, the other parameters of self kept. self
// is the absolute URL of the request.
func WritePageHeaders(w http.ResponseWriter, self *url.URL, req PageRequest, total int64, returned int) {
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	w.Header().Set("X-Limit", strconv.Itoa(req.Limit))
	if int64(req.Offset+returned) >= total {
		return
	}
	next := *self
	query := next.Query()
	query.Set("offset", strconv.Itoa(req.Offset+req.Limit))
	query.Set("limit", strconv.Itoa(req.Limit))
	next.RawQuery = query.Encode()
	w.Header().Set("Link", "<"+next.String()+`>; rel="next"`)
}
