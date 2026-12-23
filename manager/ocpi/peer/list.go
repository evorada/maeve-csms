// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

const (
	// pageLimit is how many objects a page is asked for.
	pageLimit = 100
	// defaultMaxPages ends a list that does not end.
	defaultMaxPages = 10_000
)

// List gets the pages of a paginated list of the peer: req is the request for it, with
// the URL of the module, and since asks for what changed since then (nil: everything).
// each gets the objects one after the other; its error ends the list. A list of more than
// maxPages pages (0 is 10000) is an error, after its pages were read.
func (c *Client) List(ctx context.Context, req Request, since *time.Time, maxPages int, each func(object json.RawMessage) error) error {
	first, err := url.Parse(req.URL)
	if err != nil {
		return errors.New("the URL of the list of the peer cannot be read")
	}
	if maxPages == 0 {
		maxPages = defaultMaxPages
	}
	list := &pagedList{first: first, since: since}
	req.Method, req.URL = http.MethodGet, list.at(0)
	for page := 1; page <= maxPages; page++ {
		resp, err := c.Do(ctx, req)
		if Classify(resp, err) != Success {
			return fmt.Errorf("page %d: %s", page, Failure(resp, err))
		}
		var objects []json.RawMessage
		if len(resp.Envelope.Data) > 0 {
			if err := json.Unmarshal(resp.Envelope.Data, &objects); err != nil {
				return fmt.Errorf("page %d: the data is not a list", page)
			}
		}
		next, err := list.next(resp.Header, resp.Envelope.Data, len(objects))
		if err != nil {
			return fmt.Errorf("page %d: %w", page, err)
		}
		for _, object := range objects {
			if err := each(object); err != nil {
				return fmt.Errorf("page %d: %w", page, err)
			}
		}
		if next == "" {
			return nil
		}
		req.URL = next
	}
	return fmt.Errorf("the list has more than %d pages", maxPages)
}

// pagedList goes through the pages of a paginated list.
type pagedList struct {
	first  *url.URL
	since  *time.Time
	offset int
	linked bool // the peer links its pages
	last   []byte
}

// at is the URL of the page at the offset.
func (l *pagedList) at(offset int) string {
	u := *l.first
	query := u.Query()
	query.Set("offset", strconv.Itoa(offset))
	query.Set("limit", strconv.Itoa(pageLimit))
	if l.since != nil {
		text, _ := v221.DateTime{Time: *l.since}.MarshalJSON()
		query.Set("date_from", strings.Trim(string(text), `"`))
	}
	u.RawQuery = query.Encode()
	return u.String()
}

// next is the URL of the page after the one with the header and the data of returned
// objects, "" after the last one: the link to the next page or, for a peer that does not
// link its pages, the next offset until the total or a page that is not full.
func (l *pagedList) next(header http.Header, data []byte, returned int) (string, error) {
	if returned == 0 {
		return "", nil
	}
	total, err := strconv.Atoi(header.Get("X-Total-Count"))
	counted := err == nil && total >= 0
	if bytes.Equal(l.last, data) {
		// the same page again: the list of a peer without pages
		if counted && l.offset < total {
			return "", errors.New("the list repeats a page before its end")
		}
		return "", nil
	}
	l.last = data

	link, err := nextLink(l.first, header)
	if err != nil {
		return "", err
	}
	// the limit of the peer when it is lower than the one that was asked for
	limit := pageLimit
	if own, err := strconv.Atoi(header.Get("X-Limit")); err == nil && own > 0 {
		limit = min(limit, own)
		l.offset += max(limit, returned)
	} else {
		l.offset += returned
	}
	if link != "" {
		l.linked = true
		return link, nil
	}
	if l.linked || (counted && l.offset >= total) || (!counted && returned < limit) {
		return "", nil
	}
	return l.at(l.offset), nil
}

var (
	linkPattern = regexp.MustCompile(`<([^>]*)>([^<]*)`)
	nextPattern = regexp.MustCompile(`(?i);\s*rel\s*=\s*("[^"]*\bnext\b[^"]*"|next\b)`)
)

// nextLink is the URL of the Link header with rel="next", "" when there is none. Every
// request carries the token of the connection, so a link that leaves the scheme or the
// host of the module of the peer is an error.
func nextLink(module *url.URL, header http.Header) (string, error) {
	for _, value := range header.Values("Link") {
		for _, link := range linkPattern.FindAllStringSubmatch(value, -1) {
			if !nextPattern.MatchString(link[2]) {
				continue
			}
			u, err := module.Parse(link[1])
			if err != nil {
				return "", errors.New("the link to the next page cannot be read")
			}
			if u.Scheme != module.Scheme || !strings.EqualFold(u.Hostname(), module.Hostname()) || port(u) != port(module) || u.User != nil {
				return "", errors.New("the link to the next page leaves the host of the peer")
			}
			return u.String(), nil
		}
	}
	return "", nil
}
