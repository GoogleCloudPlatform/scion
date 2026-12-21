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

package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
)

const (
	// DefaultVoicesEndpointURL is the fixed canonical HTTPS endpoint for
	// Gemini prebuilt voice discovery. Production clients always pin to this URL.
	DefaultVoicesEndpointURL = "https://generativelanguage.googleapis.com/v1beta/voices"

	// DefaultVoicesPerRequestTimeout bounds each individual page GET request.
	DefaultVoicesPerRequestTimeout = 10 * time.Second

	// DefaultVoicesTotalTimeout bounds the entire multi-page discovery call.
	DefaultVoicesTotalTimeout = 20 * time.Second

	// DefaultVoicesMaxResponseBytes caps each page's response body at 1 MiB.
	DefaultVoicesMaxResponseBytes int64 = 1 << 20

	// DefaultVoicesMaxPages caps pagination depth.
	DefaultVoicesMaxPages = 10

	// DefaultVoicesMaxPageTokenBytes caps upstream nextPageToken length.
	DefaultVoicesMaxPageTokenBytes = 1024

	// DefaultVoicesMaxCount caps total retained preset voices.
	DefaultVoicesMaxCount = 500

	// MaxVoiceDisplayNameLength caps normalized voice display names (runes).
	MaxVoiceDisplayNameLength = 128

	// MaxVoiceDescriptionLength caps normalized voice descriptions (runes).
	MaxVoiceDescriptionLength = 256

	// MaxVoiceMetaFieldLength caps normalized locale and gender strings (runes).
	MaxVoiceMetaFieldLength = 32
)

var (
	// ErrVoiceFetchFailed is returned as a sanitized error when upstream
	// voice discovery fails due to transport, HTTP status, or decode errors.
	ErrVoiceFetchFailed = errors.New("gemini voices: provider voice list fetch failed")

	// ErrResponseTooLarge is returned when an upstream page exceeds MaxResponseBytes.
	ErrResponseTooLarge = errors.New("gemini voices: provider response exceeded size limit")

	// ErrPaginationLoop is returned when upstream repeats a previously seen nextPageToken.
	ErrPaginationLoop = errors.New("gemini voices: provider pagination loop detected")

	// ErrTooManyPages is returned when upstream pagination exceeds MaxPages.
	ErrTooManyPages = errors.New("gemini voices: provider pagination exceeded page limit")

	// ErrInvalidPageToken is returned when upstream returns an oversized or malformed nextPageToken.
	ErrInvalidPageToken = errors.New("gemini voices: provider returned invalid page token")
)

// PrebuiltVoice is a normalized preset voice entry returned by Gemini voice discovery.
type PrebuiltVoice struct {
	ID          string
	DisplayName string
	Description string
	Locale      string
	Gender      string
}

// VoiceListClientConfig configures a server-side Gemini prebuilt voice discovery client.
// Production callers use NewVoiceListClient, which always pins to DefaultVoicesEndpointURL
// and uses ssrfclient with dial-time SSRF protection, no env proxies, and redirect blocking.
type VoiceListClientConfig struct {
	CredentialLookup  CredentialLookup
	PerRequestTimeout time.Duration
	TotalTimeout      time.Duration
	MaxResponseBytes  int64
	MaxPages          int
	MaxPageTokenBytes int
	MaxVoices         int
	Logger            *slog.Logger
}

// VoiceListTestOptions allows offline unit/integration tests to inject a
// loopback httptest.Server or fake ssrfclient.Resolver/Dialer. Production code
// must use NewVoiceListClient and never construct VoiceListTestOptions.
type VoiceListTestOptions struct {
	// AllowInsecureLoopbackForTest must be explicitly true to target a
	// non-canonical loopback test server URL.
	AllowInsecureLoopbackForTest bool
	// EndpointURL overrides DefaultVoicesEndpointURL only when
	// AllowInsecureLoopbackForTest is true and the URL targets loopback.
	EndpointURL string
	// Resolver injects a fake DNS resolver into ssrfclient.
	Resolver ssrfclient.Resolver
	// Dialer injects a fake TCP dialer into ssrfclient.
	Dialer ssrfclient.Dialer
	// AllowLoopbackDialForTest permits dialing loopback for httptest.Server
	// fixtures while still enforcing Proxy: nil and ErrRedirectBlocked.
	AllowLoopbackDialForTest bool
}

// VoiceListClient fetches prebuilt Gemini voices strictly server-side.
type VoiceListClient struct {
	endpointURL       *url.URL
	httpClient        *http.Client
	credentialLookup  CredentialLookup
	perRequestTimeout time.Duration
	totalTimeout      time.Duration
	maxResponseBytes  int64
	maxPages          int
	maxPageTokenBytes int
	maxVoices         int
	logger            *slog.Logger
}

// NewVoiceListClient constructs a production VoiceListClient pinned to
// DefaultVoicesEndpointURL and backed by ssrfclient.NewClient (dial-time
// private/loopback/link-local/metadata IP blocking, Proxy: nil, and
// ErrRedirectBlocked).
func NewVoiceListClient(cfg VoiceListClientConfig) (*VoiceListClient, error) {
	return newVoiceListClient(cfg, VoiceListTestOptions{})
}

// NewVoiceListClientForTest constructs a VoiceListClient for offline tests
// with optional loopback httptest.Server or fake ssrfclient Resolver/Dialer.
func NewVoiceListClientForTest(cfg VoiceListClientConfig, opts VoiceListTestOptions) (*VoiceListClient, error) {
	return newVoiceListClient(cfg, opts)
}

func newVoiceListClient(cfg VoiceListClientConfig, opts VoiceListTestOptions) (*VoiceListClient, error) {
	rawURL := DefaultVoicesEndpointURL
	if strings.TrimSpace(opts.EndpointURL) != "" {
		if !opts.AllowInsecureLoopbackForTest {
			return nil, fmt.Errorf("%w: custom voices endpoint URL is not permitted", ErrInvalidConfig)
		}
		rawURL = strings.TrimSpace(opts.EndpointURL)
	}

	parsed, err := validateVoicesEndpointURL(rawURL, opts.AllowInsecureLoopbackForTest)
	if err != nil {
		return nil, err
	}

	perReq := cfg.PerRequestTimeout
	if perReq <= 0 {
		perReq = DefaultVoicesPerRequestTimeout
	}
	total := cfg.TotalTimeout
	if total <= 0 {
		total = DefaultVoicesTotalTimeout
	}
	maxBytes := cfg.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = DefaultVoicesMaxResponseBytes
	}
	maxPages := cfg.MaxPages
	if maxPages <= 0 {
		maxPages = DefaultVoicesMaxPages
	}
	maxTokenBytes := cfg.MaxPageTokenBytes
	if maxTokenBytes <= 0 {
		maxTokenBytes = DefaultVoicesMaxPageTokenBytes
	}
	maxVoices := cfg.MaxVoices
	if maxVoices <= 0 {
		maxVoices = DefaultVoicesMaxCount
	}

	var httpClient *http.Client
	if opts.AllowInsecureLoopbackForTest && opts.AllowLoopbackDialForTest {
		httpClient = &http.Client{
			Timeout: perReq,
			Transport: &http.Transport{
				Proxy: nil,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return ssrfclient.ErrRedirectBlocked
			},
		}
	} else {
		httpClient = ssrfclient.NewClient(ssrfclient.Config{
			Resolver: opts.Resolver,
			Dialer:   opts.Dialer,
		})
		httpClient.Timeout = perReq
	}

	return &VoiceListClient{
		endpointURL:       parsed,
		httpClient:        httpClient,
		credentialLookup:  cfg.CredentialLookup,
		perRequestTimeout: perReq,
		totalTimeout:      total,
		maxResponseBytes:  maxBytes,
		maxPages:          maxPages,
		maxPageTokenBytes: maxTokenBytes,
		maxVoices:         maxVoices,
		logger:            cfg.Logger,
	}, nil
}

func validateVoicesEndpointURL(rawURL string, allowLoopbackForTest bool) (*url.URL, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: parse voices endpoint url: %v", ErrInvalidConfig, err)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("%w: voices endpoint url missing host", ErrInvalidConfig)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: voices endpoint url must not contain embedded credentials", ErrInvalidConfig)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("%w: voices endpoint url must not contain query or fragment", ErrInvalidConfig)
	}
	if allowLoopbackForTest && isLoopbackHost(parsed.Host) {
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return nil, fmt.Errorf("%w: test voices endpoint scheme %q must be http or https", ErrInvalidConfig, parsed.Scheme)
		}
		return parsed, nil
	}
	if parsed.Scheme != "https" {
		return nil, fmt.Errorf("%w: voices endpoint scheme %q must be https", ErrInvalidConfig, parsed.Scheme)
	}
	if !strings.EqualFold(parsed.Hostname(), CanonicalHost) {
		return nil, fmt.Errorf("%w: voices endpoint host %q must be canonical host %q", ErrInvalidConfig, parsed.Hostname(), CanonicalHost)
	}
	return parsed, nil
}

type wireVoicesResponse struct {
	Voices        []wireVoiceItem `json:"voices"`
	NextPageToken string          `json:"nextPageToken"`
}

type wireVoiceItem struct {
	Name          string   `json:"name"`
	VoiceID       string   `json:"voiceId"`
	DisplayName   string   `json:"displayName"`
	Description   string   `json:"description"`
	LanguageCodes []string `json:"languageCodes"`
	Locale        string   `json:"locale"`
	SSMLGender    string   `json:"ssmlGender"`
	Gender        string   `json:"gender"`
}

// ListPrebuiltVoices fetches all prebuilt voices from the pinned Gemini REST
// endpoint using server-side x-goog-api-key header authentication, bounded
// pagination, duplicate-token loop detection, and response-size/timeout caps.
func (c *VoiceListClient) ListPrebuiltVoices(ctx context.Context) ([]PrebuiltVoice, error) {
	key, err := c.resolveCredential(ctx)
	if err != nil {
		return nil, err
	}

	totalCtx, totalCancel := context.WithTimeout(ctx, c.totalTimeout)
	defer totalCancel()

	seenTokens := make(map[string]struct{})
	seenIDs := make(map[string]struct{})
	voices := make([]PrebuiltVoice, 0, 32)
	pageToken := ""

	for page := 1; page <= c.maxPages; page++ {
		pageResp, err := c.fetchPage(totalCtx, key, pageToken)
		if err != nil {
			return nil, err
		}

		for _, item := range pageResp.Voices {
			if len(voices) >= c.maxVoices {
				break
			}
			v, ok := normalizeWireVoice(item)
			if !ok {
				continue
			}
			if _, dup := seenIDs[v.ID]; dup {
				continue
			}
			seenIDs[v.ID] = struct{}{}
			voices = append(voices, v)
		}

		next := pageResp.NextPageToken
		if next == "" {
			return voices, nil
		}
		if err := c.validatePageToken(next); err != nil {
			return nil, err
		}
		if _, seen := seenTokens[next]; seen {
			return nil, ErrPaginationLoop
		}
		seenTokens[next] = struct{}{}
		if page == c.maxPages {
			return nil, ErrTooManyPages
		}
		pageToken = next
	}

	return nil, ErrTooManyPages
}

func (c *VoiceListClient) resolveCredential(ctx context.Context) (string, error) {
	if c.credentialLookup == nil {
		return "", ErrMissingCredentials
	}
	secret, err := c.credentialLookup(ctx)
	if err != nil {
		if c.logger != nil {
			c.logger.Warn("gemini voice list credential resolution failed", "error", redactSecret(err.Error(), secret))
		}
		return "", ErrMissingCredentials
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return "", ErrMissingCredentials
	}
	return secret, nil
}

func (c *VoiceListClient) fetchPage(parentCtx context.Context, apiKey, pageToken string) (wireVoicesResponse, error) {
	reqCtx, cancel := context.WithTimeout(parentCtx, c.perRequestTimeout)
	defer cancel()

	u := *c.endpointURL
	q := url.Values{}
	q.Set("type", "prebuilt")
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return wireVoicesResponse{}, ErrVoiceFetchFailed
	}
	req.Header.Set("x-goog-api-key", apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if c.logger != nil {
			c.logger.Warn("gemini voice list request failed", "error", redactSecret(err.Error(), apiKey))
		}
		return wireVoicesResponse{}, ErrVoiceFetchFailed
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		if c.logger != nil {
			c.logger.Warn("gemini voice list unexpected status", "status", resp.StatusCode)
		}
		return wireVoicesResponse{}, ErrVoiceFetchFailed
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
	if err != nil {
		if c.logger != nil {
			c.logger.Warn("gemini voice list read failed", "error", redactSecret(err.Error(), apiKey))
		}
		return wireVoicesResponse{}, ErrVoiceFetchFailed
	}
	if int64(len(body)) > c.maxResponseBytes {
		return wireVoicesResponse{}, ErrResponseTooLarge
	}

	var parsed wireVoicesResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		if c.logger != nil {
			c.logger.Warn("gemini voice list decode failed", "error", redactSecret(err.Error(), apiKey))
		}
		return wireVoicesResponse{}, ErrVoiceFetchFailed
	}
	return parsed, nil
}

func (c *VoiceListClient) validatePageToken(tok string) error {
	if len(tok) > c.maxPageTokenBytes {
		return ErrInvalidPageToken
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < 0x20 || tok[i] == 0x7f {
			return ErrInvalidPageToken
		}
	}
	return nil
}

func normalizeWireVoice(item wireVoiceItem) (PrebuiltVoice, bool) {
	rawID := strings.TrimSpace(item.VoiceID)
	if rawID == "" {
		rawID = strings.TrimSpace(item.Name)
	}
	rawID = strings.TrimPrefix(rawID, "voices/")
	rawID = strings.TrimSpace(rawID)
	if !isValidVoiceID(rawID) {
		return PrebuiltVoice{}, false
	}

	displayName := sanitizeBoundedField(item.DisplayName, MaxVoiceDisplayNameLength)
	if displayName == "" {
		displayName = rawID
	}
	description := sanitizeBoundedField(item.Description, MaxVoiceDescriptionLength)

	rawLocale := strings.TrimSpace(item.Locale)
	if rawLocale == "" {
		for _, code := range item.LanguageCodes {
			if c := strings.TrimSpace(code); c != "" {
				rawLocale = c
				break
			}
		}
	}
	locale := sanitizeBoundedField(rawLocale, MaxVoiceMetaFieldLength)

	rawGender := strings.TrimSpace(item.Gender)
	if rawGender == "" {
		rawGender = strings.TrimSpace(item.SSMLGender)
	}
	gender := sanitizeBoundedField(rawGender, MaxVoiceMetaFieldLength)

	return PrebuiltVoice{
		ID:          rawID,
		DisplayName: displayName,
		Description: description,
		Locale:      locale,
		Gender:      gender,
	}, true
}

func sanitizeBoundedField(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if maxRunes <= 0 || utf8.RuneCountInString(cleaned) <= maxRunes {
		return cleaned
	}
	runes := []rune(cleaned)
	return strings.TrimSpace(string(runes[:maxRunes]))
}
