// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package logqueryhttp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// requestTimeout bounds a query or capabilities request, and opening a
	// tail: connecting, the response headers and the body of an error
	// response.
	requestTimeout = 10 * time.Second
	// capabilitiesTTL is how long a capabilities response is reused.
	capabilitiesTTL = 5 * time.Minute
	// capabilitiesRetry is how long a capabilities response is reused for a
	// request it does not cover. It is short, so an upgraded adapter is seen
	// soon, but such requests do not each read the capabilities again.
	capabilitiesRetry = 10 * time.Second
	// maxResponseBytes bounds a query or capabilities response body.
	maxResponseBytes = 32 << 20
	// maxTailLineBytes bounds one line of a tail response.
	maxTailLineBytes = 4 << 20
	// maxErrorBytes bounds the part of an error response that is read.
	maxErrorBytes = 4 << 10
	// maxErrorSnippet bounds the part of a response without a contract error
	// that is quoted in the returned error.
	maxErrorSnippet = 200
	// maxErrorText bounds the text of a contract error in the returned error.
	maxErrorText = 512
	// tailBuffer is the size of the channel Tail returns.
	tailBuffer = 64
)

// Config configures a Client.
type Config struct {
	// URL is the adapter's base URL; the contract's paths are appended.
	URL string
	// Token is sent to the adapter as a bearer token. It is required.
	Token string
}

// Client reads logs from an adapter.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
	now   func() time.Time
	// timeout is requestTimeout; tests shorten it.
	timeout time.Duration

	mu     sync.Mutex
	caps   Capabilities
	capsAt time.Time // zero until capabilities were read once
}

// New returns a Client for cfg. It refuses a URL that is not an absolute
// http or https URL, or that carries credentials, a query or a fragment.
// Errors never contain the URL's credentials.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil {
		return nil, errors.New("logqueryhttp: URL is malformed")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("logqueryhttp: URL must be an absolute http or https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("logqueryhttp: URL must not carry credentials, a query or a fragment")
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("logqueryhttp: a token is required")
	}
	transport := newTransport()
	transport.ResponseHeaderTimeout = requestTimeout
	return &Client{
		base:  u,
		token: token,
		// No client timeout: a tail is long-lived. A redirect is an error,
		// so the token goes only to the configured URL.
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:     time.Now,
		timeout: requestTimeout,
	}, nil
}

// newTransport returns a clone of http.DefaultTransport. When another
// package has replaced that with a different type, it returns a transport
// with the standard library's default settings.
func newTransport() *http.Transport {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		return t.Clone()
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: requestTimeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   requestTimeout,
		ExpectContinueTimeout: time.Second,
	}
}

// URL returns the adapter's base URL.
func (c *Client) URL() string { return c.base.String() }

// Close releases idle connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

// Query returns the entries req selects, newest first. A limit that is not
// positive means DefaultLimit, and it is capped at MaxLimit. Entries outside
// the request's agent, project, participant or hub are dropped. An empty time
// range has no entries, and the adapter is not asked.
func (c *Client) Query(ctx context.Context, req QueryRequest) ([]Entry, error) {
	if req.Limit <= 0 {
		req.Limit = DefaultLimit
	}
	req.Limit = min(req.Limit, MaxLimit)
	if req.Since != nil && req.Until != nil && !req.Since.Before(*req.Until) {
		return []Entry{}, nil
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if err := c.checkCapabilities(ctx, req.names(), false); err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodPost, PathQuery, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body QueryResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&body); err != nil {
		return nil, fmt.Errorf("logqueryhttp: decoding query response: %w", err)
	}

	entries := make([]Entry, 0, min(len(body.Entries), req.Limit))
	dropped := 0
	for _, e := range body.Entries {
		if e.InsertID == "" {
			return nil, errNoInsertID
		}
		if !req.permits(e) {
			dropped++
			continue
		}
		if len(entries) < req.Limit {
			entries = append(entries, e)
		}
	}
	if dropped > 0 {
		slog.Warn("log query adapter returned entries outside the requested scope; dropped", "count", dropped)
	}
	return entries, nil
}

// errNoInsertID reports an entry without the ID viewers tell entries apart by.
var errNoInsertID = errors.New("logqueryhttp: adapter returned an entry without insertId")

// Tail streams new entries f selects. Entries outside f's agent, project,
// participant or hub are dropped. The channel closes when the stream ends, ctx is
// done or the returned function is called; the caller must call it.
func (c *Client) Tail(ctx context.Context, f Filter) (<-chan Entry, func(), error) {
	capsCtx, capsCancel := context.WithTimeout(ctx, c.timeout)
	err := c.checkCapabilities(capsCtx, f.names(), true)
	capsCancel()
	if err != nil {
		return nil, nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	// The stream has no deadline, but opening it does.
	timer := time.AfterFunc(c.timeout, cancel)
	resp, err := c.do(ctx, http.MethodPost, PathTail, f)
	if !timer.Stop() {
		cancel()
		if err == nil {
			_ = resp.Body.Close()
			return nil, nil, fmt.Errorf("logqueryhttp: opening the tail: %w", context.DeadlineExceeded)
		}
		return nil, nil, fmt.Errorf("logqueryhttp: opening the tail: %w: %w", context.DeadlineExceeded, err)
	}
	if err != nil {
		cancel()
		return nil, nil, err
	}
	ch := make(chan Entry, tailBuffer)
	go func() {
		defer close(ch)
		defer cancel()
		defer func() { _ = resp.Body.Close() }()
		if err := readTail(ctx, resp.Body, f, ch); err != nil && ctx.Err() == nil {
			slog.Error("log query tail ended", "error", err)
		}
	}()
	return ch, cancel, nil
}

// readTail sends the entries of an NDJSON body to ch until the body ends, a
// line is an error or ctx is done.
func readTail(ctx context.Context, body io.Reader, f Filter, ch chan<- Entry) error {
	warned := false
	lines := bufio.NewScanner(body)
	lines.Buffer(make([]byte, 0, 64<<10), maxTailLineBytes)
	for lines.Scan() {
		raw := bytes.TrimSpace(lines.Bytes())
		if len(raw) == 0 {
			continue
		}
		var line TailLine
		if err := json.Unmarshal(raw, &line); err != nil {
			return fmt.Errorf("logqueryhttp: decoding tail line: %w", err)
		}
		switch {
		case line.Error != nil:
			return adapterError(*line.Error)
		case line.Entry == nil:
			return errors.New("logqueryhttp: tail line has neither an entry nor an error")
		case line.Entry.InsertID == "":
			return errNoInsertID
		case !f.permits(*line.Entry):
			if !warned {
				warned = true
				slog.Warn("log query adapter streamed entries outside the requested scope; dropping them")
			}
			continue
		}
		select {
		case ch <- *line.Entry:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return lines.Err()
}

// checkCapabilities returns an error unless the adapter supports the filters
// in names, and tail if set. The capabilities are read again after
// capabilitiesTTL, or after capabilitiesRetry when they do not cover the
// request.
func (c *Client) checkCapabilities(ctx context.Context, names []string, tail bool) error {
	c.mu.Lock()
	caps, at := c.caps, c.capsAt
	c.mu.Unlock()
	if !at.IsZero() {
		age, err := c.now().Sub(at), caps.check(names, tail)
		if age < capabilitiesRetry || (err == nil && age < capabilitiesTTL) {
			return err
		}
	}

	resp, err := c.do(ctx, http.MethodGet, PathCapabilities, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	caps = Capabilities{}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&caps); err != nil {
		return fmt.Errorf("logqueryhttp: decoding capabilities: %w", err)
	}
	c.mu.Lock()
	c.caps, c.capsAt = caps, c.now()
	c.mu.Unlock()
	return caps.check(names, tail)
}

// do sends a request with body as JSON (none when nil) and returns the
// response when its status is 200. The caller closes its body.
func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("logqueryhttp: encoding request: %w", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.JoinPath(path).String(), reader)
	if err != nil {
		return nil, fmt.Errorf("logqueryhttp: building request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("logqueryhttp: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	var e ErrorResponse
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	if json.Unmarshal(data, &e) != nil || e.Error.Code == "" {
		// Not from the adapter itself, for example a reverse proxy's page.
		if len(data) > maxErrorSnippet {
			data = data[:maxErrorSnippet]
		}
		return nil, fmt.Errorf("logqueryhttp: %s: HTTP %d: %q", path, resp.StatusCode, bytes.TrimSpace(data))
	}
	return nil, fmt.Errorf("logqueryhttp: %s: HTTP %d: %w", path, resp.StatusCode, adapterError(e.Error))
}

// adapterError converts an adapter's error. Control characters are replaced,
// so its text cannot break log lines, and text over maxErrorText is cut.
func adapterError(e ErrorBody) error {
	text := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, e.Code+": "+e.Message)
	if len(text) > maxErrorText {
		end := maxErrorText
		for !utf8.RuneStart(text[end]) {
			end--
		}
		text = text[:end] + "..."
	}
	return errors.New("adapter error " + text)
}
