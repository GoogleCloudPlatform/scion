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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestResolveHubPublicURL(t *testing.T) {
	const fallback = "http://host.docker.internal:8080/"

	t.Run("prefers_advertised_public_url", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/api/v1/auth/me", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"u1","hubPublicUrl":"https://public.scion.example.com/"}`))
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		assert.Equal(t, "https://public.scion.example.com", resolveHubPublicURL(context.Background(), c, fallback))
	})

	t.Run("falls_back_when_field_absent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"u1"}`))
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		assert.Equal(t, "http://host.docker.internal:8080", resolveHubPublicURL(context.Background(), c, fallback))
	})

	t.Run("falls_back_on_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		assert.Equal(t, "http://host.docker.internal:8080", resolveHubPublicURL(context.Background(), c, fallback))
	})

	t.Run("falls_back_on_invalid_scheme", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"u1","hubPublicUrl":"javascript:alert(1)"}`))
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		assert.Equal(t, "http://host.docker.internal:8080", resolveHubPublicURL(context.Background(), c, fallback))
	})

	t.Run("nil_client_returns_trimmed_fallback", func(t *testing.T) {
		assert.Equal(t, "http://host.docker.internal:8080", resolveHubPublicURL(context.Background(), nil, fallback))
	})

	t.Run("falls_back_on_non_origin_url", func(t *testing.T) {
		cases := []struct {
			name string
			url  string
		}{
			{name: "userinfo", url: "https://user:pass@public.scion.example.com"},
			{name: "path", url: "https://public.scion.example.com/sub"},
			{name: "query", url: "https://public.scion.example.com?next=1"},
			{name: "fragment", url: "https://public.scion.example.com/#frag"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "hubPublicUrl": tc.url})
				}))
				defer srv.Close()

				c, err := hubclient.New(srv.URL)
				require.NoError(t, err)
				assert.Equal(t, "http://host.docker.internal:8080", resolveHubPublicURL(context.Background(), c, fallback))
			})
		}
	})
}

func TestIsHTTPOrigin(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "https_origin", raw: "https://public.scion.example.com", want: true},
		{name: "https_origin_trailing_slash", raw: "https://public.scion.example.com/", want: true},
		{name: "https_origin_with_port", raw: "https://public.scion.example.com:8443", want: true},
		{name: "https_origin_with_port_and_trailing_slash", raw: "https://public.scion.example.com:8443/", want: true},
		{name: "http_localhost_with_port", raw: "http://localhost:8080", want: true},
		{name: "http_ipv4_with_port", raw: "http://127.0.0.1:8080/", want: true},
		{name: "http_ipv6_with_port", raw: "http://[::1]:8080", want: true},
		{name: "empty", raw: "", want: false},
		{name: "javascript_scheme", raw: "javascript:alert(1)", want: false},
		{name: "file_scheme", raw: "file:///etc/hosts", want: false},
		{name: "ftp_scheme", raw: "ftp://public.scion.example.com", want: false},
		{name: "userinfo_with_password", raw: "https://user:pass@public.scion.example.com", want: false},
		{name: "userinfo_only", raw: "https://user@public.scion.example.com", want: false},
		{name: "non_root_path", raw: "https://public.scion.example.com/sub", want: false},
		{name: "double_trailing_slash", raw: "https://public.scion.example.com//", want: false},
		{name: "query_param", raw: "https://public.scion.example.com?next=1", want: false},
		{name: "empty_query", raw: "https://public.scion.example.com?", want: false},
		{name: "fragment", raw: "https://public.scion.example.com#frag", want: false},
		{name: "empty_fragment", raw: "https://public.scion.example.com/#", want: false},
		{name: "c1_csi_control", raw: "https://public.scion.example.com/\u009b31m", want: false},
		{name: "c1_osc_control", raw: "https://public.scion.example.com/\u009d8;;https://other.example.com\u009c", want: false},
		{name: "bidi_override_in_path", raw: "https://public.scion.example.com/\u202eexample", want: false},
		{name: "bidi_override_in_host", raw: "https://\u202epublic.scion.example.com", want: false},
		{name: "non_ascii_host", raw: "https://b\u00fccher.example.com", want: false},
		{name: "c0_escape", raw: "https://public.scion.example.com/\x1b[31m", want: false},
		{name: "port_zero", raw: "https://public.scion.example.com:0", want: false},
		{name: "port_out_of_range", raw: "https://public.scion.example.com:70000", want: false},
		{name: "empty_port", raw: "https://public.scion.example.com:", want: false},
		{name: "ipv6_zone", raw: "http://[fe80::1%25eth0]:8080", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isHTTPOrigin(tc.raw))
		})
	}
}

func TestConversationLink_UsesHubPublicURLAndFallback(t *testing.T) {
	const (
		convID         = "11111111-1111-4111-8111-111111111111"
		msgID          = "33333333-3333-4333-8333-333333333333"
		internalHubURL = "http://host.docker.internal:8080"
		publicHubURL   = "https://public.scion.example.com"
	)
	projID := "proj-alpha"

	newServer := func(advertisedPublicURL string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/auth/me":
				resp := map[string]any{"id": "u1", "role": "member"}
				if advertisedPublicURL != "" {
					resp["hubPublicUrl"] = advertisedPublicURL
				}
				_ = json.NewEncoder(w).Encode(resp)
			case "/api/v1/conversations/" + convID:
				_ = json.NewEncoder(w).Encode(hubclient.ConversationDetail{
					Conversation: store.Conversation{
						ID:          convID,
						Kind:        "group",
						Surface:     "native",
						ProjectID:   &projID,
						ExternalRef: "thread:proj-alpha:topic-release",
					},
				})
			case "/api/v1/conversations/" + convID + "/messages/" + msgID:
				_ = json.NewEncoder(w).Encode(store.Message{
					ID:             msgID,
					ConversationID: convID,
					Msg:            "hello",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}

	t.Run("advertised_public_url_overrides_cli_endpoint", func(t *testing.T) {
		srv := newServer(publicHubURL + "/")
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var textOut bytes.Buffer
		require.NoError(t, executeConversationLink(context.Background(), c, "", internalHubURL, "conv:"+convID, "", false, &textOut))
		assert.Equal(t, publicHubURL+"/chat/space/proj-alpha/thread/topic-release\n", textOut.String())

		var jsonOut bytes.Buffer
		require.NoError(t, executeConversationLink(context.Background(), c, "", internalHubURL, "conv:"+convID, msgID, true, &jsonOut))
		var got conversationLinkResult
		require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &got))
		assert.Equal(t, publicHubURL+"/chat/space/proj-alpha/thread/topic-release#msg-"+msgID, got.URL)
		assert.Equal(t, publicHubURL, got.HubPublicURL)
	})

	t.Run("absent_public_url_falls_back_to_cli_endpoint", func(t *testing.T) {
		srv := newServer("")
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var out bytes.Buffer
		require.NoError(t, executeConversationLink(context.Background(), c, "", internalHubURL, "conv:"+convID, "", false, &out))
		assert.Equal(t, internalHubURL+"/chat/space/proj-alpha/thread/topic-release\n", out.String())
	})
}

func TestArtifactPublish_UsesHubPublicURLAndFallback(t *testing.T) {
	const (
		internalHubURL = "http://host.docker.internal:8080"
		publicHubURL   = "https://public.scion.example.com"
	)
	body := []byte("# Design\n")

	resetFlags := func(t *testing.T) {
		t.Helper()
		origExpires := artifactPublishExpiresIn
		origTitle, origKey, origNote, origEntry, origReview, origOf := artifactPublishTitle, artifactPublishKey, artifactPublishNote, artifactPublishEntry, artifactPublishReview, artifactPublishOf
		t.Cleanup(func() {
			artifactPublishExpiresIn = origExpires
			artifactPublishTitle, artifactPublishKey, artifactPublishNote, artifactPublishEntry, artifactPublishReview, artifactPublishOf = origTitle, origKey, origNote, origEntry, origReview, origOf
		})
		artifactPublishTitle, artifactPublishKey, artifactPublishNote, artifactPublishEntry, artifactPublishReview, artifactPublishOf, artifactPublishExpiresIn = "", "", "", "", "", "", ""
	}

	newServer := func(advertisedPublicURL string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/auth/me":
				resp := map[string]any{"id": "u1", "role": "member"}
				if advertisedPublicURL != "" {
					resp["hubPublicUrl"] = advertisedPublicURL
				}
				_ = json.NewEncoder(w).Encode(resp)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(hubclient.ArtifactResponse{
					Artifact: hubclient.Artifact{ID: testArtifactID, ScopeRef: "proj-1", CurrentSeq: 1, Title: "design.md"},
					Version:  &hubclient.ArtifactVersion{Seq: 1, EntryPath: "design.md"},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}

	t.Run("advertised_public_url_overrides_cli_endpoint", func(t *testing.T) {
		resetFlags(t)
		srv := newServer(publicHubURL + "/")
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		file := filepath.Join(t.TempDir(), "design.md")
		require.NoError(t, os.WriteFile(file, body, 0o644))

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetContext(context.Background())

		settings := &config.Settings{Hub: &config.HubClientConfig{ProjectID: "proj-1"}}
		require.NoError(t, publishArtifactCmd(cmd, settings, c, internalHubURL, file))
		assert.Equal(t,
			"scion://artifact/"+testArtifactID+"  (v1)\n"+publicHubURL+"/projects/proj-1/artifacts/"+testArtifactID+"\n",
			out.String(),
		)
	})

	t.Run("absent_public_url_falls_back_to_cli_endpoint", func(t *testing.T) {
		resetFlags(t)
		srv := newServer("")
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		file := filepath.Join(t.TempDir(), "design.md")
		require.NoError(t, os.WriteFile(file, body, 0o644))

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetContext(context.Background())

		settings := &config.Settings{Hub: &config.HubClientConfig{ProjectID: "proj-1"}}
		require.NoError(t, publishArtifactCmd(cmd, settings, c, internalHubURL, file))
		assert.Equal(t,
			"scion://artifact/"+testArtifactID+"  (v1)\n"+internalHubURL+"/projects/proj-1/artifacts/"+testArtifactID+"\n",
			out.String(),
		)
	})
}
