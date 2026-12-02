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

package scm_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
)

var updateWebFixture = flag.Bool("update", false, "regenerate pkg/scm/testdata/saas_providers_fixture.json")

type webFixtureProvider struct {
	Provider       string   `json:"provider"`
	DisplayName    string   `json:"displayName"`
	WebHost        string   `json:"webHost"`
	WebHostAliases []string `json:"webHostAliases"`
	GitHosts       []string `json:"gitHosts"`
	DefaultToken   string   `json:"defaultTokenEnv"`
	TokenKeyPrefix string   `json:"tokenKeyPrefix"`
}

type webFixtureParseCase struct {
	Input     string   `json:"input"`
	Provider  string   `json:"provider"`
	Host      string   `json:"host"`
	Path      []string `json:"path"`
	Canonical string   `json:"canonical"`
	Error     string   `json:"error"`
}

type webFixtureHostLookupCase struct {
	Host            string `json:"host"`
	LookupProvider  string `json:"lookupProvider"`
	WebHostProvider string `json:"webHostProvider"`
}

type webFixture struct {
	Providers        []webFixtureProvider       `json:"providers"`
	HostLookupCases  []webFixtureHostLookupCase `json:"hostLookupCases"`
	ParseRemoteCases []webFixtureParseCase      `json:"parseRemoteCases"`
}

func buildWebFixture() webFixture {
	tbl := scm.DefaultHostTable()
	entries := tbl.Entries()
	providers := make([]webFixtureProvider, 0, len(entries))
	for _, e := range entries {
		aliases := e.WebHostAliases
		if aliases == nil {
			aliases = []string{}
		}
		gitHosts := e.GitHosts
		if gitHosts == nil {
			gitHosts = []string{}
		}
		providers = append(providers, webFixtureProvider{
			Provider:       string(e.Provider),
			DisplayName:    e.Provider.DisplayName(),
			WebHost:        e.WebHost,
			WebHostAliases: aliases,
			GitHosts:       gitHosts,
			DefaultToken:   e.Provider.GitAuth().EnvName,
			TokenKeyPrefix: scmauth.Prefix(e.Provider),
		})
	}

	lookupHosts := []string{
		"github.com",
		"GITHUB.COM",
		"ssh.github.com",
		"gitlab.com",
		"altssh.gitlab.com",
		"dev.azure.com",
		"ssh.dev.azure.com",
		"acme.visualstudio.com",
		"vs-ssh.visualstudio.com",
		"a.b.visualstudio.com",
		"visualstudio.com",
		"bitbucket.org",
		"altssh.bitbucket.org",
		"git.example.com",
		"",
	}
	hostLookupCases := make([]webFixtureHostLookupCase, 0, len(lookupHosts))
	for _, h := range lookupHosts {
		var lp, wp string
		if e, ok := tbl.Lookup(h); ok {
			lp = string(e.Provider)
		}
		if e, ok := tbl.LookupWebHost(h); ok {
			wp = string(e.Provider)
		}
		hostLookupCases = append(hostLookupCases, webFixtureHostLookupCase{
			Host:            h,
			LookupProvider:  lp,
			WebHostProvider: wp,
		})
	}

	remoteInputs := []string{
		// GitHub
		"https://github.com/acme/api.git",
		"https://github.com/acme/api",
		"git@github.com:acme/api.git",
		"ssh://git@ssh.github.com:443/acme/api.git",
		"https://github.com/acme/api/extra",
		// GitLab
		"https://gitlab.com/grp/proj.git",
		"https://gitlab.com/grp/sub/deep/proj.git",
		"https://gitlab.com/grp/sub/proj/-/tree/main/templates",
		"git@gitlab.com:grp/sub/proj.git",
		"ssh://git@altssh.gitlab.com:443/grp/proj.git",
		"https://gitlab.com/onlyone",
		// Azure DevOps
		"https://dev.azure.com/acme/proj/_git/repo",
		"https://acme@dev.azure.com/acme/proj/_git/repo",
		"https://dev.azure.com/acme/_git/repo",
		"https://acme.visualstudio.com/proj/_git/repo",
		"https://acme.visualstudio.com/DefaultCollection/proj/_git/repo",
		"https://acme.visualstudio.com/_git/repo",
		"git@ssh.dev.azure.com:v3/acme/proj/repo",
		"ssh://git@ssh.dev.azure.com/v3/acme/proj/repo",
		"acme@vs-ssh.visualstudio.com:v3/acme/proj/repo",
		"https://dev.azure.com/acme/proj/repo",
		// Bitbucket
		"https://bitbucket.org/ws/repo.git",
		"https://user@bitbucket.org/ws/repo.git",
		"git@bitbucket.org:ws/repo.git",
		"ssh://git@altssh.bitbucket.org:443/ws/repo.git",
		"https://bitbucket.org/ws/repo/extra",
		// Unknown host (still parses host+path)
		"https://git.internal.example/team/repo.git",
		"git@git.internal.example:team/repo.git",
		// Percent-encoded, space, non-ASCII, %2F, and dot-segment cases per provider
		// GitHub
		"https://github.com/acme/my%20repo",
		"https://github.com/acme/my repo",
		"https://github.com/acme/caf%C3%A9",
		"https://github.com/acme/café",
		"https://github.com/acme/api%2Fx",
		"https://github.com/a/b/../c",
		"https://github.com/a/b/%2E%2E/c",
		"https://github.com/acme/./api",
		"https://github.com/acme/%zz",
		// GitLab
		"https://gitlab.com/grp/my%20proj.git",
		"https://gitlab.com/grp/my proj",
		"https://gitlab.com/grp/caf%C3%A9/proj",
		"https://gitlab.com/grp/sub%2Fx/proj",
		"https://gitlab.com/grp/sub/../proj",
		"https://gitlab.com/grp/./proj",
		// Azure DevOps
		"https://dev.azure.com/org/My%20Project/_git/repo",
		"https://dev.azure.com/org/My Project/_git/My Repo",
		"https://dev.azure.com/org/Caf%C3%A9%20Proj/_git/repo",
		"https://acme.visualstudio.com/My%20Project/_git/My%20Repo",
		"https://dev.azure.com/org/proj%2Fx/_git/repo",
		"https://dev.azure.com/org/a/../proj/_git/repo",
		"https://dev.azure.com/org/./proj/_git/repo",
		// Bitbucket
		"https://bitbucket.org/ws/my%20repo.git",
		"https://bitbucket.org/ws/my repo",
		"https://bitbucket.org/ws/caf%C3%A9",
		"https://bitbucket.org/ws/repo%2Fx",
		"https://bitbucket.org/ws/a/../repo",
		"https://bitbucket.org/ws/./repo",
		// Invalid inputs
		"",
		"/local/path/repo",
		"./relative/repo",
		"ftp://github.com/acme/api",
		"https://github.com/acme/../api",
		"not-a-remote",
	}
	parseCases := make([]webFixtureParseCase, 0, len(remoteInputs))
	for _, in := range remoteInputs {
		repo, err := scm.ParseRemote(in, tbl)
		var errCode string
		switch {
		case err == nil:
			errCode = ""
		case errors.Is(err, scm.ErrUnknownProvider):
			errCode = "unknown_provider"
		case errors.Is(err, scm.ErrInvalidRemote):
			errCode = "invalid_remote"
		default:
			errCode = err.Error()
		}
		path := []string(repo.Path)
		if path == nil {
			path = []string{}
		}
		parseCases = append(parseCases, webFixtureParseCase{
			Input:     in,
			Provider:  string(repo.Provider),
			Host:      repo.Host,
			Path:      path,
			Canonical: repo.Canonical(),
			Error:     errCode,
		})
	}

	return webFixture{
		Providers:        providers,
		HostLookupCases:  hostLookupCases,
		ParseRemoteCases: parseCases,
	}
}

// TestWebFixtureParity pins pkg/scm/testdata/saas_providers_fixture.json to
// pkg/scm's built-in SaaS host table and ParseRemote behavior. The web unit
// test (web/src/shared/scm.test.ts) reads the same JSON file so backend and
// frontend SCM provider tables and URL parsers cannot drift silently.
func TestWebFixtureParity(t *testing.T) {
	fixturePath := filepath.Join("testdata", "saas_providers_fixture.json")
	want, err := json.MarshalIndent(buildWebFixture(), "", "  ")
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	want = append(want, '\n')

	if *updateWebFixture {
		if err := os.MkdirAll(filepath.Dir(fixturePath), 0o755); err != nil {
			t.Fatalf("mkdir testdata: %v", err)
		}
		if err := os.WriteFile(fixturePath, want, 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		return
	}

	got, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test -buildvcs=false ./pkg/scm -run TestWebFixtureParity -update`)", fixturePath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is out of date with pkg/scm; run `go test -buildvcs=false ./pkg/scm -run TestWebFixtureParity -update` and sync web/src/shared/scm.ts", fixturePath)
	}
}
