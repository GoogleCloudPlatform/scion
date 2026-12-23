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

// Package gemini implements an offline-testable, text-only Gemini
// generateContent HTTP adapter for pkg/voiceproto/replyrender (ptone/scion#12447).
//
// It requires an explicit, separately configured text model and dedicated
// CredentialLookup (no default model, no fallback to Realtime or env credentials),
// disables all tools, caps response size, blocks redirects, and never logs
// prompt or output text.
package gemini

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
	// DefaultEndpointBase is the canonical HTTPS base URL for Gemini generateContent.
	DefaultEndpointBase = "https://generativelanguage.googleapis.com"

	// DefaultMaxResponseBytes caps upstream HTTP response bodies at 64 KiB.
	DefaultMaxResponseBytes int64 = 64 * 1024
)

// CredentialLookup resolves the dedicated Gemini text-renderer API key.
// Callers must NOT wire Realtime credentials or GEMINI_API_KEY fallback here.
type CredentialLookup func(ctx context.Context) (string, error)

// Config configures a Gemini text-only generateContent adapter.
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

// Adapter implements replyrender.TextGenerator against Gemini generateContent.
type Adapter struct {
	model            string
	endpointURL      string
	credentialLookup CredentialLookup
	httpClient       *http.Client
	maxResponseBytes int64
	pricing          replyrender.ModelPricing
}

// NewAdapter validates cfg and constructs a Gemini text-only generateContent Adapter.
func NewAdapter(cfg Config) (*Adapter, error) {
	model := strings.TrimSpace(cfg.Model)
	if model == "" || !opsettings.IsValidVoiceModel(model) {
		return nil, fmt.Errorf("%w: gemini text model is required and must be a valid model identifier", replyrender.ErrInvalidConfig)
	}
	if cfg.CredentialLookup == nil {
		return nil, fmt.Errorf("%w: dedicated gemini text credential lookup is required", replyrender.ErrMissingCredentials)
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
	endpointURL := baseStr + "/v1beta/models/" + url.PathEscape(model) + ":generateContent"

	return &Adapter{
		model:            model,
		endpointURL:      endpointURL,
		credentialLookup: cfg.CredentialLookup,
		httpClient:       client,
		maxResponseBytes: maxBytes,
		pricing:          cfg.Pricing,
	}, nil
}

func (a *Adapter) ProviderName() string { return "gemini" }
func (a *Adapter) ModelName() string    { return a.model }

type generateContentRequest struct {
	SystemInstruction *wireContent         `json:"systemInstruction,omitempty"`
	Contents          []wireContent        `json:"contents"`
	ToolConfig        wireToolConfig       `json:"toolConfig"`
	GenerationConfig  wireGenerationConfig `json:"generationConfig"`
}

type wireContent struct {
	Role  string     `json:"role,omitempty"`
	Parts []wirePart `json:"parts"`
}

type wirePart struct {
	Text           string          `json:"text,omitempty"`
	FunctionCall   json.RawMessage `json:"functionCall,omitempty"`
	ExecutableCode json.RawMessage `json:"executableCode,omitempty"`
}

type wireToolConfig struct {
	FunctionCallingConfig wireFunctionCallingConfig `json:"functionCallingConfig"`
}

type wireFunctionCallingConfig struct {
	Mode string `json:"mode"`
}

type wireGenerationConfig struct {
	MaxOutputTokens int                 `json:"maxOutputTokens,omitempty"`
	Temperature     float64             `json:"temperature"`
	ThinkingConfig  *wireThinkingConfig `json:"thinkingConfig,omitempty"`
}

type wireThinkingConfig struct {
	ThinkingBudget int `json:"thinkingBudget"`
}

type generateContentResponse struct {
	Candidates    []wireCandidate    `json:"candidates"`
	UsageMetadata *wireUsageMetadata `json:"usageMetadata,omitempty"`
}

type wireCandidate struct {
	Content      *wireContent `json:"content,omitempty"`
	FinishReason string       `json:"finishReason,omitempty"`
}

type wireUsageMetadata struct {
	PromptTokenCount     int `json:"promptTokenCount"`
	CandidatesTokenCount int `json:"candidatesTokenCount"`
	TotalTokenCount      int `json:"totalTokenCount"`
}

// Generate sends a single text-only generateContent request with tools disabled
// and header-only x-goog-api-key authentication. Never logs prompt or output text.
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

	reqBody := generateContentRequest{
		SystemInstruction: &wireContent{
			Parts: []wirePart{{Text: systemInstruction}},
		},
		Contents: []wireContent{
			{
				Role:  "user",
				Parts: []wirePart{{Text: userPayload}},
			},
		},
		ToolConfig: wireToolConfig{
			FunctionCallingConfig: wireFunctionCallingConfig{Mode: "NONE"},
		},
		GenerationConfig: wireGenerationConfig{
			MaxOutputTokens: maxOutputTokens,
			Temperature:     0.2,
			ThinkingConfig:  &wireThinkingConfig{ThinkingBudget: 0},
		},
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
	httpReq.Header.Set("x-goog-api-key", apiKey)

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

	var parsed generateContentResponse
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return "", usage, replyrender.ErrProviderRequestFailed
	}

	if parsed.UsageMetadata != nil {
		usage.PromptTokens = parsed.UsageMetadata.PromptTokenCount
		usage.OutputTokens = parsed.UsageMetadata.CandidatesTokenCount
		usage.TotalTokens = parsed.UsageMetadata.TotalTokenCount
		if usage.TotalTokens == 0 {
			usage.TotalTokens = usage.PromptTokens + usage.OutputTokens
		}
		usage.EstimatedCostMicroUSD = replyrender.EstimateCostMicroUSD(usage.PromptTokens, usage.OutputTokens, a.pricing)
	}

	var b strings.Builder
	for _, cand := range parsed.Candidates {
		if cand.Content != nil {
			for _, part := range cand.Content.Parts {
				if len(part.FunctionCall) > 0 && string(bytes.TrimSpace(part.FunctionCall)) != "null" {
					return "", usage, replyrender.ErrUnexpectedToolCall
				}
				if len(part.ExecutableCode) > 0 && string(bytes.TrimSpace(part.ExecutableCode)) != "null" {
					return "", usage, replyrender.ErrUnexpectedToolCall
				}
			}
		}
		if reason := strings.TrimSpace(cand.FinishReason); reason != "" && reason != "STOP" {
			return "", usage, replyrender.ErrIncompleteOutput
		}
		if cand.Content == nil {
			continue
		}
		for _, part := range cand.Content.Parts {
			if part.Text != "" {
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(part.Text)
			}
		}
		// Only extract text from the first candidate after scanning for tool calls and finishReason.
		if b.Len() > 0 {
			break
		}
	}

	out := strings.TrimSpace(b.String())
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
