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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

func staticKey(k string) CredentialLookup {
	return func(context.Context) (string, error) { return k, nil }
}

func TestNewAdapter_StrictConfigIsolation(t *testing.T) {
	// No default model: empty model must fail closed.
	if _, err := NewAdapter(Config{CredentialLookup: staticKey("test-key")}); !errors.Is(err, replyrender.ErrInvalidConfig) {
		t.Fatalf("empty model err = %v, want ErrInvalidConfig", err)
	}

	// No credential fallback: nil lookup must fail closed.
	if _, err := NewAdapter(Config{Model: "gemini-2.5-flash-lite"}); !errors.Is(err, replyrender.ErrMissingCredentials) {
		t.Fatalf("nil credential err = %v, want ErrMissingCredentials", err)
	}

	// Reject embedded userinfo, query keys, and non-HTTPS production endpoints.
	for _, badURL := range []string{
		"https://user:pass@generativelanguage.googleapis.com",
		"https://generativelanguage.googleapis.com?key=secret",
		"http://generativelanguage.googleapis.com",
		"http://127.0.0.1:8080", // loopback rejected without AllowInsecureLoopbackForTest
	} {
		if _, err := NewAdapter(Config{
			Model:            "gemini-2.5-flash-lite",
			EndpointBase:     badURL,
			CredentialLookup: staticKey("test-key"),
		}); !errors.Is(err, replyrender.ErrInvalidConfig) {
			t.Errorf("EndpointBase=%q err = %v, want ErrInvalidConfig", badURL, err)
		}
	}
}

func TestAdapter_Generate_Conformance(t *testing.T) {
	var gotPath, gotQuery, gotAPIKey string
	var gotReq generateContentRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAPIKey = r.Header.Get("x-goog-api-key")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode req: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [{"content": {"role": "model", "parts": [{"text": "The coordinator says no agents are waiting for cleanup, though patio scheduler still needs a manual check."}]}}],
			"usageMetadata": {"promptTokenCount": 140, "candidatesTokenCount": 24, "totalTokenCount": 164}
		}`))
	}))
	defer srv.Close()

	adapter, err := NewAdapter(Config{
		Model:                        "gemini-2.5-flash-lite",
		EndpointBase:                 srv.URL,
		CredentialLookup:             staticKey("dedicated-text-key"),
		Pricing:                      replyrender.ModelPricing{InputUSDPer1M: 0.10, OutputUSDPer1M: 0.40},
		AllowInsecureLoopbackForTest: true,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	text, usage, err := adapter.Generate(context.Background(), "sys-inst", `{"linked_question":"status?"}`, 160)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if gotPath != "/v1beta/models/gemini-2.5-flash-lite:generateContent" {
		t.Errorf("path = %q", gotPath)
	}
	if gotQuery != "" {
		t.Errorf("query = %q, want empty (no ?key=)", gotQuery)
	}
	if gotAPIKey != "dedicated-text-key" {
		t.Errorf("x-goog-api-key = %q, want dedicated-text-key", gotAPIKey)
	}
	if gotReq.ToolConfig.FunctionCallingConfig.Mode != "NONE" {
		t.Errorf("toolConfig mode = %q, want NONE", gotReq.ToolConfig.FunctionCallingConfig.Mode)
	}
	if gotReq.GenerationConfig.MaxOutputTokens != 160 {
		t.Errorf("maxOutputTokens = %d, want 160", gotReq.GenerationConfig.MaxOutputTokens)
	}
	if gotReq.GenerationConfig.ThinkingConfig == nil || gotReq.GenerationConfig.ThinkingConfig.ThinkingBudget != 0 {
		t.Errorf("thinkingConfig = %+v, want thinkingBudget=0", gotReq.GenerationConfig.ThinkingConfig)
	}
	if !strings.Contains(text, "patio scheduler") {
		t.Errorf("unexpected text: %q", text)
	}
	if usage.Provider != "gemini" || usage.Model != "gemini-2.5-flash-lite" || usage.PromptTokens != 140 || usage.OutputTokens != 24 || usage.TotalTokens != 164 {
		t.Errorf("unexpected usage: %+v", usage)
	}
	// 140*0.10 + 24*0.40 = 14 + 9.6 = 23.6 -> 24 micro-USD
	if usage.EstimatedCostMicroUSD != 24 {
		t.Errorf("EstimatedCostMicroUSD = %d, want 24", usage.EstimatedCostMicroUSD)
	}
}

func TestAdapter_Generate_RejectsToolCallRedirectOversizeAndErrors(t *testing.T) {
	t.Run("rejects_function_call", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read_context","args":{}}}]}}]}`))
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gemini-2.5-flash-lite", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		if _, _, err := a.Generate(context.Background(), "s", "u", 160); !errors.Is(err, replyrender.ErrUnexpectedToolCall) {
			t.Fatalf("err = %v, want ErrUnexpectedToolCall", err)
		}
	})

	t.Run("blocks_redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com/other", http.StatusFound)
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gemini-2.5-flash-lite", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		if _, _, err := a.Generate(context.Background(), "s", "u", 160); !errors.Is(err, replyrender.ErrProviderRequestFailed) {
			t.Fatalf("err = %v, want ErrProviderRequestFailed", err)
		}
	})

	t.Run("caps_response_size", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("a", int(DefaultMaxResponseBytes)+10)))
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gemini-2.5-flash-lite", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		if _, _, err := a.Generate(context.Background(), "s", "u", 160); !errors.Is(err, replyrender.ErrResponseTooLarge) {
			t.Fatalf("err = %v, want ErrResponseTooLarge", err)
		}
	})

	t.Run("empty_credential_at_call_time", func(t *testing.T) {
		a, _ := NewAdapter(Config{Model: "gemini-2.5-flash-lite", EndpointBase: "https://generativelanguage.googleapis.com", CredentialLookup: staticKey("   ")})
		if _, _, err := a.Generate(context.Background(), "s", "u", 160); !errors.Is(err, replyrender.ErrMissingCredentials) {
			t.Fatalf("err = %v, want ErrMissingCredentials", err)
		}
	})

	t.Run("honors_context_timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gemini-2.5-flash-lite", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if _, _, err := a.Generate(ctx, "s", "u", 160); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("rejects_truncated_finish_reason", func(t *testing.T) {
		for _, reason := range []string{"MAX_TOKENS", "SAFETY", "RECITATION"} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"` + reason + `","content":{"role":"model","parts":[{"text":"The coordinator says no agents are waiting"}]}}]}`))
			}))
			a, _ := NewAdapter(Config{Model: "gemini-2.5-flash-lite", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
			_, _, err := a.Generate(context.Background(), "s", "u", 160)
			srv.Close()
			if !errors.Is(err, replyrender.ErrIncompleteOutput) {
				t.Errorf("finishReason=%s err = %v, want ErrIncompleteOutput", reason, err)
			}
		}
	})

	t.Run("accepts_stop_finish_reason", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"The coordinator says all clear."}]}}]}`))
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gemini-2.5-flash-lite", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		got, _, err := a.Generate(context.Background(), "s", "u", 160)
		if err != nil || got != "The coordinator says all clear." {
			t.Fatalf("got=(%q, %v), want normal STOP completion", got, err)
		}
	})
}
