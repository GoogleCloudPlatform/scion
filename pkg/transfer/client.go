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

package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// maxErrorBodyBytes bounds the diagnostic excerpt from a failed HTTP transfer.
const maxErrorBodyBytes = 1024

// maxRedirects matches net/http's default redirect hop limit.
const maxRedirects = 10

// maxHubOnlyLayers bounds unwrapping of hub-only transport layers.
const maxHubOnlyLayers = 8

// defaultTransportAuthHeader is the default header for origin-scoped
// transport credentials (used by Google IAP).
const defaultTransportAuthHeader = "Proxy-Authorization"

// TransportAuth configures an origin-scoped transport credential (for example
// an IAP OIDC token sent in Proxy-Authorization) that Client attaches only to
// requests matching Origin (exact scheme, lower-cased host, and effective port)
// and never to external storage signed URLs or across cross-origin redirects.
type TransportAuth struct {
	// Origin is the Hub/proxy origin URL (for example "https://hub.example.com").
	// An empty or invalid Origin matches no request (fail closed).
	Origin string

	// Header is the HTTP header name to attach. Defaults to
	// "Proxy-Authorization" when empty.
	Header string

	// Value is a static header value (for example "Bearer <token>").
	// Ignored when HeaderValue is non-nil.
	Value string

	// HeaderValue, when non-nil, is called per same-origin request to obtain
	// the header value dynamically (for example from a refreshing OIDC token
	// source). It is never called for cross-origin requests.
	HeaderValue func(ctx context.Context) (string, error)
}

// Client handles file transfers using signed URLs.
type Client struct {
	// HTTPClient is the HTTP client used for transfers.
	// If nil, http.DefaultClient is used.
	HTTPClient *http.Client

	// TransportAuth optionally attaches an origin-scoped transport header
	// (such as Proxy-Authorization) to Hub/proxy requests and prevents
	// hub-only transport credentials from leaking to external storage hosts.
	TransportAuth *TransportAuth
}

// NewClient creates a new transfer client.
func NewClient(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{HTTPClient: httpClient}
}

// WithTransportAuth configures origin-scoped transport authentication on c and
// returns c for chaining. This is the standalone transport-auth hook for
// transfer.Client callers not going through apiclient.AuthenticatedHTTPClient
// (for example direct transfer.NewClient callers and standalone IAP or
// transport-auth wiring). Callers passing apiclient.AuthenticatedHTTPClient
// already have Hub-scoped auth and transport-auth handling on that client.
func (c *Client) WithTransportAuth(auth *TransportAuth) *Client {
	c.TransportAuth = auth
	return c
}

// UploadFile uploads a file to a signed URL.
// Supports both file:// URLs (local filesystem) and HTTP(S) URLs (remote storage).
func (c *Client) UploadFile(ctx context.Context, url UploadURLInfo, content io.Reader) error {
	return c.UploadFileWithMethod(ctx, url.URL, url.Method, url.Headers, content)
}

// UploadFileWithMethod uploads content to a signed URL with explicit method and headers.
// Supports both file:// URLs (local filesystem) and HTTP(S) URLs (remote storage).
func (c *Client) UploadFileWithMethod(ctx context.Context, signedURL, method string, headers map[string]string, content io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// Handle file:// URLs for local storage
	if strings.HasPrefix(signedURL, "file://") {
		return c.uploadToFile(signedURL, content)
	}

	if method == "" {
		method = http.MethodPut
	}

	// Read content into buffer for Content-Length
	var body bytes.Buffer
	if _, err := io.Copy(&body, content); err != nil {
		return fmt.Errorf("failed to read content: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, signedURL, &body)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.ContentLength = int64(body.Len())

	// Set headers
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.doHTTPRequest(ctx, req)
	if err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return fmt.Errorf("upload failed with status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	return nil
}

// uploadToFile writes content directly to a file path from a file:// URL.
func (c *Client) uploadToFile(fileURL string, content io.Reader) error {
	// Parse file:// URL to get path
	path := strings.TrimPrefix(fileURL, "file://")

	// Ensure parent directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	// Create and write file
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("failed to create file %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	if _, err := io.Copy(f, content); err != nil {
		// No object is left for a failed write (for example content that
		// fails its collected size or hash check at the end of the read).
		// Removal is best-effort; the write error is returned.
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("failed to write file %s: %w", path, err)
	}

	return nil
}

// DownloadFile downloads content from a signed URL.
// Supports both file:// URLs (local filesystem) and HTTP(S) URLs (remote storage).
func (c *Client) DownloadFile(ctx context.Context, signedURL string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Handle file:// URLs for local storage
	if strings.HasPrefix(signedURL, "file://") {
		path := strings.TrimPrefix(signedURL, "file://")
		return os.ReadFile(path)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, signedURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := c.doHTTPRequest(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("download failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, fmt.Errorf("download failed with status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	return io.ReadAll(resp.Body)
}

// DownloadToFile downloads content from a signed URL and writes it to a local file.
// Creates parent directories as needed.
func (c *Client) DownloadToFile(ctx context.Context, signedURL, destPath string) error {
	content, err := c.DownloadFile(ctx, signedURL)
	if err != nil {
		return err
	}

	// Ensure parent directory exists
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	return os.WriteFile(destPath, content, 0644)
}

// UploadFiles uploads collected files to their respective signed URLs.
// root must be opened at the directory the files were collected from; each
// file is read through it with OpenCollectedFile, so links that leave that
// directory are refused, the entry must still be a regular file, and a file
// whose size or content changed since collection fails its upload, which
// stops the whole upload.
// If progress is not nil, it is called after each file is uploaded.
func (c *Client) UploadFiles(ctx context.Context, root *os.Root, files []FileInfo, urls []UploadURLInfo, progress ProgressCallback) error {
	if root == nil {
		return errors.New("upload files: no root opened at the collected directory")
	}
	// Build URL map for quick lookup
	urlMap := make(map[string]UploadURLInfo)
	for _, u := range urls {
		urlMap[u.Path] = u
	}

	for _, file := range files {
		url, ok := urlMap[file.Path]
		if !ok {
			continue // Skip files without URLs (may be existing)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("failed to upload file %s: %w", file.Path, err)
		}

		f, err := OpenCollectedFile(root, file)
		if err != nil {
			return err
		}

		err = c.UploadFile(ctx, url, f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("failed to upload file %s: %w", file.Path, err)
		}

		if progress != nil {
			if err := progress(file, file.Size); err != nil {
				return err
			}
		}
	}

	return nil
}

// DownloadFiles downloads multiple files from signed URLs to a destination directory.
// Every entry path must be a canonical relative path (see ValidateRelPath), and
// files are written through an os.Root opened on destDir, so downloaded files
// are only ever written inside destDir.
// A non-empty entry Hash is verified before writing the file.
// If progress is not nil, it is called after each file is downloaded.
func (c *Client) DownloadFiles(ctx context.Context, urls []DownloadURLInfo, destDir string, progress ProgressCallback) error {
	for i, url := range urls {
		if err := ValidateRelPath(url.Path); err != nil {
			return fmt.Errorf("invalid path in download entry %d: %w", i, err)
		}
	}
	if len(urls) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", destDir, err)
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return fmt.Errorf("failed to open destination directory %s: %w", destDir, err)
	}
	defer func() { _ = root.Close() }()

	for _, url := range urls {
		content, err := c.DownloadFile(ctx, url.URL)
		if err != nil {
			return fmt.Errorf("failed to download file %s: %w", url.Path, err)
		}
		if url.Hash != "" {
			if actualHash := HashBytes(content); actualHash != url.Hash {
				return fmt.Errorf("hash mismatch for file %s: expected %s, got %s", url.Path, url.Hash, actualHash)
			}
		}
		if err := WriteFileInRoot(root, url.Path, content, 0644); err != nil {
			return fmt.Errorf("failed to download file %s: %w", url.Path, err)
		}

		if progress != nil {
			file := FileInfo{
				Path: url.Path,
				Size: url.Size,
				Hash: url.Hash,
			}
			if err := progress(file, url.Size); err != nil {
				return err
			}
		}
	}

	return nil
}

// urlOrigin is the normalized scheme, lower-cased host, and effective port of
// an HTTP(S) URL. The zero value matches no URL (fail closed).
type urlOrigin struct {
	scheme string
	host   string
	port   string
}

func parseURLOrigin(raw string) urlOrigin {
	u, err := url.Parse(raw)
	if err != nil {
		return urlOrigin{}
	}
	o, _ := originOfURL(u)
	return o
}

func originOfURL(u *url.URL) (urlOrigin, bool) {
	if u == nil || u.User != nil {
		return urlOrigin{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	if (scheme != "http" && scheme != "https") || host == "" {
		return urlOrigin{}, false
	}
	return urlOrigin{scheme: scheme, host: host, port: port}, true
}

func sameURLOrigin(u *url.URL, want urlOrigin) bool {
	if want.scheme == "" || want.host == "" {
		return false
	}
	got, ok := originOfURL(u)
	return ok && got == want
}

// hubOnlyRoundTripper matches apiclient.HubOnlyRoundTripper /
// transportauth's wrapper without introducing cross-package dependencies.
type hubOnlyRoundTripper interface {
	http.RoundTripper
	HubOnlyBase() http.RoundTripper
}

func withoutHubOnlyLayers(rt http.RoundTripper) (http.RoundTripper, bool) {
	unwrapped := false
	for i := 0; i < maxHubOnlyLayers; i++ {
		l, ok := rt.(hubOnlyRoundTripper)
		if !ok {
			return rt, unwrapped
		}
		rt = l.HubOnlyBase()
		unwrapped = true
	}
	return rt, unwrapped
}

type originScopingRoundTripper struct {
	same  http.RoundTripper
	other http.RoundTripper
	want  urlOrigin
}

func (rt *originScopingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.other
	if sameURLOrigin(req.URL, rt.want) {
		base = rt.same
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

var crossOriginCredHeaders = []string{
	"Authorization",
	"Proxy-Authorization",
	"X-Serverless-Authorization",
}

func stripCrossOriginCredentials(h http.Header, extraHeader string) {
	for k := range h {
		if shouldStripCrossOriginHeader(k, extraHeader) {
			delete(h, k)
		}
	}
}

func shouldStripCrossOriginHeader(k, extraHeader string) bool {
	for _, cred := range crossOriginCredHeaders {
		if strings.EqualFold(k, cred) {
			return true
		}
	}
	if extraHeader != "" && strings.EqualFold(k, extraHeader) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(k), "x-scion-")
}

func (c *Client) doHTTPRequest(ctx context.Context, req *http.Request) (*http.Response, error) {
	base := c.HTTPClient
	if base == nil {
		base = http.DefaultClient
	}
	// Shallow-copy so we never mutate the caller's *http.Client or
	// http.DefaultClient.
	httpClient := *base

	var extraHeader string
	if ta := c.TransportAuth; ta != nil {
		wantOrigin := parseURLOrigin(ta.Origin)
		headerName := strings.TrimSpace(ta.Header)
		if headerName == "" {
			headerName = defaultTransportAuthHeader
		}
		extraHeader = headerName

		if sameURLOrigin(req.URL, wantOrigin) {
			var val string
			var err error
			if ta.HeaderValue != nil {
				val, err = ta.HeaderValue(ctx)
				if err != nil {
					return nil, fmt.Errorf("resolve transport auth header %s: %w", headerName, err)
				}
			} else {
				val = ta.Value
			}
			if val != "" {
				req.Header.Set(headerName, val)
			}
		}

		// Scope any hub-only RoundTripper layers on base.Transport to wantOrigin
		// so external storage hosts and cross-origin redirect hops never receive
		// transport credentials.
		if other, unwrapped := withoutHubOnlyLayers(base.Transport); unwrapped {
			httpClient.Transport = &originScopingRoundTripper{
				same:  base.Transport,
				other: other,
				want:  wantOrigin,
			}
		}
	} else if other, unwrapped := withoutHubOnlyLayers(base.Transport); unwrapped {
		// Fail closed when a caller passes a raw HubOnlyRoundTripper (such as
		// transportauth.Wrap) directly to transfer.NewClient without setting
		// TransportAuth.Origin: without an allowed origin, unwrap hub-only
		// layers so credentials cannot leak to third-party storage URLs.
		// Pre-scoped transports (such as apiclient.AuthenticatedHTTPClient) do
		// not implement hubOnlyRoundTripper and pass through untouched.
		httpClient.Transport = other
	}

	baseCheck := base.CheckRedirect
	httpClient.CheckRedirect = func(nextReq *http.Request, via []*http.Request) error {
		if len(via) > 0 {
			prevOrigin, prevOK := originOfURL(via[len(via)-1].URL)
			if !prevOK || !sameURLOrigin(nextReq.URL, prevOrigin) {
				stripCrossOriginCredentials(nextReq.Header, extraHeader)
			}
		}
		if baseCheck != nil {
			return baseCheck(nextReq, via)
		}
		if len(via) >= maxRedirects {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}

	return httpClient.Do(req)
}
