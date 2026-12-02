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

package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
)

func TestPhase5_BrokerSkillInstall_CredentialsAndRefs(t *testing.T) {
	const (
		shaMain    = "1111111111111111111111111111111111111111"
		shaSlashed = "2222222222222222222222222222222222222222"
		shaTag     = "3333333333333333333333333333333333333333"
		shaDirect  = "4444444444444444444444444444444444444444"
	)
	skillContent := []byte("# Private Skill\nVerified via blob SHA.\n")
	scriptContent := []byte("#!/bin/sh\necho hi\n")

	credCases := []struct {
		name      string
		uriSuffix string
		defTok    string
		provCreds map[string]string
		wantTok   string
	}{
		{
			name:      "query ?token= overrides all",
			uriSuffix: "?token=CUSTOM_SECRET",
			defTok:    "default-tok",
			provCreds: map[string]string{
				"CUSTOM_SECRET":           "ghp_queryTok000000000000000000000000",
				"GH_ACME__PRIVATE_SKILLS": "repo-tok",
				"GH_ACME":                 "owner-tok",
			},
			wantTok: "ghp_queryTok000000000000000000000000",
		},
		{
			name: "GH_REPO overrides GH_OWNER and GITHUB_TOKEN",
			provCreds: map[string]string{
				"GH_ACME__PRIVATE_SKILLS": "repo-tok",
				"GH_ACME":                 "owner-tok",
			},
			defTok:  "default-tok",
			wantTok: "repo-tok",
		},
		{
			name: "GH_OWNER overrides GITHUB_TOKEN",
			provCreds: map[string]string{
				"GH_ACME": "owner-tok",
			},
			defTok:  "default-tok",
			wantTok: "owner-tok",
		},
		{
			name:    "GITHUB_TOKEN default fallback",
			defTok:  "default-tok",
			wantTok: "default-tok",
		},
	}

	refCases := []struct {
		name           string
		ref            string
		wantSHA        string
		expectNoCommit bool
	}{
		{name: "branch main", ref: "main", wantSHA: shaMain},
		{name: "slashed branch", ref: "feat/x/y", wantSHA: shaSlashed},
		{name: "tag", ref: "v1.2.3", wantSHA: shaTag},
		{name: "full 40-hex SHA", ref: shaDirect, wantSHA: shaDirect, expectNoCommit: true},
	}

	for _, cc := range credCases {
		for _, rc := range refCases {
			t.Run(cc.name+"/"+rc.name, func(t *testing.T) {
				var commitCalls atomic.Int64
				srv, mux := newTestGitHubServer(t)
				checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
					if r.Header.Get("Authorization") != "Bearer "+cc.wantTok {
						w.WriteHeader(http.StatusUnauthorized)
						return false
					}
					return true
				}
				mux.HandleFunc("/repos/acme/private-skills/commits/", func(w http.ResponseWriter, r *http.Request) {
					commitCalls.Add(1)
					if !checkAuth(w, r) {
						return
					}
					// Escaped path segment for slashed refs (feat%2Fx%2Fy).
					switch r.URL.RawPath {
					case "/repos/acme/private-skills/commits/feat%2Fx%2Fy":
						_, _ = w.Write([]byte(shaSlashed))
						return
					}
					switch r.URL.Path {
					case "/repos/acme/private-skills/commits/main":
						_, _ = w.Write([]byte(shaMain))
					case "/repos/acme/private-skills/commits/v1.2.3":
						_, _ = w.Write([]byte(shaTag))
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				mux.HandleFunc("/repos/acme/private-skills/git/trees/"+rc.wantSHA+":skills/deploy", func(w http.ResponseWriter, r *http.Request) {
					if !checkAuth(w, r) {
						return
					}
					_ = writeTestTree(w, []fakeTreeFile{
						{Name: "SKILL.md", Type: "file", Size: len(skillContent), Mode: "100644", SHA: gitBlobSHA(skillContent)},
						{Name: "scripts/run.sh", Type: "file", Size: len(scriptContent), Mode: "100755", SHA: gitBlobSHA(scriptContent)},
					})
				})
				mux.HandleFunc("/raw/acme/private-skills/"+rc.wantSHA+"/skills/deploy/SKILL.md", func(w http.ResponseWriter, r *http.Request) {
					if !checkAuth(w, r) {
						return
					}
					_, _ = w.Write(skillContent)
				})
				mux.HandleFunc("/raw/acme/private-skills/"+rc.wantSHA+"/skills/deploy/scripts/run.sh", func(w http.ResponseWriter, r *http.Request) {
					if !checkAuth(w, r) {
						return
					}
					_, _ = w.Write(scriptContent)
				})

				r := newTestGitHubResolver(srv)
				r.token = cc.defTok
				r.provisionCredentials = cc.provCreds

				uri := "gh://acme/private-skills/deploy@" + rc.ref + cc.uriSuffix
				res, err := r.Resolve(context.Background(), []api.SkillReference{{URI: uri}}, ResolveOpts{})
				if err != nil {
					t.Fatalf("Resolve: %v", err)
				}
				if len(res.Errors) != 0 || len(res.Resolved) != 1 {
					t.Fatalf("expected 1 resolved skill, got resolved=%d errors=%+v", len(res.Resolved), res.Errors)
				}
				if rc.expectNoCommit && commitCalls.Load() != 0 {
					t.Errorf("expected 0 /commits/ calls for full SHA, got %d", commitCalls.Load())
				}
				got := res.Resolved[0]
				if got.Version != rc.wantSHA[:12] {
					t.Errorf("Version = %q, want %q", got.Version, rc.wantSHA[:12])
				}
				if len(got.Files) != 2 {
					t.Fatalf("Files = %d, want 2", len(got.Files))
				}
				if string(got.Files[0].Content) != string(skillContent) {
					t.Errorf("SKILL.md content mismatch")
				}
				if got.Files[1].Mode != "0755" {
					t.Errorf("scripts/run.sh mode = %q, want 0755", got.Files[1].Mode)
				}
			})
		}
	}
}

func TestPhase5_BrokerSkillInstall_BlobSHAMismatchRejected(t *testing.T) {
	legit := []byte("legit-skill-content")
	tampered := []byte("tampered-skill-data") // same length (19), different blob SHA

	srv, mux := newTestGitHubServer(t)
	mux.HandleFunc("/repos/acme/repo/git/trees/"+testCommitSHA+":skills/demo", func(w http.ResponseWriter, _ *http.Request) {
		_ = writeTestTree(w, []fakeTreeFile{
			{Name: "SKILL.md", Type: "file", Size: len(legit), Mode: "100644", SHA: gitBlobSHA(legit)},
		})
	})
	mux.HandleFunc("/raw/acme/repo/"+testCommitSHA+"/skills/demo/SKILL.md", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tampered)
	})

	r := newTestGitHubResolver(srv)
	res, err := r.Resolve(context.Background(), []api.SkillReference{{URI: "gh://acme/repo/demo@" + testCommitSHA}}, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(res.Resolved) != 0 || len(res.Errors) != 1 {
		t.Fatalf("expected blob-SHA mismatch error, got resolved=%d errors=%+v", len(res.Resolved), res.Errors)
	}
	if !strings.Contains(res.Errors[0].Message, "blob SHA mismatch") {
		t.Errorf("expected error to mention blob SHA mismatch, got %q", res.Errors[0].Message)
	}
}

func TestPhase5_BrokerSkillInstall_SkillLimitsEnforced(t *testing.T) {
	lim := githubfetch.SkillLimits()
	cases := []struct {
		name     string
		treeJSON string
	}{
		{
			name:     "exceeds MaxFiles (1000)",
			treeJSON: manyBlobsTree(lim.MaxFiles + 1),
		},
		{
			name:     "exceeds MaxFileBytes (10 MiB)",
			treeJSON: fmt.Sprintf(`{"sha":"t","truncated":false,"tree":[{"path":"SKILL.md","mode":"100644","type":"blob","sha":"a","size":%d}]}`, lim.MaxFileBytes+1),
		},
		{
			name:     "submodule rejected",
			treeJSON: `{"sha":"t","truncated":false,"tree":[{"path":"sub","mode":"160000","type":"commit","sha":"a"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var downloads atomic.Int64
			srv, mux := newTestGitHubServer(t)
			mux.HandleFunc("/repos/acme/repo/git/trees/"+testCommitSHA+":skills/demo", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.treeJSON))
			})
			mux.HandleFunc("/raw/", func(w http.ResponseWriter, _ *http.Request) {
				downloads.Add(1)
				_, _ = w.Write([]byte("x"))
			})

			r := newTestGitHubResolver(srv)
			res, err := r.Resolve(context.Background(), []api.SkillReference{{URI: "gh://acme/repo/demo@" + testCommitSHA}}, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if len(res.Resolved) != 0 || len(res.Errors) != 1 {
				t.Fatalf("expected 1 error, got resolved=%d errors=%+v", len(res.Resolved), res.Errors)
			}
			if res.Errors[0].Code != SkillErrCodeUnsupportedContent {
				t.Errorf("code = %q, want %q", res.Errors[0].Code, SkillErrCodeUnsupportedContent)
			}
			if downloads.Load() != 0 {
				t.Errorf("expected 0 raw downloads when tree violates SkillLimits, got %d", downloads.Load())
			}
		})
	}
}

func TestPhase5_BrokerSkillInstall_AnonymousNoAuthHeader(t *testing.T) {
	body := []byte("# Public\n")
	var authSeen atomic.Int64

	srv, mux := newTestGitHubServer(t)
	checkNoAuth := func(r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			authSeen.Add(1)
		}
	}
	mux.HandleFunc("/repos/acme/pub/commits/main", func(w http.ResponseWriter, r *http.Request) {
		checkNoAuth(r)
		_, _ = w.Write([]byte(testCommitSHA))
	})
	mux.HandleFunc("/repos/acme/pub/git/trees/"+testCommitSHA+":skills/demo", func(w http.ResponseWriter, r *http.Request) {
		checkNoAuth(r)
		_ = writeTestTree(w, []fakeTreeFile{
			{Name: "SKILL.md", Type: "file", Size: len(body), SHA: gitBlobSHA(body)},
		})
	})
	mux.HandleFunc("/raw/acme/pub/"+testCommitSHA+"/skills/demo/SKILL.md", func(w http.ResponseWriter, r *http.Request) {
		checkNoAuth(r)
		_, _ = w.Write(body)
	})

	r := newTestGitHubResolver(srv)
	r.token = ""
	res, err := r.Resolve(context.Background(), []api.SkillReference{{URI: "gh://acme/pub/demo@main"}}, ResolveOpts{})
	if err != nil || len(res.Errors) != 0 || len(res.Resolved) != 1 {
		t.Fatalf("Resolve failed: err=%v res=%+v", err, res)
	}
	if authSeen.Load() != 0 {
		t.Errorf("anonymous requests carried Authorization header %d times, want 0", authSeen.Load())
	}
}

func TestPhase5_BrokerSkillInstall_RateLimitScopedCooldownOnly(t *testing.T) {
	body := []byte("# ok\n")
	var tokACalls, tokBCalls atomic.Int64

	srv, mux := newTestGitHubServer(t)
	mux.HandleFunc("/repos/org-a/repo/commits/main", func(w http.ResponseWriter, _ *http.Request) {
		tokACalls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	mux.HandleFunc("/repos/org-b/repo/commits/main", func(w http.ResponseWriter, _ *http.Request) {
		tokBCalls.Add(1)
		_, _ = w.Write([]byte(testCommitSHA))
	})
	mux.HandleFunc("/repos/org-b/repo/git/trees/"+testCommitSHA+":skills/demo", func(w http.ResponseWriter, _ *http.Request) {
		_ = writeTestTree(w, []fakeTreeFile{
			{Name: "SKILL.md", Type: "file", Size: len(body), SHA: gitBlobSHA(body)},
		})
	})
	mux.HandleFunc("/raw/org-b/repo/"+testCommitSHA+"/skills/demo/SKILL.md", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	})

	clock := newFakeClock()
	sharedCD := githubfetch.NewCooldown(clock.Now)

	r := newTestGitHubResolver(srv)
	r.cooldown = sharedCD
	r.provisionCredentials = map[string]string{
		"GH_ORG_A": "token-scope-a",
		"GH_ORG_B": "token-scope-b",
	}

	// First call for org-a hits 429 and activates cooldown for token-scope-a only.
	res1, err := r.Resolve(context.Background(), []api.SkillReference{{URI: "gh://org-a/repo/demo@main"}}, ResolveOpts{})
	if err != nil || len(res1.Errors) != 1 || res1.Errors[0].Code != SkillErrCodeRateLimited {
		t.Fatalf("first org-a resolve: err=%v res=%+v", err, res1)
	}
	if _, active := sharedCD.Active(brokerCredential("token-scope-a").EffectiveScope()); !active {
		t.Fatal("expected cooldown active for token-scope-a")
	}
	if _, active := sharedCD.Active(brokerCredential("token-scope-b").EffectiveScope()); active {
		t.Fatal("cooldown must not be active for token-scope-b")
	}

	// Second call for org-a fails fast with 0 additional HTTP calls.
	res2, err := r.Resolve(context.Background(), []api.SkillReference{{URI: "gh://org-a/repo/demo@main"}}, ResolveOpts{})
	if err != nil || len(res2.Errors) != 1 || res2.Errors[0].Code != SkillErrCodeRateLimited {
		t.Fatalf("second org-a resolve: err=%v res=%+v", err, res2)
	}
	if tokACalls.Load() != 1 {
		t.Errorf("expected 1 HTTP call for rate-limited scope, got %d", tokACalls.Load())
	}

	// Call for org-b (different scope) succeeds normally.
	res3, err := r.Resolve(context.Background(), []api.SkillReference{{URI: "gh://org-b/repo/demo@main"}}, ResolveOpts{})
	if err != nil || len(res3.Errors) != 0 || len(res3.Resolved) != 1 {
		t.Fatalf("org-b resolve should succeed: err=%v res=%+v", err, res3)
	}
	if tokBCalls.Load() != 1 {
		t.Errorf("expected 1 HTTP call for org-b, got %d", tokBCalls.Load())
	}
}

func TestPhase5_BrokerSkillInstall_CacheKeysLowercased(t *testing.T) {
	body := []byte("# Mixed Case\n")
	var apiCalls atomic.Int64

	srv, mux := newTestGitHubServer(t)
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/commits/Main"):
			_, _ = w.Write([]byte(testCommitSHA))
		case strings.Contains(r.URL.Path, "/git/trees/"+testCommitSHA+":skills/Demo"):
			_ = writeTestTree(w, []fakeTreeFile{
				{Name: "SKILL.md", Type: "file", Size: len(body), SHA: gitBlobSHA(body)},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mux.HandleFunc("/raw/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	})

	cache, err := newTestResolutionCache(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatalf("newTestResolutionCache: %v", err)
	}
	r := newTestGitHubResolver(srv)
	r.resolutionCache = cache

	res1, err := r.Resolve(context.Background(), []api.SkillReference{{URI: "gh://AcmeOrg/MyRepo/Demo@Main"}}, ResolveOpts{})
	if err != nil || len(res1.Errors) != 0 || len(res1.Resolved) != 1 {
		t.Fatalf("first resolve: err=%v res=%+v", err, res1)
	}
	callsAfterFirst := apiCalls.Load()

	// Lowercased owner/repo must hit the exact same cache entry (0 new API calls).
	res2, err := r.Resolve(context.Background(), []api.SkillReference{{URI: "gh://acmeorg/myrepo/Demo@Main"}}, ResolveOpts{})
	if err != nil || len(res2.Errors) != 0 || len(res2.Resolved) != 1 {
		t.Fatalf("second resolve: err=%v res=%+v", err, res2)
	}
	if apiCalls.Load() != callsAfterFirst {
		t.Errorf("expected cache hit for lowercased owner/repo; API calls grew from %d to %d", callsAfterFirst, apiCalls.Load())
	}

	// Verify the stored cache key uses githubfetch.TreeCacheKey format with lowercased owner/repo.
	ghRef, _ := ParseGitHubSkillURI("gh://AcmeOrg/MyRepo/Demo@Main")
	wantKey := r.cacheKey(ghRef, brokerCredential(r.token))
	if !strings.Contains(wantKey, "/acmeorg/myrepo@Main:skills/Demo#") {
		t.Errorf("cache key %q does not have lowercased owner/repo and preserved ref/path case", wantKey)
	}
	if _, ok := cache.Get(wantKey); !ok {
		t.Errorf("expected cache entry at %q", wantKey)
	}
}

// TestPhase5_BrokerSkillInstall_HTTPSProxyHonoured verifies that a production
// GitHubSkillResolver (remotefetch NetworkSystem mode) honours HTTPS_PROXY.
// It uses a subprocess so http.ProxyFromEnvironment reads the fresh env var
// instead of a process-cached proxy configuration.
func TestPhase5_BrokerSkillInstall_HTTPSProxyHonoured(t *testing.T) {
	if os.Getenv("SCION_TEST_PROXY_SUBPROCESS") == "1" {
		// Child process: run a real production GitHubSkillResolver (no doer/httpClient override).
		r := NewGitHubSkillResolverWithCredentials("", nil, nil)
		r.resolveBudget = 3 * time.Second
		r.requestTimeout = 2 * time.Second
		_, _ = r.Resolve(context.Background(), []api.SkillReference{
			{URI: "gh://acme/proxy-test/demo@main"},
		}, ResolveOpts{})
		return
	}

	// Parent process: start a local CONNECT proxy that records the target hosts
	// and rejects with 502 so no external network traffic ever leaves the host.
	var mu sync.Mutex
	connectTargets := make(map[string]bool)
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	proxySrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				mu.Lock()
				connectTargets[r.Host] = true
				mu.Unlock()
			}
			w.WriteHeader(http.StatusBadGateway)
		}),
	}
	go func() { _ = proxySrv.Serve(proxyLn) }()
	t.Cleanup(func() { _ = proxySrv.Close() })

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestPhase5_BrokerSkillInstall_HTTPSProxyHonoured$")
	cmd.Env = append(os.Environ(),
		"SCION_TEST_PROXY_SUBPROCESS=1",
		"HTTPS_PROXY=http://"+proxyLn.Addr().String(),
		"NO_PROXY=",
		"no_proxy=",
		"GITHUB_TOKEN=",
		"GH_TOKEN=",
		"HOME="+t.TempDir(),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("proxy subprocess failed: %v\n%s", err, string(out))
	}

	mu.Lock()
	gotGitHub := connectTargets["github.com:443"]
	gotAPI := connectTargets["api.github.com:443"]
	mu.Unlock()
	if !gotGitHub || !gotAPI {
		t.Fatalf("proxy CONNECT targets = %v, want both %q (smart-HTTP) and %q (REST fallback) (NetworkSystem must honour HTTPS_PROXY)",
			connectTargets, "github.com:443", "api.github.com:443")
	}
}

// TestPhase5_BrokerSkillInstall_ProductionMetadataStallHonoursRequestTimeout
// verifies (without httpClientDoer or r.doer) that a production-shaped
// GitHubSkillResolver enforces requestTimeout (not downloadTimeout) on each
// metadata attempt over remotefetch.NetworkSystem, so a stalled connection
// times out in ~requestTimeout and retries within resolveBudget.
func TestPhase5_BrokerSkillInstall_ProductionMetadataStallHonoursRequestTimeout(t *testing.T) {
	if os.Getenv("SCION_TEST_PROD_STALL_SUBPROCESS") == "1" {
		r := NewGitHubSkillResolverWithCredentials("", nil, nil)
		r.requestTimeout = 200 * time.Millisecond
		r.downloadTimeout = 5 * time.Second
		r.resolveBudget = 1500 * time.Millisecond
		res, _ := r.Resolve(context.Background(), []api.SkillReference{
			{URI: "gh://acme/stall-test/demo@main"},
		}, ResolveOpts{})
		if len(res.Errors) != 1 || res.Errors[0].Code != SkillErrCodeTimeout {
			fmt.Fprintf(os.Stderr, "unexpected resolve result: %+v\n", res)
			os.Exit(2)
		}
		return
	}

	var attempts atomic.Int64
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	stopStall := make(chan struct{})
	t.Cleanup(func() { close(stopStall) })

	proxySrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			attempts.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			// Acknowledge the tunnel, then stall without sending any bytes.
			_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			// Wait until the client closes or the test finishes.
			done := make(chan struct{})
			go func() {
				buf := make([]byte, 1)
				for {
					if _, err := conn.Read(buf); err != nil {
						close(done)
						return
					}
				}
			}()
			select {
			case <-done:
			case <-stopStall:
			}
		}),
	}
	go func() { _ = proxySrv.Serve(proxyLn) }()
	t.Cleanup(func() { _ = proxySrv.Close() })

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestPhase5_BrokerSkillInstall_ProductionMetadataStallHonoursRequestTimeout$")
	cmd.Env = append(os.Environ(),
		"SCION_TEST_PROD_STALL_SUBPROCESS=1",
		"HTTPS_PROXY=http://"+proxyLn.Addr().String(),
		"NO_PROXY=",
		"no_proxy=",
		"HOME="+t.TempDir(),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stall subprocess failed: %v\n%s", err, string(out))
	}
	if got := attempts.Load(); got < 2 {
		t.Fatalf("production metadata stall made %d attempt(s), want >= 2 (attempt must bound at requestTimeout, not downloadTimeout)", got)
	}
}
