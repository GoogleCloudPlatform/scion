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

// Package openai implements an offline-testable, text-only OpenAI Responses API
// (/v1/responses) HTTP adapter for pkg/voiceproto/replyrender (ptone/scion#12447).
//
// It requires an explicit, separately configured text model and dedicated
// CredentialLookup (no default model, no fallback to Realtime or env credentials),
// disables all tools (tools: [], tool_choice: "none", store: false), caps
// response size, blocks redirects, and never logs prompt or output text.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

const (
	// DefaultEndpointBase is the canonical HTTPS base URL for OpenAI Responses API.
	DefaultEndpointBase = "https://api.openai.com"

	// DefaultMaxResponseBytes caps upstream HTTP response bodies at 64 KiB.
	DefaultMaxResponseBytes int64 = 64 * 1024
)

// CredentialLookup resolves the dedicated OpenAI text-renderer API key.
// Callers must NOT wire Realtime credentials or OPENAI_API_KEY fallback here.
type CredentialLookup func(ctx context.Context) (string, error)

// Config configures an OpenAI text-only /v1/responses adapter.
type Config struct {
	// Model is REQUIRED. There is intentionally no default model.
	Model string

	// EndpointBase defaults to DefaultEndpointBase. Must be HTTPS without
	// embedded credentials, query parameters, or fragments (except loopback
	// when AllowInsecureLoopbackForTest is true).
	EndpointBase string

	// CredentialLookup is REQUIRED. Returns the dedicated text-renderer API key.
	CredentialLookup CredentialLookup

	// HTTPClient optionally overrides the HTTP client (primarily for offline tests).
	// When nil in production, ssrfclient.NewClient is used with redirects disabled.
	HTTPClient *http.Client

	// MaxResponseBytes defaults to DefaultMaxResponseBytes (64 KiB).
	MaxResponseBytes int64

	// Pricing optionally supplies modeled per-1M-token pricing for Usage accounting.
	Pricing replyrender.ModelPricing

	// AllowInsecureLoopbackForTest allows targeting a loopback http:// httptest.Server.
	// Must never be set in production.
	AllowInsecureLoopbackForTest bool
}

// Adapter implements replyrender.TextGenerator against OpenAI POST /v1/responses.
type Adapter struct {
	model            string
	endpointURL      string
	credentialLookup CredentialLookup
	httpClient       *http.Client
	maxResponseBytes int64
	pricing          replyrender.ModelPricing
}

// NewAdapter validates cfg and constructs an OpenAI text-only /v1/responses Adapter.
func NewAdapter(cfg Config) (*Adapter, error) {
	model := strings.TrimSpace(cfg.Model)
	if model == "" || !opsettings.IsValidVoiceModel(model) {
		return nil, fmt.Errorf("%w: openai text model is required and must be a valid model identifier", replyrender.ErrInvalidConfig)
	}
	if cfg.CredentialLookup == nil {
		return nil, fmt.Errorf("%w: dedicated openai text credential lookup is required", replyrender.ErrMissingCredentials)
	}

	rawBase := strings.TrimSpace(cfg.EndpointBase)
	if rawBase == "" {
		rawBase = DefaultEndpointBase
	}
	parsed, err := validateEndpointBase(rawBase, cfg.AllowInsecureLoopbackForTest)
	if err != nil {
		return nil, err
	}

	maxBytes := cfg.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}

	client := cfg.HTTPClient
	if client == nil {
		if cfg.AllowInsecureLoopbackForTest && isLoopbackHost(parsed.Host) {
			client = &http.Client{
				Transport: &http.Transport{Proxy: nil},
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return ssrfclient.ErrRedirectBlocked
				},
			}
		} else {
			client = ssrfclient.NewClient(ssrfclient.Config{})
		}
	}

	baseStr := strings.TrimRight(parsed.String(), "/")
	endpointURL := baseStr + "/v1/responses"

	return &Adapter{
		model:            model,
		endpointURL:      endpointURL,
		credentialLookup: cfg.CredentialLookup,
		httpClient:       client,
		maxResponseBytes: maxBytes,
		pricing:          cfg.Pricing,
	}, nil
}

func (a *Adapter) ProviderName() string { return "openai" }
func (a *Adapter) ModelName() string    { return a.model }

type responsesRequest struct {
	Model           string  `json:"model"`
	Instructions    string  `json:"instructions,omitempty"`
	Input           string  `json:"input"`
	Store           bool    `json:"store"`
	Tools           []any   `json:"tools"`
	ToolChoice      string  `json:"tool_choice"`
	MaxOutputTokens int     `json:"max_output_tokens,omitempty"`
	Temperature     float64 `json:"temperature"`
}

type responsesResponse struct {
	Status            string                `json:"status,omitempty"`
	IncompleteDetails json.RawMessage       `json:"incomplete_details,omitempty"`
	OutputText        string                `json:"output_text,omitempty"`
	Output            []responsesOutputItem `json:"output,omitempty"`
	Usage             *responsesUsage       `json:"usage,omitempty"`
}

type responsesOutputItem struct {
	Type    string                 `json:"type"`
	Content []responsesContentPart `json:"content,omitempty"`
}

type responsesContentPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type responsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// Generate sends a single text-only POST /v1/responses request with store=false,
// tools=[], tool_choice="none", and Authorization: Bearer header-only auth.
// Never logs prompt or output text.
func (a *Adapter) Generate(ctx context.Context, systemInstruction, userPayload string, maxOutputTokens int) (string, replyrender.Usage, error) {
	start := time.Now()
	usage := replyrender.Usage{
		Provider: a.ProviderName(),
		Model:    a.model,
	}

	apiKey, err := a.credentialLookup(ctx)
	if err != nil {
		return "", usage, replyrender.ErrMissingCredentials
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return "", usage, replyrender.ErrMissingCredentials
	}

	reqBody := responsesRequest{
		Model:           a.model,
		Instructions:    systemInstruction,
		Input:           userPayload,
		Store:           false,
		Tools:           []any{}, // always serialize as []
		ToolChoice:      "none",
		MaxOutputTokens: maxOutputTokens,
		Temperature:     0.2,
	}

	rawReq, err := json.Marshal(reqBody)
	if err != nil {
		return "", usage, replyrender.ErrProviderRequestFailed
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpointURL, bytes.NewReader(rawReq))
	if err != nil {
		return "", usage, replyrender.ErrProviderRequestFailed
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := a.httpClient.Do(httpReq)
	usage.Latency = time.Since(start)
	if err != nil {
		if ctx.Err() != nil {
			return "", usage, ctx.Err()
		}
		return "", usage, replyrender.ErrProviderRequestFailed
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return "", usage, replyrender.ErrProviderRequestFailed
	}

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, a.maxResponseBytes+1))
	if err != nil {
		return "", usage, replyrender.ErrProviderRequestFailed
	}
	if int64(len(rawResp)) > a.maxResponseBytes {
		return "", usage, replyrender.ErrResponseTooLarge
	}

	var parsed responsesResponse
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return "", usage, replyrender.ErrProviderRequestFailed
	}

	if parsed.Usage != nil {
		usage.PromptTokens = parsed.Usage.InputTokens
		usage.OutputTokens = parsed.Usage.OutputTokens
		usage.TotalTokens = parsed.Usage.TotalTokens
		if usage.TotalTokens == 0 {
			usage.TotalTokens = usage.PromptTokens + usage.OutputTokens
		}
		usage.EstimatedCostMicroUSD = replyrender.EstimateCostMicroUSD(usage.PromptTokens, usage.OutputTokens, a.pricing)
	}

	var b strings.Builder
	for _, item := range parsed.Output {
		lowerType := strings.ToLower(item.Type)
		if strings.Contains(lowerType, "call") {
			return "", usage, replyrender.ErrUnexpectedToolCall
		}
		for _, part := range item.Content {
			if part.Type == "output_text" && part.Text != "" {
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(part.Text)
			}
		}
	}

	if status := strings.TrimSpace(parsed.Status); status != "" && status != "completed" {
		return "", usage, replyrender.ErrIncompleteOutput
	}
	if len(parsed.IncompleteDetails) > 0 && string(bytes.TrimSpace(parsed.IncompleteDetails)) != "null" {
		return "", usage, replyrender.ErrIncompleteOutput
	}

	out := strings.TrimSpace(b.String())
	if out == "" {
		out = strings.TrimSpace(parsed.OutputText)
	}
	if out == "" {
		return "", usage, replyrender.ErrProviderRequestFailed
	}
	return out, usage, nil
}

func validateEndpointBase(raw string, allowLoopback bool) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: parse endpoint url: %v", replyrender.ErrInvalidConfig, err)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("%w: endpoint url missing host", replyrender.ErrInvalidConfig)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: endpoint url must not contain embedded credentials", replyrender.ErrInvalidConfig)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("%w: endpoint url must not contain query or fragment", replyrender.ErrInvalidConfig)
	}
	if allowLoopback && isLoopbackHost(parsed.Host) {
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return nil, fmt.Errorf("%w: loopback endpoint scheme must be http or https", replyrender.ErrInvalidConfig)
		}
		return parsed, nil
	}
	if parsed.Scheme != "https" {
		return nil, fmt.Errorf("%w: endpoint scheme must be https", replyrender.ErrInvalidConfig)
	}
	return parsed, nil
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
