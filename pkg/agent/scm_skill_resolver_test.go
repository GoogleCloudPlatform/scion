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
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch"
	"github.com/GoogleCloudPlatform/scion/pkg/adofetch/adofake"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch/bitbucketfake"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch/gitlabfake"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/templatecache"
)

func buildFakeSCMRegistry(t *testing.T, gl *gitlabfake.Server, ado *adofake.Server, bb *bitbucketfake.Server) *scmfetch.Registry {
	t.Helper()
	reg := scmfetch.NewRegistry(scm.DefaultHostTable())
	if gl != nil {
		reg.Register(gitlabfetch.NewFetcher(gitlabfetch.New(gitlabfetch.Options{
			Endpoint:   gitlabfetch.DefaultEndpoint(),
			Doer:       gl.Doer(),
			Cooldown:   scmfetch.NewCooldown(nil),
			MaxRetries: 0,
		})))
	}
	if ado != nil {
		reg.Register(adofetch.NewFetcher(adofetch.New(adofetch.Options{
			Endpoint:   adofetch.DefaultEndpoint(),
			Doer:       ado.Doer(),
			Cooldown:   scmfetch.NewCooldown(nil),
			MaxRetries: 0,
		})))
	}
	if bb != nil {
		reg.Register(bitbucketfetch.NewFetcher(bitbucketfetch.New(bitbucketfetch.Options{
			Endpoint:   bitbucketfetch.DefaultEndpoint(),
			Doer:       bb.Doer(),
			Cooldown:   scmfetch.NewCooldown(nil),
			MaxRetries: 0,
		})))
	}
	return reg
}

func TestSCMSkillResolver_PublicAndPrivateAllProviders(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	skillFiles := map[string][]byte{
		"skills/my-skill/SKILL.md": []byte("# My Skill\n"),
		"skills/my-skill/run.sh":   []byte("#!/bin/sh\necho hi\n"),
	}

	gl := gitlabfake.New()
	defer gl.Close()
	glPub := gitlabfake.NewRepo("grp/sub/pub-repo")
	glPub.Branches["main"] = sha
	glPub.AddCommit(sha, skillFiles)
	gl.AddRepo(glPub)

	glPriv := gitlabfake.NewRepo("grp/sub/priv-repo")
	glPriv.Private = true
	glPriv.AcceptedTokens = []string{"glpat-explicitToken000000000", "gl-repo-key", "gl-sub-key", "gl-grp-key", "gl-default"}
	glPriv.Branches["main"] = sha
	glPriv.AddCommit(sha, skillFiles)
	gl.AddRepo(glPriv)

	ado := adofake.New()
	defer ado.Close()
	adoPub := adofake.NewRepo("myorg", "myproj", "pub-repo")
	adoPub.Branches["main"] = sha
	adoPub.AddCommit(sha, skillFiles)
	ado.AddRepo(adoPub)

	adoPriv := adofake.NewRepo("myorg", "myproj", "priv-repo")
	adoPriv.Private = true
	adoPriv.AcceptedTokens = []string{"ado-explicit", "ado-repo-key", "ado-proj-key", "ado-org-key", "ado-default"}
	adoPriv.Branches["main"] = sha
	adoPriv.AddCommit(sha, skillFiles)
	ado.AddRepo(adoPriv)

	bb := bitbucketfake.New()
	defer bb.Close()
	bbPub := bitbucketfake.NewRepo("myws", "pub-repo")
	bbPub.Branches["main"] = sha
	bbPub.AddCommit(sha, skillFiles)
	bb.AddRepo(bbPub)

	bbPriv := bitbucketfake.NewRepo("myws", "priv-repo")
	bbPriv.Private = true
	bbPriv.AcceptedTokens = []string{"ATCTT3xFfGN0explicitToken0000=0123", "bb-repo-key", "bb-ws-key", "bb-default"}
	bbPriv.Branches["main"] = sha
	bbPriv.AddCommit(sha, skillFiles)
	bb.AddRepo(bbPriv)

	reg := buildFakeSCMRegistry(t, gl, ado, bb)

	cases := []struct {
		name      string
		uri       string
		env       map[string]string
		procEnv   map[string]string
		provCreds map[string]string
		wantToken string // expected token substring in Authorization header (empty for anon)
	}{
		// Public (anonymous)
		{name: "gitlab public nested shorthand", uri: "gl://grp/sub/pub-repo//my-skill@main"},
		{name: "ado public shorthand", uri: "ado://myorg/myproj/pub-repo/my-skill@main"},
		{name: "bitbucket public shorthand", uri: "bb://myws/pub-repo/my-skill@main"},
		{name: "gitlab public web URL", uri: "https://gitlab.com/grp/sub/pub-repo/-/tree/main/skills/my-skill"},
		{name: "ado public web URL", uri: "https://dev.azure.com/myorg/myproj/_git/pub-repo?path=/skills/my-skill&version=GBmain"},
		{name: "bitbucket public web URL", uri: "https://bitbucket.org/myws/pub-repo/src/main/skills/my-skill"},

		// GitLab private: each key level
		{
			name:      "gitlab explicit ?token= wins over convention and default",
			uri:       "gl://grp/sub/priv-repo//my-skill@main?token=CUSTOM_GL",
			env:       map[string]string{"GITLAB_TOKEN": "gl-default"},
			provCreds: map[string]string{"CUSTOM_GL": "glpat-explicitToken000000000", "GL_GRP__SUB__PRIV_REPO": "gl-repo-key"},
		},
		{
			name:      "gitlab repo convention key wins over subgroup and group",
			uri:       "gl://grp/sub/priv-repo//my-skill@main",
			env:       map[string]string{"GITLAB_TOKEN": "gl-default"},
			provCreds: map[string]string{"GL_GRP__SUB__PRIV_REPO": "gl-repo-key", "GL_GRP__SUB": "gl-sub-key", "GL_GRP": "gl-grp-key"},
		},
		{
			name:      "gitlab subgroup convention key wins over root group",
			uri:       "gl://grp/sub/priv-repo//my-skill@main",
			provCreds: map[string]string{"GL_GRP__SUB": "gl-sub-key", "GL_GRP": "gl-grp-key"},
		},
		{
			name:      "gitlab root group convention key",
			uri:       "gl://grp/sub/priv-repo//my-skill@main",
			provCreds: map[string]string{"GL_GRP": "gl-grp-key"},
		},
		{
			name: "gitlab default key from resolvedEnv",
			uri:  "gl://grp/sub/priv-repo//my-skill@main",
			env:  map[string]string{"GITLAB_TOKEN": "gl-default"},
		},
		{
			name:    "gitlab default key from process env",
			uri:     "gl://grp/sub/priv-repo//my-skill@main",
			procEnv: map[string]string{"GITLAB_TOKEN": "gl-default"},
		},
		{
			name:      "gitlab default key from provisionCredentials",
			uri:       "gl://grp/sub/priv-repo//my-skill@main",
			provCreds: map[string]string{"GITLAB_TOKEN": "gl-default"},
		},

		// Azure DevOps private: each key level
		{
			name:      "ado explicit ?token=",
			uri:       "ado://myorg/myproj/priv-repo/my-skill@main?token=ADO_CUSTOM",
			provCreds: map[string]string{"ADO_CUSTOM": "ado-explicit", "ADO_MYORG__MYPROJ__PRIV_REPO": "ado-repo-key"},
		},
		{
			name:      "ado repo convention key",
			uri:       "ado://myorg/myproj/priv-repo/my-skill@main",
			provCreds: map[string]string{"ADO_MYORG__MYPROJ__PRIV_REPO": "ado-repo-key", "ADO_MYORG__MYPROJ": "ado-proj-key"},
		},
		{
			name:      "ado project convention key",
			uri:       "ado://myorg/myproj/priv-repo/my-skill@main",
			provCreds: map[string]string{"ADO_MYORG__MYPROJ": "ado-proj-key", "ADO_MYORG": "ado-org-key"},
		},
		{
			name:      "ado org convention key",
			uri:       "ado://myorg/myproj/priv-repo/my-skill@main",
			provCreds: map[string]string{"ADO_MYORG": "ado-org-key"},
		},
		{
			name: "ado default key",
			uri:  "ado://myorg/myproj/priv-repo/my-skill@main",
			env:  map[string]string{"AZURE_DEVOPS_EXT_PAT": "ado-default"},
		},

		// Bitbucket private: each key level
		{
			name:      "bitbucket explicit ?token=",
			uri:       "bb://myws/priv-repo/my-skill@main?token=CUSTOM_BB",
			provCreds: map[string]string{"CUSTOM_BB": "ATCTT3xFfGN0explicitToken0000=0123", "BB_MYWS__PRIV_REPO": "bb-repo-key"},
		},
		{
			name:      "bitbucket repo convention key",
			uri:       "bb://myws/priv-repo/my-skill@main",
			provCreds: map[string]string{"BB_MYWS__PRIV_REPO": "bb-repo-key", "BB_MYWS": "bb-ws-key"},
		},
		{
			name:      "bitbucket workspace convention key",
			uri:       "bb://myws/priv-repo/my-skill@main",
			provCreds: map[string]string{"BB_MYWS": "bb-ws-key"},
		},
		{
			name: "bitbucket default key",
			uri:  "bb://myws/priv-repo/my-skill@main",
			env:  map[string]string{"BITBUCKET_TOKEN": "bb-default"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := NewSCMSkillResolver(reg, tc.env, tc.provCreds, nil)
			resolver.envLookup = func(k string) string { return tc.procEnv[k] }

			res, err := resolver.Resolve(context.Background(), []api.SkillReference{{URI: tc.uri}}, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve(%q) unexpected error: %v", tc.uri, err)
			}
			if len(res.Errors) != 0 {
				t.Fatalf("Resolve(%q) returned errors: %+v", tc.uri, res.Errors)
			}
			if len(res.Resolved) != 1 {
				t.Fatalf("Resolve(%q) returned %d skills, want 1", tc.uri, len(res.Resolved))
			}
			sk := res.Resolved[0]
			if sk.Name != "my-skill" {
				t.Errorf("Name = %q, want %q", sk.Name, "my-skill")
			}
			if sk.URI != tc.uri {
				t.Errorf("URI = %q, want %q", sk.URI, tc.uri)
			}
			if sk.Version != sha[:12] {
				t.Errorf("Version = %q, want %q", sk.Version, sha[:12])
			}
			if sk.Hash == "" {
				t.Errorf("Hash is empty")
			}
			if len(sk.Files) != 2 {
				t.Fatalf("len(Files) = %d, want 2", len(sk.Files))
			}
			for _, f := range sk.Files {
				if len(f.Content) == 0 {
					t.Errorf("file %q has empty Content", f.Path)
				}
				if f.Mode == "" {
					t.Errorf("file %q has empty Mode", f.Path)
				}
			}
		})
	}
}

func TestSCMSkillResolver_CrossProviderIsolation(t *testing.T) {
	const sha = "2222222222222222222222222222222222222222"
	skillFiles := map[string][]byte{
		"skills/s/SKILL.md": []byte("# S\n"),
	}

	gl := gitlabfake.New()
	defer gl.Close()
	glPriv := gitlabfake.NewRepo("acme/repo")
	glPriv.Private = true
	glPriv.AcceptedTokens = []string{"gl-real-token"}
	glPriv.Branches["main"] = sha
	glPriv.AddCommit(sha, skillFiles)
	gl.AddRepo(glPriv)

	ado := adofake.New()
	defer ado.Close()
	adoPriv := adofake.NewRepo("acme", "proj", "repo")
	adoPriv.Private = true
	adoPriv.AcceptedTokens = []string{"ado-real-token"}
	adoPriv.Branches["main"] = sha
	adoPriv.AddCommit(sha, skillFiles)
	ado.AddRepo(adoPriv)

	bb := bitbucketfake.New()
	defer bb.Close()
	bbPriv := bitbucketfake.NewRepo("acme", "repo")
	bbPriv.Private = true
	bbPriv.AcceptedTokens = []string{"bb-real-token"}
	bbPriv.Branches["main"] = sha
	bbPriv.AddCommit(sha, skillFiles)
	bb.AddRepo(bbPriv)

	reg := buildFakeSCMRegistry(t, gl, ado, bb)

	t.Run("GL and GH and ADO keys never sent to Bitbucket", func(t *testing.T) {
		bb.ResetRequests()
		resolver := NewSCMSkillResolver(reg,
			map[string]string{
				"GITHUB_TOKEN":         "gh-secret",
				"GITLAB_TOKEN":         "gl-secret",
				"AZURE_DEVOPS_EXT_PAT": "ado-secret",
			},
			map[string]string{
				"GL_ACME__REPO":        "gl-repo-secret",
				"GL_ACME":              "gl-grp-secret",
				"GH_ACME__REPO":        "gh-repo-secret",
				"ADO_ACME__PROJ__REPO": "ado-repo-secret",
			},
			nil,
		)
		resolver.envLookup = func(string) string { return "" }

		res, err := resolver.Resolve(context.Background(), []api.SkillReference{{URI: "bb://acme/repo/s@main"}}, ResolveOpts{})
		if err != nil {
			t.Fatalf("Resolve error: %v", err)
		}
		if len(res.Resolved) != 0 || len(res.Errors) != 1 {
			t.Fatalf("expected resolution error for unauthenticated private bb repo, got resolved=%d errors=%+v", len(res.Resolved), res.Errors)
		}
		for _, req := range bb.Requests() {
			if req.Authorization != "" {
				t.Errorf("Bitbucket received non-empty Authorization %q from other providers' keys", req.Authorization)
			}
		}
	})

	t.Run("BB and GH and ADO keys never sent to GitLab", func(t *testing.T) {
		gl.ResetRequests()
		resolver := NewSCMSkillResolver(reg,
			map[string]string{
				"GITHUB_TOKEN":         "gh-secret",
				"BITBUCKET_TOKEN":      "bb-secret",
				"AZURE_DEVOPS_EXT_PAT": "ado-secret",
			},
			map[string]string{
				"BB_ACME__REPO":        "bb-repo-secret",
				"BB_ACME":              "bb-ws-secret",
				"GH_ACME__REPO":        "gh-repo-secret",
				"ADO_ACME__PROJ__REPO": "ado-repo-secret",
			},
			nil,
		)
		resolver.envLookup = func(string) string { return "" }

		res, err := resolver.Resolve(context.Background(), []api.SkillReference{{URI: "gl://acme/repo/s@main"}}, ResolveOpts{})
		if err != nil {
			t.Fatalf("Resolve error: %v", err)
		}
		if len(res.Resolved) != 0 || len(res.Errors) != 1 {
			t.Fatalf("expected resolution error for unauthenticated private gl repo, got resolved=%d errors=%+v", len(res.Resolved), res.Errors)
		}
		for _, req := range gl.Requests() {
			if req.Authorization != "" {
				t.Errorf("GitLab received non-empty Authorization %q from other providers' keys", req.Authorization)
			}
		}
	})

	t.Run("GL and BB and GH keys never sent to Azure DevOps", func(t *testing.T) {
		ado.ResetRequests()
		resolver := NewSCMSkillResolver(reg,
			map[string]string{
				"GITHUB_TOKEN":    "gh-secret",
				"GITLAB_TOKEN":    "gl-secret",
				"BITBUCKET_TOKEN": "bb-secret",
			},
			map[string]string{
				"GL_ACME__REPO": "gl-repo-secret",
				"BB_ACME__REPO": "bb-repo-secret",
				"GH_ACME__REPO": "gh-repo-secret",
			},
			nil,
		)
		resolver.envLookup = func(string) string { return "" }

		res, err := resolver.Resolve(context.Background(), []api.SkillReference{{URI: "ado://acme/proj/repo/s@main"}}, ResolveOpts{})
		if err != nil {
			t.Fatalf("Resolve error: %v", err)
		}
		if len(res.Resolved) != 0 || len(res.Errors) != 1 {
			t.Fatalf("expected resolution error for unauthenticated private ado repo, got resolved=%d errors=%+v", len(res.Resolved), res.Errors)
		}
		for _, req := range ado.Requests() {
			if req.Authorization != "" {
				t.Errorf("ADO received non-empty Authorization %q from other providers' keys", req.Authorization)
			}
		}
	})

	t.Run("missing explicit ?token= fails fast without hitting network", func(t *testing.T) {
		gl.ResetRequests()
		resolver := NewSCMSkillResolver(reg, map[string]string{"GITLAB_TOKEN": "gl-real-token"}, nil, nil)
		resolver.envLookup = func(string) string { return "" }

		res, err := resolver.Resolve(context.Background(), []api.SkillReference{{URI: "gl://acme/repo/s@main?token=MISSING_SECRET"}}, ResolveOpts{})
		if err != nil {
			t.Fatalf("Resolve error: %v", err)
		}
		if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Message, "MISSING_SECRET") {
			t.Fatalf("expected missing secret error, got %+v", res.Errors)
		}
		if len(gl.Requests()) != 0 {
			t.Errorf("expected 0 wire requests for missing ?token=, got %d", len(gl.Requests()))
		}
	})
}

func TestSCMSkillResolver_CacheKeyIncludesProviderAndHost(t *testing.T) {
	resolver := NewSCMSkillResolver(scmfetch.NewRegistry(nil), nil, nil, nil)

	glRef, err := ParseSCMSkillURI("gl://acme/repo/my-skill@main")
	if err != nil {
		t.Fatal(err)
	}
	bbRef, err := ParseSCMSkillURI("bb://acme/repo/my-skill@main")
	if err != nil {
		t.Fatal(err)
	}
	cred := scmBrokerCredential(scm.GitLab, "tok")
	glKey := resolver.CacheKey(glRef, cred)
	bbKey := resolver.CacheKey(bbRef, scmBrokerCredential(scm.Bitbucket, "tok"))

	if glKey == bbKey {
		t.Fatalf("cache keys collided across providers: %q", glKey)
	}
	if !strings.Contains(glKey, "gitlab") || !strings.Contains(glKey, "gitlab.com") {
		t.Errorf("GitLab cache key %q missing provider or host", glKey)
	}
	if !strings.Contains(bbKey, "bitbucket") || !strings.Contains(bbKey, "bitbucket.org") {
		t.Errorf("Bitbucket cache key %q missing provider or host", bbKey)
	}
}

func TestSCMSkillResolver_BehindCachingAndPreResolvedResolvers(t *testing.T) {
	const sha = "3333333333333333333333333333333333333333"
	gl := gitlabfake.New()
	defer gl.Close()
	repo := gitlabfake.NewRepo("acme/skills-repo")
	repo.Branches["main"] = sha
	repo.AddCommit(sha, map[string][]byte{
		"skills/demo/SKILL.md": []byte("# Demo\n"),
	})
	gl.AddRepo(repo)

	reg := buildFakeSCMRegistry(t, gl, nil, nil)
	scmResolver := NewSCMSkillResolver(reg, nil, nil, nil)
	scmResolver.envLookup = func(string) string { return "" }

	router := NewRoutingSkillResolver(nil)
	router.Register("gl", scmResolver)

	skCache, err := templatecache.New(t.TempDir(), templatecache.DefaultMaxSize)
	if err != nil {
		t.Fatal(err)
	}
	cached := NewCachingSkillResolver(router, skCache)
	preResolved := NewPreResolvedSkillResolver(&hubclient.ResolveSkillsResponse{}, cached, "")

	res, err := preResolved.Resolve(context.Background(), []api.SkillReference{
		{URI: "gl://acme/skills-repo/demo@main"},
	}, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve error: %v", err)
	}
	if len(res.Errors) != 0 || len(res.Resolved) != 1 {
		t.Fatalf("got resolved=%d errors=%+v, want 1 resolved", len(res.Resolved), res.Errors)
	}
	if res.Resolved[0].Name != "demo" {
		t.Errorf("Name = %q, want %q", res.Resolved[0].Name, "demo")
	}
}

func TestDetectScheme_MultiProvider(t *testing.T) {
	tests := []struct {
		uri  string
		want string
	}{
		{"gl://grp/proj/skill", "gl"},
		{"GL://grp/sub/proj//skill@v1", "gl"},
		{"https://gitlab.com/grp/proj/-/tree/main/skills/s", "gl"},
		{"https://GitLab.com/grp/sub/proj/-/tree/main/skills/s", "gl"},
		{"http://gitlab.com/grp/proj/-/tree/main/skills/s", "http"}, // non-GitHub http not routed
		{"ado://org/proj/repo/skill", "ado"},
		{"https://dev.azure.com/org/proj/_git/repo?path=/skills/s", "ado"},
		{"https://org.visualstudio.com/proj/_git/repo?path=/skills/s", "ado"},
		{"bb://ws/repo/skill", "bb"},
		{"https://bitbucket.org/ws/repo/src/main/skills/s", "bb"},
		{"gh://owner/repo/skill", "gh"},
		{"https://github.com/owner/repo/tree/main/skills/s", "gh"},
		{"http://github.com/owner/repo/tree/main/skills/s", "gh"},
		{"https://github.com/owner/repo/tree/main/a%zz", "gh"},
		{"http://github.com/owner/repo/tree/main/a%zz", "gh"},
		{"skill://scion/global/foo", "skill"},
		{"bare-skill", "skill"},
		{"gcp-skill://alias/id", "gcp-skill"},
	}
	for _, tc := range tests {
		if got := detectScheme(tc.uri); got != tc.want {
			t.Errorf("detectScheme(%q) = %q, want %q", tc.uri, got, tc.want)
		}
	}
}

func TestSCMSkillResolver_CrossProviderTokenParamRefused(t *testing.T) {
	const sha = "4444444444444444444444444444444444444444"
	gl := gitlabfake.New()
	defer gl.Close()
	glRepo := gitlabfake.NewRepo("grp/p")
	glRepo.Branches["main"] = sha
	glRepo.AddCommit(sha, map[string][]byte{
		"skills/a/SKILL.md": []byte("# A\n"),
	})
	glRepo.Private = true
	glRepo.AcceptedTokens = []string{"gl-opaque-secret"}
	gl.AddRepo(glRepo)

	bb := bitbucketfake.New()
	defer bb.Close()
	bbRepo := bitbucketfake.NewRepo("ws", "r")
	bbRepo.Branches["main"] = sha
	bbRepo.AddCommit(sha, map[string][]byte{
		"skills/s/SKILL.md": []byte("# S\n"),
	})
	bb.AddRepo(bbRepo)

	ado := adofake.New()
	defer ado.Close()

	reg := buildFakeSCMRegistry(t, gl, ado, bb)
	resolver := NewSCMSkillResolver(reg, nil, map[string]string{
		"GL_GRP":               "gl-opaque-secret",
		"GITLAB_TOKEN":         "gl-default-secret",
		"GITHUB_TOKEN":         "gh-default-secret",
		"GH_ACME":              "gh-acme-secret",
		"BB_WS":                "bb-ws-secret",
		"BITBUCKET_TOKEN":      "bb-default-secret",
		"ADO_ORG":              "ado-org-secret",
		"AZURE_DEVOPS_EXT_PAT": "ado-default-secret",
	}, nil)
	resolver.envLookup = func(string) string { return "" }

	// Mixed case: gl://grp/p/a resolves with GL_GRP while bb://ws/r/s?token=GL_GRP is refused
	// without making any HTTP request to Bitbucket.
	res, err := resolver.Resolve(context.Background(), []api.SkillReference{
		{URI: "gl://grp/p/a@main"},
		{URI: "bb://ws/r/s@main?token=GL_GRP"},
	}, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve error: %v", err)
	}
	if len(res.Resolved) != 1 || res.Resolved[0].Name != "a" {
		t.Fatalf("got resolved=%+v, want only gl skill 'a'", res.Resolved)
	}
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Message, "belongs to provider gitlab") {
		t.Fatalf("got errors=%+v, want cross-provider refusal for bb ref", res.Errors)
	}
	if len(bb.Requests()) != 0 {
		t.Errorf("Bitbucket received %d requests for refused ?token=GL_GRP, want 0", len(bb.Requests()))
	}

	// Additional foreign prefix and default-key pairs.
	foreignCases := []struct {
		uri         string
		wantForeign string
	}{
		{"bb://ws/r/s@main?token=GITLAB_TOKEN", "gitlab"},
		{"gl://grp/p/a@main?token=GITHUB_TOKEN", "github"},
		{"gl://grp/p/a@main?token=GH_ACME", "github"},
		{"gl://grp/p/a@main?token=BB_WS", "bitbucket"},
		{"ado://org/proj/repo/s@main?token=BITBUCKET_TOKEN", "bitbucket"},
		{"bb://ws/r/s@main?token=ADO_ORG", "azuredevops"},
		{"bb://ws/r/s@main?token=AZURE_DEVOPS_EXT_PAT", "azuredevops"},
	}
	for _, tc := range foreignCases {
		t.Run(tc.uri, func(t *testing.T) {
			r, err := resolver.Resolve(context.Background(), []api.SkillReference{{URI: tc.uri}}, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve error: %v", err)
			}
			if len(r.Resolved) != 0 || len(r.Errors) != 1 {
				t.Fatalf("got resolved=%d errors=%+v, want 0 resolved and 1 error", len(r.Resolved), r.Errors)
			}
			if !strings.Contains(r.Errors[0].Message, "belongs to provider "+tc.wantForeign) {
				t.Errorf("error = %q, want mention of %q", r.Errors[0].Message, tc.wantForeign)
			}
		})
	}
}

func TestSCMSkillResolver_ADOSpecialCharPathRoundTrip(t *testing.T) {
	const sha = "5555555555555555555555555555555555555555"
	ado := adofake.New()
	defer ado.Close()
	repo := adofake.NewRepo("org", "proj", "repo")
	repo.Branches["main"] = sha
	repo.AddCommit(sha, map[string][]byte{
		"custom/c++/SKILL.md":           []byte("# C++\n"),
		"custom/a&b/SKILL.md":           []byte("# A&B\n"),
		"custom/100%/SKILL.md":          []byte("# 100%\n"),
		"custom/café c++ & co/SKILL.md": []byte("# Cafe\n"),
	})
	ado.AddRepo(repo)

	reg := buildFakeSCMRegistry(t, nil, ado, nil)
	resolver := NewSCMSkillResolver(reg, nil, nil, nil)
	resolver.envLookup = func(string) string { return "" }

	tests := []struct {
		name     string
		rawInput string
		wantBody string
	}{
		{"plus", "https://dev.azure.com/org/proj/_git/repo?path=/custom/c%2B%2B&version=GBmain", "# C++\n"},
		{"ampersand", "https://dev.azure.com/org/proj/_git/repo?path=/custom/a%26b&version=GBmain", "# A&B\n"},
		{"percent", "https://dev.azure.com/org/proj/_git/repo?path=/custom/100%25&version=GBmain", "# 100%\n"},
		{"space_and_non_ascii", "https://dev.azure.com/org/proj/_git/repo?path=/custom/caf%C3%A9%20c%2B%2B%20%26%20co&version=GBmain", "# Cafe\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			norm, err := api.NormalizeSkillURI(tc.rawInput)
			if err != nil {
				t.Fatalf("NormalizeSkillURI(%q) error: %v", tc.rawInput, err)
			}
			res, err := resolver.Resolve(context.Background(), []api.SkillReference{{URI: norm}}, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve(%q) error: %v", norm, err)
			}
			if len(res.Errors) != 0 || len(res.Resolved) != 1 {
				t.Fatalf("got resolved=%d errors=%+v, want 1 resolved", len(res.Resolved), res.Errors)
			}
			if len(res.Resolved[0].Files) != 1 || string(res.Resolved[0].Files[0].Content) != tc.wantBody {
				t.Errorf("resolved files = %+v, want SKILL.md with body %q", res.Resolved[0].Files, tc.wantBody)
			}
		})
	}
}

// TestBrokerSkillResolvers_ExhaustiveCrossProviderMatrix tests the full 4x9
// (36-cell) matrix of (ref provider: gh, gl, ado, bb) x (?token= name/value
// class, including shared non-prefixed secret names across two providers)
// across BOTH GitHubSkillResolver and SCMSkillResolver wired through
// RoutingSkillResolver against fake HTTP servers for all four providers.
//
// For every refused cell, it asserts that resolution fails AND that zero
// Authorization headers / zero requests reach the target provider's fake server.
func TestBrokerSkillResolvers_ExhaustiveCrossProviderMatrix(t *testing.T) {
	const sha = "6666666666666666666666666666666666666666"
	ghShaped := "ghp_" + strings.Repeat("aB3_", 9)
	glShaped := "glpat-" + strings.Repeat("xY9_", 5)
	bbShaped := "ATCTT" + "3xFfGN0" + strings.Repeat("Cd45", 4) + "=0123"
	adoOpaque := strings.Repeat("a2b3", 13)

	ghBody := []byte("# GH\n")
	ghBlobHeader := fmt.Sprintf("blob %d\x00", len(ghBody))
	ghBlobSum := sha1.Sum(append([]byte(ghBlobHeader), ghBody...))
	ghBlobSHA := hex.EncodeToString(ghBlobSum[:])

	type fakeGH struct {
		srv   *httptest.Server
		mu    sync.Mutex
		auths []string
	}
	newFakeGH := func(t *testing.T) *fakeGH {
		t.Helper()
		f := &fakeGH{}
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.auths = append(f.auths, r.Header.Get("Authorization"))
			f.mu.Unlock()
			switch {
			case strings.Contains(r.URL.Path, "/commits/"):
				_, _ = w.Write([]byte(sha))
			case strings.Contains(r.URL.Path, "/git/trees/"):
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sha": sha,
					"tree": []map[string]any{
						{"path": "SKILL.md", "mode": "100644", "type": "blob", "size": len(ghBody), "sha": ghBlobSHA},
					},
				})
			case strings.HasPrefix(r.URL.Path, "/raw/"):
				_, _ = w.Write(ghBody)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		f.srv = httptest.NewServer(mux)
		t.Cleanup(f.srv.Close)
		return f
	}
	ghAuths := func(f *fakeGH) []string {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := make([]string, len(f.auths))
		copy(out, f.auths)
		return out
	}

	type providerSpec struct {
		name                  string
		provider              scm.Provider
		bareRef               string
		tokenRefBase          string
		ownConvKey            string
		ownDefKey             string
		ownValidName          string
		ownValidVal           string
		foreignProvider       scm.Provider
		foreignBareRef        string
		foreignConvKey        string
		foreignPrefixKey      string
		foreignDefKey         string
		sharedForeignProvider scm.Provider
		sharedForeignRef      string
		sharedForeignVal      string
	}

	specs := []providerSpec{
		{
			name:                  "gh",
			provider:              scm.GitHub,
			bareRef:               "gh://acme/tools/a@main",
			tokenRefBase:          "gh://other/repo/s@main",
			ownConvKey:            "GH_ACME",
			ownDefKey:             "GITHUB_TOKEN",
			ownValidName:          "CUSTOM_GH_TOK",
			ownValidVal:           ghShaped,
			foreignProvider:       scm.GitLab,
			foreignBareRef:        "gl://grp/p/a@main",
			foreignConvKey:        "GL_GRP",
			foreignPrefixKey:      "GL_FOREIGN",
			foreignDefKey:         "GITLAB_TOKEN",
			sharedForeignProvider: scm.GitLab,
			sharedForeignRef:      "gl://other/repo/s@main",
			sharedForeignVal:      glShaped,
		},
		{
			name:                  "gl",
			provider:              scm.GitLab,
			bareRef:               "gl://grp/p/a@main",
			tokenRefBase:          "gl://other/repo/s@main",
			ownConvKey:            "GL_GRP",
			ownDefKey:             "GITLAB_TOKEN",
			ownValidName:          "CUSTOM_GL_TOK",
			ownValidVal:           glShaped,
			foreignProvider:       scm.GitHub,
			foreignBareRef:        "gh://acme/tools/a@main",
			foreignConvKey:        "GH_ACME",
			foreignPrefixKey:      "GH_FOREIGN",
			foreignDefKey:         "GITHUB_TOKEN",
			sharedForeignProvider: scm.GitHub,
			sharedForeignRef:      "gh://other/repo/s@main",
			sharedForeignVal:      ghShaped,
		},
		{
			name:                  "ado",
			provider:              scm.AzureDevOps,
			bareRef:               "ado://org/proj/repo/a@main",
			tokenRefBase:          "ado://other/proj/repo/s@main",
			ownConvKey:            "ADO_ORG",
			ownDefKey:             "AZURE_DEVOPS_EXT_PAT",
			ownValidName:          "ADO_CUSTOM_PAT",
			ownValidVal:           adoOpaque,
			foreignProvider:       scm.Bitbucket,
			foreignBareRef:        "bb://ws/repo/a@main",
			foreignConvKey:        "BB_WS",
			foreignPrefixKey:      "BB_FOREIGN",
			foreignDefKey:         "BITBUCKET_TOKEN",
			sharedForeignProvider: scm.Bitbucket,
			sharedForeignRef:      "bb://other/repo/s@main",
			sharedForeignVal:      bbShaped,
		},
		{
			name:                  "bb",
			provider:              scm.Bitbucket,
			bareRef:               "bb://ws/repo/a@main",
			tokenRefBase:          "bb://other/repo/s@main",
			ownConvKey:            "BB_WS",
			ownDefKey:             "BITBUCKET_TOKEN",
			ownValidName:          "CUSTOM_BB_TOK",
			ownValidVal:           bbShaped,
			foreignProvider:       scm.AzureDevOps,
			foreignBareRef:        "ado://org/proj/repo/a@main",
			foreignConvKey:        "ADO_ORG",
			foreignPrefixKey:      "ADO_FOREIGN",
			foreignDefKey:         "AZURE_DEVOPS_EXT_PAT",
			sharedForeignProvider: scm.GitLab,
			sharedForeignRef:      "gl://other/repo/s@main",
			sharedForeignVal:      glShaped,
		},
	}

	for _, sp := range specs {
		type cell struct {
			class           string
			refs            []string
			creds           map[string]string
			wantTargetOK    bool
			wantForeignOK   bool
			foreignProvider scm.Provider
			wantErrSubstr   string
		}
		cells := []cell{
			{
				class:        "own_convention_key",
				refs:         []string{sp.tokenRefBase + "?token=" + sp.ownConvKey},
				creds:        map[string]string{sp.ownConvKey: "own-conv-token"},
				wantTargetOK: true,
			},
			{
				class:        "own_default_key",
				refs:         []string{sp.tokenRefBase + "?token=" + sp.ownDefKey},
				creds:        map[string]string{sp.ownDefKey: "own-def-token"},
				wantTargetOK: true,
			},
			{
				class:           "foreign_convention_key_with_foreign_bare_ref",
				refs:            []string{sp.foreignBareRef, sp.tokenRefBase + "?token=" + sp.foreignConvKey},
				creds:           map[string]string{sp.foreignConvKey: "foreign-conv-secret"},
				wantTargetOK:    false,
				wantForeignOK:   true,
				foreignProvider: sp.foreignProvider,
				wantErrSubstr:   "belongs to provider " + string(sp.foreignProvider),
			},
			{
				class:         "foreign_prefix_name",
				refs:          []string{sp.tokenRefBase + "?token=" + sp.foreignPrefixKey},
				creds:         map[string]string{sp.foreignPrefixKey: "foreign-prefix-secret"},
				wantTargetOK:  false,
				wantErrSubstr: "belongs to provider " + string(sp.foreignProvider),
			},
			{
				class:           "foreign_default_key",
				refs:            []string{sp.foreignBareRef, sp.tokenRefBase + "?token=" + sp.foreignDefKey},
				creds:           map[string]string{sp.foreignDefKey: "foreign-def-secret"},
				wantTargetOK:    false,
				wantForeignOK:   true,
				foreignProvider: sp.foreignProvider,
				wantErrSubstr:   "belongs to provider " + string(sp.foreignProvider),
			},
			{
				class:         "arbitrary_name_openai",
				refs:          []string{sp.tokenRefBase + "?token=OPENAI_API_KEY"},
				creds:         map[string]string{}, // withheld by Hub
				wantTargetOK:  false,
				wantErrSubstr: "not found in ProvisionCredentials",
			},
			{
				class:        "own_token_shaped_value",
				refs:         []string{sp.tokenRefBase + "?token=" + sp.ownValidName},
				creds:        map[string]string{sp.ownValidName: sp.ownValidVal},
				wantTargetOK: true,
			},
			{
				class:         "foreign_token_shaped_value",
				refs:          []string{sp.tokenRefBase + "?token=CUSTOM_FOREIGN_VAL"},
				creds:         map[string]string{}, // withheld by Hub
				wantTargetOK:  false,
				wantErrSubstr: "not found in ProvisionCredentials",
			},
			{
				class:           "shared_non_prefixed_name",
				refs:            []string{sp.sharedForeignRef + "?token=TEAM_TOKEN", sp.tokenRefBase + "?token=TEAM_TOKEN"},
				creds:           map[string]string{"TEAM_TOKEN": sp.sharedForeignVal},
				wantTargetOK:    false,
				wantForeignOK:   true,
				foreignProvider: sp.sharedForeignProvider,
				wantErrSubstr:   "is not a " + string(sp.provider) + " credential",
			},
		}

		for _, c := range cells {
			t.Run(sp.name+"/"+c.class, func(t *testing.T) {
				gh := newFakeGH(t)

				gl := gitlabfake.New()
				t.Cleanup(gl.Close)
				for _, path := range []string{"grp/p", "other/repo"} {
					r := gitlabfake.NewRepo(path)
					r.AcceptedTokens = []string{"own-conv-token", "own-def-token", "foreign-conv-secret", "foreign-def-secret", glShaped}
					r.Branches["main"] = sha
					r.AddCommit(sha, map[string][]byte{
						"skills/a/SKILL.md": []byte("# GL A\n"),
						"skills/s/SKILL.md": []byte("# GL S\n"),
					})
					gl.AddRepo(r)
				}

				ado := adofake.New()
				t.Cleanup(ado.Close)
				for _, org := range []string{"org", "other"} {
					r := adofake.NewRepo(org, "proj", "repo")
					r.AcceptedTokens = []string{"own-conv-token", "own-def-token", "foreign-conv-secret", "foreign-def-secret", adoOpaque}
					r.Branches["main"] = sha
					r.AddCommit(sha, map[string][]byte{
						"skills/a/SKILL.md": []byte("# ADO A\n"),
						"skills/s/SKILL.md": []byte("# ADO S\n"),
					})
					ado.AddRepo(r)
				}

				bb := bitbucketfake.New()
				t.Cleanup(bb.Close)
				for _, ws := range []string{"ws", "other"} {
					r := bitbucketfake.NewRepo(ws, "repo")
					r.AcceptedTokens = []string{"own-conv-token", "own-def-token", "foreign-conv-secret", "foreign-def-secret", bbShaped}
					r.Branches["main"] = sha
					r.AddCommit(sha, map[string][]byte{
						"skills/a/SKILL.md": []byte("# BB A\n"),
						"skills/s/SKILL.md": []byte("# BB S\n"),
					})
					bb.AddRepo(r)
				}

				ghResolver := &GitHubSkillResolver{
					httpClient:           gh.srv.Client(),
					apiBase:              gh.srv.URL,
					rawBase:              gh.srv.URL + "/raw",
					token:                c.creds["GITHUB_TOKEN"],
					provisionCredentials: c.creds,
				}
				reg := buildFakeSCMRegistry(t, gl, ado, bb)
				scmResolver := NewSCMSkillResolver(reg, nil, c.creds, nil)
				scmResolver.envLookup = func(string) string { return "" }

				router := NewRoutingSkillResolver(nil)
				router.Register("gh", ghResolver)
				router.Register("gl", scmResolver)
				router.Register("ado", scmResolver)
				router.Register("bb", scmResolver)

				var refs []api.SkillReference
				for _, u := range c.refs {
					refs = append(refs, api.SkillReference{URI: u})
				}
				res, err := router.Resolve(context.Background(), refs, ResolveOpts{})
				if err != nil {
					t.Fatalf("Resolve error: %v", err)
				}

				reqCount := func(p scm.Provider) int {
					switch p {
					case scm.GitHub:
						return len(ghAuths(gh))
					case scm.GitLab:
						return len(gl.Requests())
					case scm.AzureDevOps:
						return len(ado.Requests())
					case scm.Bitbucket:
						return len(bb.Requests())
					default:
						return 0
					}
				}

				if c.wantTargetOK {
					if len(res.Errors) != 0 || len(res.Resolved) != 1 {
						t.Fatalf("expected target ref to resolve cleanly; got resolved=%d errors=%+v", len(res.Resolved), res.Errors)
					}
					if reqCount(sp.provider) == 0 {
						t.Errorf("expected requests to target provider %s, got 0", sp.provider)
					}
					for _, other := range []scm.Provider{scm.GitHub, scm.GitLab, scm.AzureDevOps, scm.Bitbucket} {
						if other == sp.provider {
							continue
						}
						if n := reqCount(other); n != 0 {
							t.Errorf("unrelated provider %s received %d requests, want 0", other, n)
						}
					}
					return
				}

				// Refused cell: target provider MUST receive 0 requests (no Authorization header).
				if n := reqCount(sp.provider); n != 0 {
					t.Errorf("target provider %s received %d requests for refused ?token= ref, want 0", sp.provider, n)
				}
				if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Message, c.wantErrSubstr) {
					t.Fatalf("got errors=%+v, want 1 error containing %q", res.Errors, c.wantErrSubstr)
				}
				if c.wantForeignOK {
					if len(res.Resolved) != 1 {
						t.Fatalf("expected foreign ref to resolve cleanly; got resolved=%d", len(res.Resolved))
					}
					if reqCount(c.foreignProvider) == 0 {
						t.Errorf("expected foreign ref to hit %s, got 0 requests", c.foreignProvider)
					}
				} else if len(res.Resolved) != 0 {
					t.Fatalf("expected 0 resolved skills, got %d", len(res.Resolved))
				}

				// Also assert GitHubSkillResolver.CredentialForURI returns "" on refused gh:// cells.
				if sp.provider == scm.GitHub {
					targetURI := c.refs[len(c.refs)-1]
					if tok := ghResolver.CredentialForURI(targetURI); tok != "" {
						t.Errorf("CredentialForURI(%q) = non-empty, want empty for refused cell", targetURI)
					}
				}
			})
		}
	}
}

// TestGitHubSkillResolver_LegacyClassicPATUnderGHPrefix verifies that a gh://
// ref naming another owner's GH_* convention key via ?token= (e.g.
// gh://other/repo/s?token=GH_ACME alongside a bare gh://acme/tools/a ref)
// continues to accept a legacy unprefixed 40-hex classic GitHub PAT, matching
// main and the GL_/ADO_/BB_ prefix rule.
func TestGitHubSkillResolver_LegacyClassicPATUnderGHPrefix(t *testing.T) {
	const (
		sha       = "7777777777777777777777777777777777777777"
		legacyPAT = "0123456789abcdef0123456789abcdef01234567"
	)
	body := []byte("# Legacy GH\n")
	blobHdr := fmt.Sprintf("blob %d\x00", len(body))
	blobSum := sha1.Sum(append([]byte(blobHdr), body...))
	blobSHA := hex.EncodeToString(blobSum[:])

	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/commits/"):
			_, _ = w.Write([]byte(sha))
		case strings.Contains(r.URL.Path, "/git/trees/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha": sha,
				"tree": []map[string]any{
					{"path": "SKILL.md", "mode": "100644", "type": "blob", "size": len(body), "sha": blobSHA},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/raw/"):
			_, _ = w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := &GitHubSkillResolver{
		httpClient: srv.Client(),
		apiBase:    srv.URL,
		rawBase:    srv.URL + "/raw",
		provisionCredentials: map[string]string{
			"GH_ACME": legacyPAT,
		},
	}

	const (
		bareURI  = "gh://acme/tools/a@main"
		otherURI = "gh://other/repo/s@main?token=GH_ACME"
	)
	res, err := r.Resolve(context.Background(), []api.SkillReference{
		{URI: bareURI},
		{URI: otherURI},
	}, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve error: %v", err)
	}
	if len(res.Errors) != 0 || len(res.Resolved) != 2 {
		t.Fatalf("got resolved=%d errors=%+v, want 2 resolved and 0 errors", len(res.Resolved), res.Errors)
	}
	if got := r.CredentialForURI(otherURI); got != legacyPAT {
		t.Errorf("CredentialForURI(%q) = %q, want legacy PAT", otherURI, got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auths) == 0 {
		t.Fatal("expected authenticated requests to fake GitHub server, got 0")
	}
	for _, a := range auths {
		if a != "Bearer "+legacyPAT {
			t.Errorf("Authorization = %q, want %q", a, "Bearer "+legacyPAT)
		}
	}
}
