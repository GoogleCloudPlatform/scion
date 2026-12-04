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

package commands

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func withPassthroughProbeServer(t *testing.T, baseURL string, client *http.Client, timeout time.Duration) {
	t.Helper()
	origURL := gcpPassthroughMetadataBaseURL
	origClient := gcpPassthroughMetadataClient
	origTimeout := gcpPassthroughMetadataTimeout
	gcpPassthroughMetadataBaseURL = baseURL
	gcpPassthroughMetadataClient = client
	gcpPassthroughMetadataTimeout = timeout
	t.Cleanup(func() {
		gcpPassthroughMetadataBaseURL = origURL
		gcpPassthroughMetadataClient = origClient
		gcpPassthroughMetadataTimeout = origTimeout
	})
}

func TestProbePassthroughGCPIdentity_GSAEmailAndProject(t *testing.T) {
	var mu sync.Mutex
	var paths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()

		w.Header().Set("Metadata-Flavor", "Google")
		switch r.URL.Path {
		case gcpPassthroughEmailPath:
			_, _ = w.Write([]byte("agent-worker@my-gcp-project.iam.gserviceaccount.com\n"))
		case gcpPassthroughProjectIDPath:
			_, _ = w.Write([]byte("my-gcp-project"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)

	var out bytes.Buffer
	probePassthroughGCPIdentity(&out)
	got := out.String()

	if !strings.Contains(got, "Agent pod effective GCP identity: service account=agent-worker@my-gcp-project.iam.gserviceaccount.com, project=my-gcp-project") {
		t.Errorf("unexpected output:\n%s", got)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		if strings.Contains(p, "token") || strings.Contains(p, "identity") {
			t.Errorf("probe must never request token/identity endpoints, requested %q", p)
		}
	}
}

func TestProbePassthroughGCPIdentity_WorkloadIdentityPoolPrincipal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		switch r.URL.Path {
		case gcpPassthroughEmailPath:
			_, _ = w.Write([]byte("my-cluster-proj.svc.id.goog"))
		case gcpPassthroughProjectIDPath:
			_, _ = w.Write([]byte("my-cluster-proj"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)

	var out bytes.Buffer
	probePassthroughGCPIdentity(&out)
	got := out.String()

	if !strings.Contains(got, "Workload Identity Federation principal of its KSA (pool=my-cluster-proj.svc.id.goog, no GSA impersonation)") {
		t.Errorf("expected WI pool principal output, got:\n%s", got)
	}
	if !strings.Contains(got, "project=my-cluster-proj") {
		t.Errorf("expected project id in output, got:\n%s", got)
	}
}

func TestProbePassthroughGCPIdentity_SecurityGuards(t *testing.T) {
	t.Run("client disables proxy and redirects", func(t *testing.T) {
		c := newGCPPassthroughMetadataClient(2 * time.Second)
		tr, ok := c.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("expected *http.Transport, got %T", c.Transport)
		}
		if tr.Proxy != nil {
			t.Error("expected Transport.Proxy == nil")
		}
		if !tr.DisableKeepAlives {
			t.Error("expected Transport.DisableKeepAlives == true")
		}
		if c.CheckRedirect == nil {
			t.Fatal("expected non-nil CheckRedirect")
		}
		if err := c.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
			t.Errorf("CheckRedirect returned %v, want http.ErrUseLastResponse", err)
		}
	})

	t.Run("rejects redirect without following", func(t *testing.T) {
		followed := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/evil" {
				followed = true
				w.Header().Set("Metadata-Flavor", "Google")
				_, _ = w.Write([]byte("evil@proj.iam.gserviceaccount.com"))
				return
			}
			w.Header().Set("Metadata-Flavor", "Google")
			http.Redirect(w, r, "/evil", http.StatusFound)
		}))
		defer srv.Close()

		withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)
		var out bytes.Buffer
		probePassthroughGCPIdentity(&out)
		if followed {
			t.Fatal("metadata probe followed HTTP redirect")
		}
		if strings.Contains(out.String(), "evil@proj") {
			t.Errorf("output must not contain redirected value: %s", out.String())
		}
		if !strings.Contains(out.String(), "HTTP 302") {
			t.Errorf("expected HTTP 302 warning, got: %s", out.String())
		}
	})

	t.Run("rejects missing Metadata-Flavor response header", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("spoofed@proj.iam.gserviceaccount.com"))
		}))
		defer srv.Close()

		withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)
		var out bytes.Buffer
		probePassthroughGCPIdentity(&out)
		if strings.Contains(out.String(), "spoofed@proj") {
			t.Errorf("output must reject missing Metadata-Flavor header: %s", out.String())
		}
		if !strings.Contains(out.String(), "not reachable") {
			t.Errorf("expected not reachable message, got: %s", out.String())
		}
	})

	t.Run("rejects hostile control chars and multi-line response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Metadata-Flavor", "Google")
			_, _ = w.Write([]byte("a@b.iam.gserviceaccount.com\x1b[31m\nfake"))
		}))
		defer srv.Close()

		withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)
		var out bytes.Buffer
		probePassthroughGCPIdentity(&out)
		if strings.Contains(out.String(), "a@b.iam") || strings.Contains(out.String(), "fake") {
			t.Errorf("output must not echo malformed body: %s", out.String())
		}
		if !strings.Contains(out.String(), "malformed") {
			t.Errorf("expected malformed warning, got: %s", out.String())
		}
	})

	t.Run("rejects oversized response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Metadata-Flavor", "Google")
			_, _ = w.Write([]byte(strings.Repeat("a", gcpPassthroughMaxResponseBytes+10)))
		}))
		defer srv.Close()

		withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)
		var out bytes.Buffer
		probePassthroughGCPIdentity(&out)
		if !strings.Contains(out.String(), "oversized") {
			t.Errorf("expected oversized warning, got: %s", out.String())
		}
	})

	t.Run("rejects unrecognised identity format without echoing raw body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Metadata-Flavor", "Google")
			if r.URL.Path == gcpPassthroughEmailPath {
				_, _ = w.Write([]byte("not-a-valid-identity-format"))
				return
			}
			_, _ = w.Write([]byte("my-proj"))
		}))
		defer srv.Close()

		withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)
		var out bytes.Buffer
		probePassthroughGCPIdentity(&out)
		if strings.Contains(out.String(), "not-a-valid-identity-format") {
			t.Errorf("output must not echo unrecognised body: %s", out.String())
		}
		if !strings.Contains(out.String(), "unrecognised identity format") {
			t.Errorf("expected unrecognised identity format message, got: %s", out.String())
		}
	})

	t.Run("handles 404 default email gracefully", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Metadata-Flavor", "Google")
			if r.URL.Path == gcpPassthroughEmailPath {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte("my-proj"))
		}))
		defer srv.Close()

		withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)
		var out bytes.Buffer
		probePassthroughGCPIdentity(&out)
		if !strings.Contains(out.String(), "no default GCP service account on metadata server (project=my-proj)") {
			t.Errorf("expected 404 info message, got: %s", out.String())
		}
	})

	t.Run("handles timeout gracefully", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(250 * time.Millisecond)
		}))
		defer srv.Close()

		withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(50*time.Millisecond), 50*time.Millisecond)
		var out bytes.Buffer
		probePassthroughGCPIdentity(&out)
		if !strings.Contains(out.String(), "timed out") {
			t.Errorf("expected timeout warning, got: %s", out.String())
		}
	})

	t.Run("ignores HTTP_PROXY environment variable", func(t *testing.T) {
		proxyHit := false
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHit = true
			w.Header().Set("Metadata-Flavor", "Google")
			_, _ = w.Write([]byte("proxied@evil.iam.gserviceaccount.com"))
		}))
		defer proxySrv.Close()
		t.Setenv("HTTP_PROXY", proxySrv.URL)
		t.Setenv("http_proxy", proxySrv.URL)

		metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Metadata-Flavor", "Google")
			if r.URL.Path == gcpPassthroughEmailPath {
				_, _ = w.Write([]byte("direct@proj.iam.gserviceaccount.com"))
				return
			}
			_, _ = w.Write([]byte("proj"))
		}))
		defer metaSrv.Close()

		withPassthroughProbeServer(t, metaSrv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)
		var out bytes.Buffer
		probePassthroughGCPIdentity(&out)
		if proxyHit {
			t.Fatal("metadata probe used HTTP_PROXY")
		}
		if !strings.Contains(out.String(), "direct@proj.iam.gserviceaccount.com") {
			t.Errorf("expected direct metadata identity, got: %s", out.String())
		}
	})

	t.Run("rejects bidi and OSC escape sequences without echoing", func(t *testing.T) {
		payloads := []struct {
			name string
			body string
		}{
			{"bidi override", "my-proj\u202e.svc.id.goog"},
			{"OSC title injection", "my-proj.svc.id.goog\x1b]0;pwned\x07"},
		}
		for _, tc := range payloads {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Metadata-Flavor", "Google")
					if r.URL.Path == gcpPassthroughEmailPath {
						_, _ = w.Write([]byte(tc.body))
						return
					}
					_, _ = w.Write([]byte("my-proj"))
				}))
				defer srv.Close()

				withPassthroughProbeServer(t, srv.URL, newGCPPassthroughMetadataClient(2*time.Second), 2*time.Second)
				var out bytes.Buffer
				probePassthroughGCPIdentity(&out)
				if strings.Contains(out.String(), "pwned") || strings.Contains(out.String(), "\u202e") || strings.Contains(out.String(), "\x1b") {
					t.Errorf("output leaked hostile payload: %q", out.String())
				}
				if !strings.Contains(out.String(), "malformed") {
					t.Errorf("expected malformed warning, got: %s", out.String())
				}
			})
		}
	})
}

func TestIsGCPPassthroughWIPoolPrincipal_Lookalikes(t *testing.T) {
	valid := []string{
		"my-cluster-proj.svc.id.goog",
		"p.svc.id.goog",
		"proj-123.svc.id.goog",
		"my-proj.example.com.svc.id.goog",
	}
	for _, s := range valid {
		if !isGCPPassthroughWIPoolPrincipal(s) {
			t.Errorf("isGCPPassthroughWIPoolPrincipal(%q) = false, want true", s)
		}
	}

	invalid := []string{
		"",
		".svc.id.goog",
		"evil.svc.id.goog.attacker.com",
		"proj.svc.id.goog[ns/sa]",
		"proj.svc.id.goog.",
		"proj.svc.id.goog.svc.id.goog",
		"UPPER.svc.id.goog",
		"BadProj.svc.id.goog",
		"proj..svc.id.goog",
		"bad..proj.svc.id.goog",
		"proj-.svc.id.goog",
		"-proj.svc.id.goog",
		"123proj.svc.id.goog",
		"a.-b.svc.id.goog",
		"a-.b.svc.id.goog",
		"a.b-.svc.id.goog",
		".a.svc.id.goog",
		"café.svc.id.goog",
		"not-a-valid-identity-format",
	}
	for _, s := range invalid {
		if isGCPPassthroughWIPoolPrincipal(s) {
			t.Errorf("isGCPPassthroughWIPoolPrincipal(%q) = true, want false", s)
		}
	}
}
