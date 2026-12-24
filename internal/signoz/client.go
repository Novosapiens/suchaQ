// Package signoz loads suchaq's dashboard and alert rules into SigNoz.
//
// SigNoz has two generations of the APIs this needs. Older servers have
// /api/v1/dashboards and /api/v1/rules. Newer ones (dashboards from v0.145,
// rules from v0.150) dropped those for /api/v2, with rules listed at
// /api/v3/rules. Each command asks for the v1 list first and moves on when the
// server does not have it.
package signoz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls SigNoz's API with an API key.
type Client struct {
	base string
	key  string
	http *http.Client
}

// errMissing means this SigNoz does not have the API that was asked for.
var errMissing = errors.New("not in this SigNoz")

// New checks the two settings every SigNoz command needs.
func New(address, key string, hc *http.Client) (*Client, error) {
	if address == "" {
		return nil, errors.New("signoz_url is not set: give SigNoz's address, such as https://signoz.example")
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("signoz_url is not an http(s) address, such as https://signoz.example")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("signoz_url must be SigNoz's plain address, with no user, query or fragment")
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errors.New("signoz_api_key is not set: give a SigNoz API key, from a secret")
	}
	if strings.ContainsFunc(key, func(r rune) bool { return r < ' ' || r > '~' }) {
		// net/http would refuse it with an error that quotes the key.
		return nil, errors.New("signoz_api_key holds a character that can't be in a key, such as a line break")
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	// Go sends custom headers on to wherever a redirect points, and turns a
	// redirected POST into a GET. So redirects are reported, not followed.
	noRedirect := *hc
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if noRedirect.Timeout == 0 {
		noRedirect.Timeout = 30 * time.Second
	}
	return &Client{base: strings.TrimRight(u.String(), "/"), key: key, http: &noRedirect}, nil
}

// call sends one request and decodes the answer's "data" into out, when out is
// not nil. what names the request in errors.
func (c *Client) call(ctx context.Context, method, path string, body, out any, what string) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("SIGNOZ-API-KEY", c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%s: SigNoz can't be reached at signoz_url %s: %w", what, c.base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: reading SigNoz's answer: %w", what, err)
	}

	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized:
		return fmt.Errorf("%s: SigNoz refused signoz_api_key (HTTP 401): it is wrong, expired or revoked", what)
	case code == http.StatusForbidden:
		return fmt.Errorf("%s: SigNoz refused signoz_api_key (HTTP 403): it needs the Editor or Admin role", what)
	case code/100 == 3:
		return fmt.Errorf("%s: signoz_url %s redirects (HTTP %d): give the address it redirects to", what, c.base, code)
	case method == http.MethodGet && (code == http.StatusNotFound || code == http.StatusMethodNotAllowed):
		return errMissing
	case code/100 != 2:
		return fmt.Errorf("%s: SigNoz answered HTTP %d: %s", what, code, c.brief(answer))
	}
	if len(answer) > 0 && !json.Valid(answer) {
		// SigNoz serves its web page, as a 200, for a path it does not know.
		if method == http.MethodGet {
			return errMissing
		}
		return fmt.Errorf("%s: SigNoz answered with a page, not JSON", what)
	}
	if out == nil {
		return nil
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(answer, &envelope); err != nil {
		return fmt.Errorf("%s: SigNoz's answer is not the JSON it should be: %w", what, err)
	}
	if len(envelope.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("%s: SigNoz's answer is not the JSON it should be: %w", what, err)
	}
	return nil
}

// brief is an error answer, short enough to print and without the key.
func (c *Client) brief(answer []byte) string {
	s := strings.Join(strings.Fields(strings.ReplaceAll(string(answer), c.key, "***")), " ")
	const most = 1000
	if r := []rune(s); len(r) > most {
		s = string(r[:most]) + "…"
	}
	return s
}

// noAPI is the error for a server that has neither generation of an API.
func (c *Client) noAPI(what string) error {
	return fmt.Errorf("%s: signoz_url %s has no SigNoz API: give the address SigNoz's own pages are on, not the collector's", what, c.base)
}

// pageSize is the most a paged list gives at once.
const pageSize = 200

// pages reads every page of a list that takes limit and offset. page reads one
// and returns how many items it held and how many there are in all.
func pages(page func(query string) (n, total int, err error)) error {
	for offset := 0; ; {
		n, total, err := page(fmt.Sprintf("?sort=name&order=asc&limit=%d&offset=%d", pageSize, offset))
		if err != nil {
			return err
		}
		if offset += n; n == 0 || offset >= total {
			return nil
		}
	}
}
