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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewVoiceListClient_ProductionPinningAndTransport(t *testing.T) {
	client, err := NewVoiceListClient(VoiceListClientConfig{
		CredentialLookup: StaticCredentialLookup("test-secret-key"),
	})
	if err != nil {
		t.Fatalf("NewVoiceListClient failed: %v", err)
	}
	if client.endpointURL.String() != DefaultVoicesEndpointURL {
		t.Fatalf("endpointURL = %q, want %q", client.endpointURL.String(), DefaultVoicesEndpointURL)
	}
	tr, ok := client.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.httpClient.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("expected Proxy to be nil on production VoiceListClient transport")
	}
	if client.httpClient.CheckRedirect == nil {
		t.Fatal("expected CheckRedirect to be configured on production VoiceListClient")
	}
}

func TestNewVoiceListClientForTest_EndpointValidation(t *testing.T) {
	// Custom endpoint without AllowInsecureLoopbackForTest fails closed.
	if _, err := NewVoiceListClientForTest(VoiceListClientConfig{
		CredentialLookup: StaticCredentialLookup("k"),
	}, VoiceListTestOptions{
		EndpointURL: "http://127.0.0.1:8080/v1beta/voices",
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig without AllowInsecureLoopbackForTest, got %v", err)
	}

	// Non-loopback non-canonical host is rejected even with AllowInsecureLoopbackForTest.
	for _, bad := range []string{
		"https://evil.example.com/v1beta/voices",
		"http://generativelanguage.googleapis.com/v1beta/voices",
		"https://user:pass@generativelanguage.googleapis.com/v1beta/voices",
		"https://generativelanguage.googleapis.com/v1beta/voices?key=secret",
		"https://generativelanguage.googleapis.com/v1beta/voices#frag",
		"http://127.0.0.1:8080/v1beta/voices?type=prebuilt",
	} {
		if _, err := NewVoiceListClientForTest(VoiceListClientConfig{
			CredentialLookup: StaticCredentialLookup("k"),
		}, VoiceListTestOptions{
			AllowInsecureLoopbackForTest: true,
			EndpointURL:                  bad,
		}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("EndpointURL=%q: got %v, want ErrInvalidConfig", bad, err)
		}
	}
}

func TestVoiceListClient_PaginationNormalizationAndHeaderAuth(t *testing.T) {
	const secretKey = "super-secret-gemini-key-xyz"

	var mu sync.Mutex
	var seenQueries []string
	var seenAuthHeaders []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenQueries = append(seenQueries, r.URL.RawQuery)
		seenAuthHeaders = append(seenAuthHeaders, r.Header.Get("x-goog-api-key"))
		mu.Unlock()

		// Credential must never be in URL/query.
		if strings.Contains(r.URL.RawQuery, "key=") || strings.Contains(r.URL.String(), secretKey) {
			t.Errorf("credential leaked into URL: %s", r.URL.String())
		}
		if r.URL.Query().Get("type") != "prebuilt" {
			t.Errorf("query type = %q, want prebuilt", r.URL.Query().Get("type"))
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("pageToken") {
		case "":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"voices": []map[string]any{
					{
						"name":          "voices/Aoede",
						"displayName":   "Aoede\x00\n",
						"description":   "Breezy,\t middle pitch",
						"languageCodes": []string{"en-US", "en-GB"},
						"ssmlGender":    "FEMALE",
					},
					{
						// Invalid voice ID must be skipped.
						"name":        "voices/<script>alert(1)</script>",
						"displayName": "Bad",
					},
					{
						// Duplicate on page 2 should be deduplicated.
						"voiceId":     "Puck",
						"displayName": "",
						"locale":      "en-US",
						"gender":      "MALE",
					},
				},
				"nextPageToken": "tok_page_2",
			})
		case "tok_page_2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"voices": []map[string]any{
					{
						"voiceId":     "Puck",
						"displayName": "Puck Duplicate",
					},
					{
						"name":        "Kore",
						"displayName": strings.Repeat("K", MaxVoiceDisplayNameLength+20),
						"description": strings.Repeat("D", MaxVoiceDescriptionLength+20),
						"locale":      strings.Repeat("L", MaxVoiceMetaFieldLength+10),
						"gender":      strings.Repeat("G", MaxVoiceMetaFieldLength+10),
					},
				},
			})
		default:
			http.Error(w, "unexpected token", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client, err := NewVoiceListClientForTest(VoiceListClientConfig{
		CredentialLookup: StaticCredentialLookup(secretKey),
	}, VoiceListTestOptions{
		AllowInsecureLoopbackForTest: true,
		AllowLoopbackDialForTest:     true,
		EndpointURL:                  srv.URL + "/v1beta/voices",
	})
	if err != nil {
		t.Fatalf("NewVoiceListClientForTest: %v", err)
	}

	voices, err := client.ListPrebuiltVoices(context.Background())
	if err != nil {
		t.Fatalf("ListPrebuiltVoices: %v", err)
	}
	if len(voices) != 3 {
		t.Fatalf("len(voices) = %d, want 3: %+v", len(voices), voices)
	}

	if voices[0].ID != "Aoede" || voices[0].DisplayName != "Aoede" || voices[0].Description != "Breezy, middle pitch" || voices[0].Locale != "en-US" || voices[0].Gender != "FEMALE" {
		t.Errorf("voices[0] = %+v, unexpected normalization", voices[0])
	}
	if voices[1].ID != "Puck" || voices[1].DisplayName != "Puck" || voices[1].Locale != "en-US" || voices[1].Gender != "MALE" {
		t.Errorf("voices[1] = %+v, unexpected normalization", voices[1])
	}
	if voices[2].ID != "Kore" ||
		len(voices[2].DisplayName) != MaxVoiceDisplayNameLength ||
		len(voices[2].Description) != MaxVoiceDescriptionLength ||
		len(voices[2].Locale) != MaxVoiceMetaFieldLength ||
		len(voices[2].Gender) != MaxVoiceMetaFieldLength {
		t.Errorf("voices[2] field bounds not enforced: %+v", voices[2])
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenAuthHeaders) != 2 || seenAuthHeaders[0] != secretKey || seenAuthHeaders[1] != secretKey {
		t.Fatalf("seenAuthHeaders = %v, want 2 requests with x-goog-api-key", seenAuthHeaders)
	}
	if len(seenQueries) != 2 {
		t.Fatalf("seenQueries = %v, want 2", seenQueries)
	}
}

func TestVoiceListClient_PaginationLoopGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"voices":        []map[string]any{{"name": "voices/Aoede"}},
			"nextPageToken": "repeating_token",
		})
	}))
	defer srv.Close()

	client, err := NewVoiceListClientForTest(VoiceListClientConfig{
		CredentialLookup: StaticCredentialLookup("k"),
	}, VoiceListTestOptions{
		AllowInsecureLoopbackForTest: true,
		AllowLoopbackDialForTest:     true,
		EndpointURL:                  srv.URL + "/v1beta/voices",
	})
	if err != nil {
		t.Fatalf("NewVoiceListClientForTest: %v", err)
	}

	if _, err := client.ListPrebuiltVoices(context.Background()); !errors.Is(err, ErrPaginationLoop) {
		t.Fatalf("ListPrebuiltVoices = %v, want ErrPaginationLoop", err)
	}
}

func TestVoiceListClient_MaxPagesAndInvalidPageToken(t *testing.T) {
	t.Run("max_pages", func(t *testing.T) {
		page := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"voices":        []map[string]any{{"name": "voices/Aoede"}},
				"nextPageToken": strings.Repeat("t", page),
			})
		}))
		defer srv.Close()

		client, err := NewVoiceListClientForTest(VoiceListClientConfig{
			CredentialLookup: StaticCredentialLookup("k"),
			MaxPages:         3,
		}, VoiceListTestOptions{
			AllowInsecureLoopbackForTest: true,
			AllowLoopbackDialForTest:     true,
			EndpointURL:                  srv.URL + "/v1beta/voices",
		})
		if err != nil {
			t.Fatalf("NewVoiceListClientForTest: %v", err)
		}
		if _, err := client.ListPrebuiltVoices(context.Background()); !errors.Is(err, ErrTooManyPages) {
			t.Fatalf("ListPrebuiltVoices = %v, want ErrTooManyPages", err)
		}
		if page != 3 {
			t.Fatalf("fetched %d pages, want 3", page)
		}
	})

	t.Run("oversized_and_control_char_token", func(t *testing.T) {
		for _, tok := range []string{
			strings.Repeat("x", DefaultVoicesMaxPageTokenBytes+1),
			"tok\r\nX-Injected: 1",
			"tok\x00bad",
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"voices":        []map[string]any{{"name": "voices/Aoede"}},
					"nextPageToken": tok,
				})
			}))
			client, err := NewVoiceListClientForTest(VoiceListClientConfig{
				CredentialLookup: StaticCredentialLookup("k"),
			}, VoiceListTestOptions{
				AllowInsecureLoopbackForTest: true,
				AllowLoopbackDialForTest:     true,
				EndpointURL:                  srv.URL + "/v1beta/voices",
			})
			if err != nil {
				srv.Close()
				t.Fatalf("NewVoiceListClientForTest: %v", err)
			}
			_, err = client.ListPrebuiltVoices(context.Background())
			srv.Close()
			if !errors.Is(err, ErrInvalidPageToken) {
				t.Errorf("token len=%d: got %v, want ErrInvalidPageToken", len(tok), err)
			}
		}
	})
}

func TestVoiceListClient_ResponseTooLargeAndMaxVoicesCap(t *testing.T) {
	t.Run("response_too_large", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"name":"voices/Aoede","description":"` + strings.Repeat("a", 2048) + `"}]}`))
		}))
		defer srv.Close()

		client, err := NewVoiceListClientForTest(VoiceListClientConfig{
			CredentialLookup: StaticCredentialLookup("k"),
			MaxResponseBytes: 512,
		}, VoiceListTestOptions{
			AllowInsecureLoopbackForTest: true,
			AllowLoopbackDialForTest:     true,
			EndpointURL:                  srv.URL + "/v1beta/voices",
		})
		if err != nil {
			t.Fatalf("NewVoiceListClientForTest: %v", err)
		}
		if _, err := client.ListPrebuiltVoices(context.Background()); !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("ListPrebuiltVoices = %v, want ErrResponseTooLarge", err)
		}
	})

	t.Run("max_voices_cap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"voices": []map[string]any{
					{"name": "voices/V1"},
					{"name": "voices/V2"},
					{"name": "voices/V3"},
					{"name": "voices/V4"},
				},
			})
		}))
		defer srv.Close()

		client, err := NewVoiceListClientForTest(VoiceListClientConfig{
			CredentialLookup: StaticCredentialLookup("k"),
			MaxVoices:        2,
		}, VoiceListTestOptions{
			AllowInsecureLoopbackForTest: true,
			AllowLoopbackDialForTest:     true,
			EndpointURL:                  srv.URL + "/v1beta/voices",
		})
		if err != nil {
			t.Fatalf("NewVoiceListClientForTest: %v", err)
		}
		voices, err := client.ListPrebuiltVoices(context.Background())
		if err != nil {
			t.Fatalf("ListPrebuiltVoices: %v", err)
		}
		if len(voices) != 2 {
			t.Fatalf("len(voices) = %d, want 2", len(voices))
		}
	})
}

func TestVoiceListClient_RedirectBlockedAndSanitizedErrors(t *testing.T) {
	const secretKey = "super-secret-redirect-key"
	redirectTargetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	client, err := NewVoiceListClientForTest(VoiceListClientConfig{
		CredentialLookup: StaticCredentialLookup(secretKey),
		Logger:           logger,
	}, VoiceListTestOptions{
		AllowInsecureLoopbackForTest: true,
		AllowLoopbackDialForTest:     true,
		EndpointURL:                  srv.URL + "/v1beta/voices",
	})
	if err != nil {
		t.Fatalf("NewVoiceListClientForTest: %v", err)
	}

	_, err = client.ListPrebuiltVoices(context.Background())
	if !errors.Is(err, ErrVoiceFetchFailed) {
		t.Fatalf("redirect error = %v, want ErrVoiceFetchFailed", err)
	}
	if redirectTargetHit {
		t.Fatal("redirect target was contacted; redirects must be blocked")
	}
	if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), target.URL) {
		t.Fatalf("sanitized error leaked internal details: %v", err)
	}
	if strings.Contains(logBuf.String(), secretKey) {
		t.Fatalf("log output leaked secret key: %s", logBuf.String())
	}
}

func TestVoiceListClient_UpstreamErrorSanitizedAndNoSecretLeak(t *testing.T) {
	const secretKey = "secret-key-no-leak-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"API key ` + secretKey + ` invalid for project internal-proj-999"}}`))
	}))
	defer srv.Close()

	client, err := NewVoiceListClientForTest(VoiceListClientConfig{
		CredentialLookup: StaticCredentialLookup(secretKey),
	}, VoiceListTestOptions{
		AllowInsecureLoopbackForTest: true,
		AllowLoopbackDialForTest:     true,
		EndpointURL:                  srv.URL + "/v1beta/voices",
	})
	if err != nil {
		t.Fatalf("NewVoiceListClientForTest: %v", err)
	}

	_, err = client.ListPrebuiltVoices(context.Background())
	if !errors.Is(err, ErrVoiceFetchFailed) {
		t.Fatalf("HTTP 403 error = %v, want ErrVoiceFetchFailed", err)
	}
	if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "internal-proj-999") {
		t.Fatalf("error leaked raw upstream body or secret: %v", err)
	}
}

func TestVoiceListClient_MissingCredentialsAndTimeouts(t *testing.T) {
	t.Run("missing_credentials", func(t *testing.T) {
		client, err := NewVoiceListClient(VoiceListClientConfig{
			CredentialLookup: func(context.Context) (string, error) {
				return "", errors.New("secret MY_PRIVATE_SECRET_REF not found")
			},
		})
		if err != nil {
			t.Fatalf("NewVoiceListClient: %v", err)
		}
		_, err = client.ListPrebuiltVoices(context.Background())
		if !errors.Is(err, ErrMissingCredentials) {
			t.Fatalf("err = %v, want ErrMissingCredentials", err)
		}
		if strings.Contains(err.Error(), "MY_PRIVATE_SECRET_REF") {
			t.Fatalf("error leaked secret ref name: %v", err)
		}
	})

	t.Run("per_request_timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(500 * time.Millisecond):
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		client, err := NewVoiceListClientForTest(VoiceListClientConfig{
			CredentialLookup:  StaticCredentialLookup("k"),
			PerRequestTimeout: 50 * time.Millisecond,
			TotalTimeout:      2 * time.Second,
		}, VoiceListTestOptions{
			AllowInsecureLoopbackForTest: true,
			AllowLoopbackDialForTest:     true,
			EndpointURL:                  srv.URL + "/v1beta/voices",
		})
		if err != nil {
			t.Fatalf("NewVoiceListClientForTest: %v", err)
		}
		if _, err := client.ListPrebuiltVoices(context.Background()); !errors.Is(err, ErrVoiceFetchFailed) {
			t.Fatalf("timeout err = %v, want ErrVoiceFetchFailed", err)
		}
	})
}

func TestVoiceListClient_DialTimeSSRFBlocking(t *testing.T) {
	blockedIPs := []string{
		"127.0.0.1",
		"169.254.169.254",
		"10.0.0.1",
		"192.168.1.10",
		"::1",
	}
	for _, rawIP := range blockedIPs {
		t.Run(rawIP, func(t *testing.T) {
			client, err := NewVoiceListClientForTest(VoiceListClientConfig{
				CredentialLookup: StaticCredentialLookup("k"),
			}, VoiceListTestOptions{
				Resolver: staticResolver{
					ips: []net.IPAddr{{IP: net.ParseIP(rawIP)}},
				},
			})
			if err != nil {
				t.Fatalf("NewVoiceListClientForTest: %v", err)
			}
			_, err = client.ListPrebuiltVoices(context.Background())
			if !errors.Is(err, ErrVoiceFetchFailed) {
				t.Fatalf("SSRF blocked IP %s: got %v, want ErrVoiceFetchFailed", rawIP, err)
			}
			// Internal SSRF/socket error text must not leak to callers.
			if strings.Contains(err.Error(), rawIP) {
				t.Fatalf("SSRF error leaked internal IP %s: %v", rawIP, err)
			}
		})
	}
}
