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

package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	if _, err := NewAdapter(Config{Model: "gpt-4.1-mini"}); !errors.Is(err, replyrender.ErrMissingCredentials) {
		t.Fatalf("nil credential err = %v, want ErrMissingCredentials", err)
	}

	// Reject embedded userinfo, query params, and non-HTTPS production endpoints.
	for _, badURL := range []string{
		"https://user:pass@api.openai.com",
		"https://api.openai.com?key=secret",
		"http://api.openai.com",
		"http://127.0.0.1:8080",
	} {
		if _, err := NewAdapter(Config{
			Model:            "gpt-4.1-mini",
			EndpointBase:     badURL,
			CredentialLookup: staticKey("test-key"),
		}); !errors.Is(err, replyrender.ErrInvalidConfig) {
			t.Errorf("EndpointBase=%q err = %v, want ErrInvalidConfig", badURL, err)
		}
	}
}

func TestAdapter_Generate_Conformance(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	var rawBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		rawBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"output": [{
				"type": "message",
				"content": [{"type": "output_text", "text": "The coordinator says no agents are waiting for cleanup, though patio scheduler still needs a manual check."}]
			}],
			"usage": {"input_tokens": 150, "output_tokens": 25, "total_tokens": 175}
		}`))
	}))
	defer srv.Close()

	adapter, err := NewAdapter(Config{
		Model:                        "gpt-4.1-mini",
		EndpointBase:                 srv.URL,
		CredentialLookup:             staticKey("dedicated-openai-text-key"),
		Pricing:                      replyrender.ModelPricing{InputUSDPer1M: 0.40, OutputUSDPer1M: 1.60},
		AllowInsecureLoopbackForTest: true,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	text, usage, err := adapter.Generate(context.Background(), "sys-inst", `{"linked_question":"status?"}`, 160)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if gotPath != "/v1/responses" {
		t.Errorf("path = %q, want /v1/responses", gotPath)
	}
	if gotQuery != "" {
		t.Errorf("query = %q, want empty", gotQuery)
	}
	if gotAuth != "Bearer dedicated-openai-text-key" {
		t.Errorf("Authorization = %q, want Bearer dedicated-openai-text-key", gotAuth)
	}

	var reqMap map[string]any
	if err := json.Unmarshal(rawBody, &reqMap); err != nil {
		t.Fatalf("unmarshal req: %v", err)
	}
	if reqMap["store"] != false {
		t.Errorf("store = %v, want false", reqMap["store"])
	}
	if reqMap["tool_choice"] != "none" {
		t.Errorf("tool_choice = %v, want none", reqMap["tool_choice"])
	}
	tools, ok := reqMap["tools"].([]any)
	if !ok || len(tools) != 0 {
		t.Errorf("tools = %#v, want empty array []", reqMap["tools"])
	}
	if !strings.Contains(text, "patio scheduler") {
		t.Errorf("unexpected text: %q", text)
	}
	if usage.Provider != "openai" || usage.Model != "gpt-4.1-mini" || usage.PromptTokens != 150 || usage.OutputTokens != 25 || usage.TotalTokens != 175 {
		t.Errorf("unexpected usage: %+v", usage)
	}
	// 150*0.40 + 25*1.60 = 60 + 40 = 100 micro-USD
	if usage.EstimatedCostMicroUSD != 100 {
		t.Errorf("EstimatedCostMicroUSD = %d, want 100", usage.EstimatedCostMicroUSD)
	}
}

func TestAdapter_Generate_RejectsToolCallRedirectOversizeAndErrors(t *testing.T) {
	t.Run("rejects_function_call", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"output":[{"type":"function_call","name":"read_context","arguments":"{}"}]}`))
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gpt-4.1-mini", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		if _, _, err := a.Generate(context.Background(), "s", "u", 160); !errors.Is(err, replyrender.ErrUnexpectedToolCall) {
			t.Fatalf("err = %v, want ErrUnexpectedToolCall", err)
		}
	})

	t.Run("blocks_redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com/other", http.StatusFound)
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gpt-4.1-mini", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		if _, _, err := a.Generate(context.Background(), "s", "u", 160); !errors.Is(err, replyrender.ErrProviderRequestFailed) {
			t.Fatalf("err = %v, want ErrProviderRequestFailed", err)
		}
	})

	t.Run("caps_response_size", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("a", int(DefaultMaxResponseBytes)+10)))
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gpt-4.1-mini", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		if _, _, err := a.Generate(context.Background(), "s", "u", 160); !errors.Is(err, replyrender.ErrResponseTooLarge) {
			t.Fatalf("err = %v, want ErrResponseTooLarge", err)
		}
	})

	t.Run("empty_credential_at_call_time", func(t *testing.T) {
		a, _ := NewAdapter(Config{Model: "gpt-4.1-mini", EndpointBase: "https://api.openai.com", CredentialLookup: staticKey("   ")})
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

		a, _ := NewAdapter(Config{Model: "gpt-4.1-mini", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if _, _, err := a.Generate(ctx, "s", "u", 160); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("rejects_incomplete_or_non_completed_status", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{
				name: "incomplete_max_output_tokens",
				body: `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","content":[{"type":"output_text","text":"The coordinator says no agents are waiting"}]}]}`,
			},
			{
				name: "failed_status",
				body: `{"status":"failed","output":[{"type":"message","content":[{"type":"output_text","text":"The coordinator says no agents"}]}]}`,
			},
			{
				name: "non_null_incomplete_details_without_status",
				body: `{"incomplete_details":{"reason":"content_filter"},"output":[{"type":"message","content":[{"type":"output_text","text":"The coordinator says no agents"}]}]}`,
			},
		}
		for _, tc := range cases {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			a, _ := NewAdapter(Config{Model: "gpt-4.1-mini", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
			_, _, err := a.Generate(context.Background(), "s", "u", 160)
			srv.Close()
			if !errors.Is(err, replyrender.ErrIncompleteOutput) {
				t.Errorf("%s: err = %v, want ErrIncompleteOutput", tc.name, err)
			}
		}
	})

	t.Run("accepts_completed_status_with_null_incomplete_details", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"completed","incomplete_details":null,"output":[{"type":"message","content":[{"type":"output_text","text":"The coordinator says all clear."}]}]}`))
		}))
		defer srv.Close()

		a, _ := NewAdapter(Config{Model: "gpt-4.1-mini", EndpointBase: srv.URL, CredentialLookup: staticKey("k"), AllowInsecureLoopbackForTest: true})
		got, _, err := a.Generate(context.Background(), "s", "u", 160)
		if err != nil || got != "The coordinator says all clear." {
			t.Fatalf("got=(%q, %v), want normal completed response", got, err)
		}
	})
}
