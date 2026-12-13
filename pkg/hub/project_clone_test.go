//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ──────────────────────────────────────────────────────────────────────
// Happy Path Tests
// ──────────────────────────────────────────────────────────────────────

func TestProjectClone_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)
	ctx := context.Background()

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]string{"name": "Cloned Project"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// New identity
	assert.NotEqual(t, src.ID, clone.ID)
	assert.NotEqual(t, src.Slug, clone.Slug)
	assert.Equal(t, DevUserID, clone.OwnerID)
	assert.Equal(t, DevUserID, clone.CreatedBy)

	// Settings annotations copied
	assert.Equal(t, "claude-sonnet", clone.Annotations["scion.io/default-model"])
	assert.Equal(t, "100", clone.Annotations["scion.io/default-max-turns"])
	assert.Equal(t, "my-config", clone.Annotations["scion.io/default-harness-config"])

	// Git remote copied
	assert.Equal(t, src.GitRemote, clone.GitRemote)

	// The source's default broker is not a provider of the clone, so the
	// clone has no default.
	assert.Empty(t, clone.DefaultRuntimeBrokerID)

	// SharedDirs copied
	require.Len(t, clone.SharedDirs, 1)
	assert.Equal(t, "data", clone.SharedDirs[0].Name)

	// GitIdentity copied
	require.NotNil(t, clone.GitIdentity)
	assert.Equal(t, "Bot", clone.GitIdentity.Name)

	// Labels copied (minus scion.io/* prefix and workspace-mode re-derived)
	assert.Equal(t, "backend", clone.Labels["team"])
	// per-agent is the default — not stored as an explicit label (only shared
	// and worktree-per-agent are re-derived as labels).
	assert.Equal(t, "https://github.com/test/repo.git", clone.Labels["scion.dev/clone-url"])

	// Groups created
	agentsGroup, err := s.GetGroupBySlug(ctx, "project:"+clone.Slug+":agents")
	require.NoError(t, err)
	assert.Equal(t, clone.ID, agentsGroup.ProjectID)

	membersGroup, err := s.GetGroupBySlug(ctx, "project:"+clone.Slug+":members")
	require.NoError(t, err)
	assert.Equal(t, clone.ID, membersGroup.ProjectID)

	// Env vars copied (non-secret only)
	cloneEnvVars, err := s.ListEnvVars(ctx, store.EnvVarFilter{
		Scope:   store.ScopeProject,
		ScopeID: clone.ID,
	})
	require.NoError(t, err)
	envKeys := make(map[string]string)
	for _, ev := range cloneEnvVars {
		envKeys[ev.Key] = ev.Value
	}
	assert.Equal(t, "https://api.example.com", envKeys["API_URL"])
	assert.Equal(t, "token-value-123", envKeys["MASKED_TOKEN"]) // Sensitive is copied
	assert.NotContains(t, envKeys, "SECRET_KEY")                // Secret is NOT copied

	// Skill injections copied
	cloneSkills, err := s.ListSkillInjections(ctx, store.SkillInjectionScopeProject, clone.ID)
	require.NoError(t, err)
	require.Len(t, cloneSkills, 2)

	// Pre-start hook — only active is copied
	activeHook, err := s.GetActiveProjectPreStartHook(ctx, clone.ID)
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/bash\necho setup", activeHook.Script)
	assert.NotEqual(t, src.ID, activeHook.ProjectID)

	// Verify only one hook exists (not the archived one)
	allHooks, err := s.ListProjectPreStartHooks(ctx, clone.ID)
	require.NoError(t, err)
	activeCount := 0
	for _, h := range allHooks {
		if h.Status == store.ProjectPreStartHookStatusActive {
			activeCount++
		}
	}
	assert.Equal(t, 1, activeCount, "only one active hook should exist")

	// Harness config slug preserved and resolves in new project
	cloneHCs, err := s.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
		Scope:   store.HarnessConfigScopeProject,
		ScopeID: clone.ID,
	}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	require.Len(t, cloneHCs.Items, 1)
	assert.Equal(t, "my-config", cloneHCs.Items[0].Slug)
	assert.NotEqual(t, src.ID, cloneHCs.Items[0].ScopeID)
	assert.Equal(t, clone.ID, cloneHCs.Items[0].ScopeID)

	// Template copied
	cloneTpls, err := s.ListTemplates(ctx, store.TemplateFilter{
		Scope:   store.TemplateScopeProject,
		ScopeID: clone.ID,
	}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	require.Len(t, cloneTpls.Items, 1)
	assert.Equal(t, "my-template", cloneTpls.Items[0].Slug)
}

func TestProjectClone_GitRemoteOverride(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)

	overrideURL := "https://github.com/other-org/other-repo.git"

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]interface{}{"name": "Override Remote", "gitRemote": overrideURL})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// The clone should have the overridden git remote (normalized), not the source's
	assert.NotEqual(t, src.GitRemote, clone.GitRemote)
	// NormalizeGitRemote strips scheme and .git suffix
	assert.Equal(t, "github.com/other-org/other-repo", clone.GitRemote)
}

// TestProjectClone_GitRemoteOverride_RederivesSourceLabels guards the OQ-1 bug
// (ptone/scion#2702): the template's scion.dev/clone-url label takes precedence
// over GitRemote, so a copied clone-url made a gitRemote override ineffective
// — agents still cloned the template's repository.
func TestProjectClone_GitRemoteOverride_RederivesSourceLabels(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)
	ctx := context.Background()

	// Make the template's source labels clearly template-specific.
	src.Labels[store.LabelSourceURL] = "git@github.com:test/repo.git"
	src.Labels[store.LabelDefaultBranch] = "develop"
	require.NoError(t, s.UpdateProject(ctx, src))

	overrideURL := "git@github.com:other-org/other-repo.git"
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]interface{}{"name": "Override Labels", "gitRemote": overrideURL})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	assert.Equal(t, "github.com/other-org/other-repo", clone.GitRemote)
	assert.Equal(t, "https://github.com/other-org/other-repo.git", clone.Labels[store.LabelCloneURL])
	assert.Equal(t, overrideURL, clone.Labels[store.LabelSourceURL])
	assert.Equal(t, "main", clone.Labels[store.LabelDefaultBranch])
	// Unrelated labels are still copied.
	assert.Equal(t, "backend", clone.Labels["team"])

	// The persisted row matches the response.
	stored, err := s.GetProject(ctx, clone.ID)
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/other-org/other-repo.git", stored.Labels[store.LabelCloneURL])

	// Agent create resolves the overridden repository, not the template's.
	agent := &store.Agent{ID: api.NewUUID(), AppliedConfig: &store.AgentAppliedConfig{}}
	require.NoError(t, srv.populateAgentConfig(ctx, agent, stored, nil))
	require.NotNil(t, agent.AppliedConfig.GitClone)
	assert.Equal(t, "https://github.com/other-org/other-repo.git", agent.AppliedConfig.GitClone.URL)
	assert.Equal(t, "main", agent.AppliedConfig.GitClone.Branch)
}

// TestProjectClone_GitRemoteOverride_SameRemoteKeepsLabels checks that an
// "override" naming the template's own repository (in any URL form) is not
// treated as a change: the template's clone-url and branch are kept.
func TestProjectClone_GitRemoteOverride_SameRemoteKeepsLabels(t *testing.T) {
	for _, remote := range []string{
		"git@github.com:test/repo.git",
		// An explicit default port names the same repository (r4).
		"https://github.com:443/test/repo",
		"github.com:443/test/repo",
	} {
		t.Run(remote, func(t *testing.T) {
			srv, s := testServer(t)
			src := createSourceProject(t, srv, s)
			ctx := context.Background()

			src.Labels[store.LabelDefaultBranch] = "develop"
			require.NoError(t, s.UpdateProject(ctx, src))

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
				map[string]interface{}{"name": "Same Remote", "gitRemote": remote})
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

			var clone store.Project
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

			assert.Equal(t, "github.com/test/repo", clone.GitRemote)
			assert.Equal(t, "https://github.com/test/repo.git", clone.Labels[store.LabelCloneURL])
			assert.Equal(t, "develop", clone.Labels[store.LabelDefaultBranch])
			_, hasSource := clone.Labels[store.LabelSourceURL]
			assert.False(t, hasSource, "source-url must not be invented when the remote is unchanged")
		})
	}
}

// TestProjectClone_GitRemoteOverride_StripsCredentials checks that a token
// embedded in the override never reaches GitRemote or the readable git
// source labels, in the response or the persisted row.
func TestProjectClone_GitRemoteOverride_StripsCredentials(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]interface{}{
			"name":      "Token Override",
			"gitRemote": "https://x-access-token:ghp_SECRET@github.com/other-org/other-repo.git",
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "ghp_SECRET")
	assert.NotContains(t, rec.Body.String(), "x-access-token")

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))
	assert.Equal(t, "github.com/other-org/other-repo", clone.GitRemote)
	assert.Equal(t, "https://github.com/other-org/other-repo.git", clone.Labels[store.LabelCloneURL])
	assert.Equal(t, "https://github.com/other-org/other-repo.git", clone.Labels[store.LabelSourceURL])

	stored, err := s.GetProject(context.Background(), clone.ID)
	require.NoError(t, err)
	for k, v := range stored.Labels {
		assert.NotContains(t, v, "ghp_SECRET", "label %s", k)
	}
	assert.NotContains(t, stored.GitRemote, "ghp_SECRET")
}

// TestProjectClone_GitRemoteOverride_RejectsNonGitURL checks that an override
// that is not a remote git URL is a 400 and creates nothing.
func TestProjectClone_GitRemoteOverride_RejectsNonGitURL(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)
	ctx := context.Background()

	before, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)

	for _, remote := range []string{
		"/home/user/code/repo",
		"./repo",
		"../repo",
		"~/code/repo",
		"repo",
		"org/repo",
		"github.com",
		"https://github.com",
		"C:\\code\\repo",
		"file:///home/user/repo",
		"git@github.com",
		"alice:pw@github.com:org/repo",
		"alice@github.com:repo",
		"alice@github.com:/abs/path",
		"github.com:notaport/org/repo",
		"github.com:8443/repo",
		"localhost:8080/org/repo",
		// SCP without a login is not supported (documented in §5.3).
		"github.com:org/repo",
		// Unencoded '/' in the password: net/url cannot parse a host.
		"https://u:SECRET_P/w@github.com/org/repo",
		"https://u:SECRET_P/w@x@github.com/org/repo.git",
		"ssh://git:SECRET_P/w@github.com/org/repo.git",
		// A port then '@' in the path, and passwords with '/' that look
		// like (or almost like) a port: all ambiguous, all rejected
		// without storing anything (GCP#2368 review).
		"https://git.example.com:8443/org/repo@v1",
		"https://github.com:443/org/repo@v1",
		"https://[::1]:8443/org/repo@v1",
		"https://u:SECRET_P@git.example.com:8443/org/repo@v1",
		"https://u:8443/SECRET_P@github.com/org/repo",
		"https://u:0123/SECRET_P@github.com/org/repo",
		"https://u:/SECRET_P@github.com/org/repo",
		// '@' in the path would make credential stripping change the host.
		"https://github.com/org/x@evil.example/repo",
		"https://bad_host/org/repo",
		"https://[::1/org/repo",
		// '@' in the path must not swap the repository (r4).
		"https://github.com/org/repo@github.com/x",
		"https://u:SECRET_P@github.com/org/x@github.com/repo",
		"https://a/b@github.com/x",
		"git@github.com:org/repo@github.com/x",
		"github.com/org/repo@github.com/x",
		// Whitespace and control characters, in every form.
		"github.com/org/repo\nX",
		"git@github.com:org/repo\nX",
		"https://github.com/org/my repo",
		"https://github.com/org/repo\tx",
		"ssh://git@github.com/org/re\x00po",
		"https://github.com/org/r\u00a0epo",
		// Loose ports and hosts.
		"https://u:SECRET_P@github.com:/org/repo",
		"https://github.com:0443/org/repo",
		"https://github.com:0/org/repo",
		"https://github.com:65536/org/repo",
		"git.example.com:0443/team/repo",
		"https://-x.com/org/repo",
		"https://x-.example.com/org/repo",
		"git@-gitserver:org/repo",
		"-x.example.com/org/repo",
		// Dot and empty path segments, escaped or not, in every form (r5):
		// git would clone a different repository than GitRemote names.
		"https://github.com/org/../evil/repo",
		"https://github.com/org/%2e%2e/evil/repo",
		"https://github.com/org/%2E%2E/evil/repo",
		"https://github.com/./org/repo",
		"https://github.com//org/repo",
		"https://github.com/org//repo",
		"https://github.com/org/repo//",
		"ssh://git@github.com/org/../evil/repo.git",
		"git://github.com/org/./repo",
		"github.com/org/../evil/repo",
		"github.com/org/%2e%2e/evil/repo",
		"github.com//org/repo",
		"github.com/org//repo",
		"git@github.com:org/../evil/repo",
		"git@github.com:org/%2e%2e/evil/repo",
		"git@github.com:org//repo",
		"git@github.com:./org/repo",
		// Printable ASCII only (r5): format characters, homoglyphs and
		// non-ASCII hosts (IDN hosts must be punycode); escaped controls.
		"https://github.com/org/\u202erepo",
		"github.com/org/\u202erepo",
		"git@github.com:org/\u202erepo",
		"https://github.com/\u043erg/repo",
		"https://b\u00fccher.example/org/repo",
		"https://github.com/org/re%0Apo",
		"https://github.com/org/re%00po",
		"github.com/org/re%7Fpo",
		"git@github.com:org/re%1Fpo",
		// Web parity (#2713 r4 F1): %40 in the path, malformed escapes,
		// invalid IPv6, userinfo characters net/url rejects.
		"https://github.com/org/%40evil/repo",
		"github.com/org/re%40po/x",
		"git@github.com:org/%40x/repo",
		"https://github.com/org/re%zzpo",
		"https://github.com/org/repo%",
		"github.com/org/re%zpo",
		"git@github.com:org/repo%",
		"https://u:SECRET_%zz@github.com/org/repo",
		// %2F inside a segment, in every form (r6 R1).
		"https://github.com/a/o%2Fr",
		"https://github.com/org/o%2fr",
		"github.com/a/o%2Fr",
		"git@github.com:a/o%2Fr",
		// Characters outside the RFC 3986 path set, in every form (r6 R2).
		"https://github.com/org/r\\x",
		"github.com/org/r\\x",
		"git@github.com:org/r\\x",
		"https://github.com/org/r%5Cx",
		"https://github.com/org/re\"po",
		"https://github.com/org/re|po",
		"https://github.com/org/re^po",
		"https://github.com/org/re`po",
		"https://github.com/org/[repo]",
		"git@github.com:org/re{po}",
		"github.com/org/re<po>",
		"https://[1:2]/org/repo",
		"https://[:::]/org/repo",
		"https://[v1.x]/org/repo",
		"https://[1:2:3:4:5:6:7::8]/org/repo",
		"https://us\"er@h.example/o/r",
		"https://h.com\\@evil.com/o/r",
		// Only ASCII whitespace is trimmed (#2713 r4 F2/F3).
		"https://github.com/org/repo\u0085",
		"\ufeffhttps://github.com/org/repo",
		"https://github.com/org/repo\ufeff",
		"\u00a0github.com/org/repo",
	} {
		t.Run(remote, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
				map[string]interface{}{"name": "Bad Remote", "gitRemote": remote})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "gitRemote")
			assert.NotContains(t, rec.Body.String(), "SECRET_")
		})
	}

	after, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)
	assert.Equal(t, len(before.Items), len(after.Items), "a rejected override must not create a project")
}

// TestProjectClone_GitRemoteOverride_AcceptedForms checks the URL forms an
// override may use, including the scheme-less form GitRemote is stored in.
func TestProjectClone_GitRemoteOverride_AcceptedForms(t *testing.T) {
	for i, remote := range []string{
		"https://github.com/other-org/other-repo.git",
		"git@github.com:other-org/other-repo.git",
		"ssh://git@github.com/other-org/other-repo.git",
		"github.com/other-org/other-repo",
	} {
		t.Run(remote, func(t *testing.T) {
			srv, s := testServer(t)
			src := createSourceProject(t, srv, s)
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
				map[string]interface{}{"name": fmt.Sprintf("Form %d", i), "gitRemote": remote})
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

			var clone store.Project
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))
			assert.Equal(t, "github.com/other-org/other-repo", clone.GitRemote)
			assert.Equal(t, "https://github.com/other-org/other-repo.git", clone.Labels[store.LabelCloneURL])
		})
	}
}

// TestProjectClone_GitRemoteOverride_RejectsSSHPort checks that ssh:// URLs
// with a port get a specific 400: NormalizeGitRemote/ToHTTPSCloneURL would turn
// the port into a path segment.
func TestProjectClone_GitRemoteOverride_RejectsSSHPort(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)

	for _, remote := range []string{
		"ssh://git@git.example.com:2222/group/repo.git",
		"ssh://review.example.com:29418/project/repo",
		"SSH://git:pw@git.example.com:2222/group/repo.git",
	} {
		t.Run(remote, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
				map[string]interface{}{"name": "SSH Port", "gitRemote": remote})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "ssh URLs with a port are not supported yet; use the https URL")
			assert.NotContains(t, rec.Body.String(), "pw@")
		})
	}
}

// TestProjectClone_GitRemoteOverride_RejectsTLSPort checks that git:// with
// any port and http:// with a port other than 80 get a specific 400:
// ToHTTPSCloneURL keeps the port, so the clone-url would speak TLS to a
// plain-text port (r5).
func TestProjectClone_GitRemoteOverride_RejectsTLSPort(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)

	for _, remote := range []string{
		"git://git.example.com:9418/group/repo.git",
		"GIT://git.example.com:9419/group/repo",
		"http://git.example.com:8080/group/repo",
		"http://u:SECRET_P@git.example.com:443/group/repo",
		// The scheme-less form's clone-url is https (r6 R3).
		"git.example.com:80/group/repo",
	} {
		t.Run(remote, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
				map[string]interface{}{"name": "TLS Port", "gitRemote": remote})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "git:// URLs with a port, http:// URLs with a port other than 80 and host:80/... remotes are not supported; use the https URL")
			assert.NotContains(t, rec.Body.String(), "SECRET_")
		})
	}
}

// TestProjectClone_GitRemoteOverride_DerivedForms checks GitRemote and the git
// source labels for override forms beyond the github https/scp basics.
func TestProjectClone_GitRemoteOverride_DerivedForms(t *testing.T) {
	tests := []struct {
		name, remote, gitRemote, cloneURL, sourceURL string
	}{
		{
			name:      "scp with non-git login",
			remote:    "alice@git.example.com:team/repo.git",
			gitRemote: "git.example.com/team/repo",
			cloneURL:  "https://git.example.com/team/repo.git",
			sourceURL: "alice@git.example.com:team/repo.git",
		},
		{
			name:      "scp with single-label host",
			remote:    "git@gitserver:org/repo",
			gitRemote: "gitserver/org/repo",
			cloneURL:  "https://gitserver/org/repo.git",
			sourceURL: "git@gitserver:org/repo",
		},
		{
			name:      "https with single-label host",
			remote:    "https://gitserver/org/repo.git",
			gitRemote: "gitserver/org/repo",
			cloneURL:  "https://gitserver/org/repo.git",
			sourceURL: "https://gitserver/org/repo.git",
		},
		{
			name:      "password containing @ is stripped",
			remote:    "https://u:SECRET_P@ss@github.com/acme/repo.git",
			gitRemote: "github.com/acme/repo",
			cloneURL:  "https://github.com/acme/repo.git",
			sourceURL: "https://github.com/acme/repo.git",
		},
		{
			name:      "https default port dropped",
			remote:    "https://github.com:443/acme/repo.git",
			gitRemote: "github.com/acme/repo",
			cloneURL:  "https://github.com/acme/repo.git",
			sourceURL: "https://github.com/acme/repo.git",
		},
		{
			name:      "http default port dropped",
			remote:    "http://u:SECRET_P@git.example.com:80/team/repo",
			gitRemote: "git.example.com/team/repo",
			cloneURL:  "https://git.example.com/team/repo.git",
			sourceURL: "http://git.example.com/team/repo",
		},
		{
			name:      "ssh login kept in source-url",
			remote:    "ssh://alice:SECRET_P@git.example.com/team/repo.git",
			gitRemote: "git.example.com/team/repo",
			cloneURL:  "https://git.example.com/team/repo.git",
			sourceURL: "ssh://alice@git.example.com/team/repo.git",
		},
		{
			name:      "scheme-less host:port",
			remote:    "git.example.com:8443/team/repo",
			gitRemote: "git.example.com:8443/team/repo",
			cloneURL:  "https://git.example.com:8443/team/repo.git",
			sourceURL: "git.example.com:8443/team/repo",
		},
		{
			name:      "https with port",
			remote:    "https://git.example.com:8443/team/repo.git",
			gitRemote: "git.example.com:8443/team/repo",
			cloneURL:  "https://git.example.com:8443/team/repo.git",
			sourceURL: "https://git.example.com:8443/team/repo.git",
		},
		{
			name:      "punycode host and dotted names are not dot segments",
			remote:    "https://xn--bcher-kva.example/org/.github",
			gitRemote: "xn--bcher-kva.example/org/.github",
			cloneURL:  "https://xn--bcher-kva.example/org/.github.git",
			sourceURL: "https://xn--bcher-kva.example/org/.github",
		},
		{
			name:      "dots inside a segment and a trailing slash",
			remote:    "git@git.example.com:team/my..repo/",
			gitRemote: "git.example.com/team/my..repo",
			cloneURL:  "https://git.example.com/team/my..repo.git",
			sourceURL: "git@git.example.com:team/my..repo/",
		},
		{
			name:      "ASCII whitespace around the remote is trimmed",
			remote:    " \t git.example.com/team/repo \r\n",
			gitRemote: "git.example.com/team/repo",
			cloneURL:  "https://git.example.com/team/repo.git",
			sourceURL: "git.example.com/team/repo",
		},
		{
			name:      "scheme-less form drops :443 like https",
			remote:    "git.example.com:443/team/repo",
			gitRemote: "git.example.com/team/repo",
			cloneURL:  "https://git.example.com/team/repo.git",
			sourceURL: "git.example.com/team/repo",
		},
		{
			name:      "pct-encoded space and sub-delims in the path",
			remote:    "https://dev.azure.com/org/My%20Project/_git/repo",
			gitRemote: "dev.azure.com/org/my%20project/_git/repo",
			cloneURL:  "https://dev.azure.com/org/My%20Project/_git/repo",
			sourceURL: "https://dev.azure.com/org/My%20Project/_git/repo",
		},
		{
			name:      "http with the default port",
			remote:    "http://git.example.com:80/team/repo",
			gitRemote: "git.example.com/team/repo",
			cloneURL:  "https://git.example.com/team/repo.git",
			sourceURL: "http://git.example.com/team/repo",
		},
		{
			name:      "query and fragment dropped",
			remote:    "https://github.com/acme/repo.git?access_token=SECRET_Q#SECRET_F",
			gitRemote: "github.com/acme/repo",
			cloneURL:  "https://github.com/acme/repo.git",
			sourceURL: "https://github.com/acme/repo.git",
		},
		{
			name:      "query, fragment and userinfo dropped",
			remote:    "https://u:SECRET_P@github.com/acme/repo?private_token=SECRET_Q",
			gitRemote: "github.com/acme/repo",
			cloneURL:  "https://github.com/acme/repo.git",
			sourceURL: "https://github.com/acme/repo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, s := testServer(t)
			src := createSourceProject(t, srv, s)
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
				map[string]interface{}{"name": "Derived", "gitRemote": tt.remote})
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "SECRET_")

			var clone store.Project
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))
			assert.Equal(t, tt.gitRemote, clone.GitRemote)
			assert.Equal(t, tt.cloneURL, clone.Labels[store.LabelCloneURL])
			assert.Equal(t, tt.sourceURL, clone.Labels[store.LabelSourceURL])

			stored, err := s.GetProject(context.Background(), clone.ID)
			require.NoError(t, err)
			for k, v := range stored.Labels {
				assert.NotContains(t, v, "SECRET_", "label %s", k)
			}
		})
	}
}

// TestProjectClone_GitRemoteOverride_NonGitTemplate checks that overriding the
// remote of a template with no git remote and no labels derives the git
// source labels from the override. (Workspace-mode derivation for this case
// is owned by #2703.)
func TestProjectClone_GitRemoteOverride_NonGitTemplate(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	src := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Notebook Template",
		Slug:      "notebook-template",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, src))
	require.Empty(t, src.GitRemote)
	require.Nil(t, src.Labels)

	overrideURL := "https://github.com/acme/notebooks.git"
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]interface{}{"name": "Notebooks", "gitRemote": overrideURL})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))
	assert.Equal(t, "github.com/acme/notebooks", clone.GitRemote)
	assert.Equal(t, map[string]string{
		store.LabelCloneURL:      "https://github.com/acme/notebooks.git",
		store.LabelSourceURL:     overrideURL,
		store.LabelDefaultBranch: "main",
		// A clone is created on the hub (server-owned origin label).
		store.LabelProjectOrigin: store.ProjectOriginHub,
	}, clone.Labels)

	stored, err := s.GetProject(ctx, clone.ID)
	require.NoError(t, err)
	assert.Equal(t, clone.Labels, stored.Labels)
}

func TestProjectClone_NoGitRemoteOverride(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]interface{}{"name": "No Override"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// Without override, the clone should keep the source's git remote
	assert.Equal(t, src.GitRemote, clone.GitRemote)
}

func TestProjectClone_UnsetAnnotations(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a project with NO annotations set
	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Bare Project",
		Slug:      "bare-project",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": "Bare Clone"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// Annotations should be nil/empty — not zero-filled, not hub-resolved
	assert.Empty(t, clone.Annotations)
}

func TestProjectClone_SlugOmitted_NameCollides(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Original",
		Slug:      "original",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Clone with the same name as the slug that already exists
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": "Original"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// Auto-serialized slug — never 409
	assert.NotEqual(t, "original", clone.Slug)
	assert.Contains(t, clone.Slug, "original")
}

func TestProjectClone_ExplicitSlugCollides(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Existing",
		Slug:      "existing-slug",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]interface{}{"name": "New Name", "slug": "existing-slug"})
	assert.Equal(t, http.StatusConflict, rec.Code)
}

// ──────────────────────────────────────────────────────────────────────
// Exclusion Tests (security-critical)
// ──────────────────────────────────────────────────────────────────────

func TestProjectClone_NoSecretEnvVars(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)
	ctx := context.Background()

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]string{"name": "Safe Clone"})
	require.Equal(t, http.StatusCreated, rec.Code)

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	envVars, err := s.ListEnvVars(ctx, store.EnvVarFilter{
		Scope:   store.ScopeProject,
		ScopeID: clone.ID,
	})
	require.NoError(t, err)

	for _, ev := range envVars {
		assert.False(t, ev.Secret, "clone must not contain secret env vars: found key=%s", ev.Key)
	}

	// Sensitive-but-not-secret IS present
	found := false
	for _, ev := range envVars {
		if ev.Key == "MASKED_TOKEN" {
			found = true
			assert.True(t, ev.Sensitive)
			assert.Equal(t, "token-value-123", ev.Value)
		}
	}
	assert.True(t, found, "sensitive env var should be copied")
}

func TestProjectClone_NoAgents(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "With Agents",
		Slug:      "with-agents",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Create an agent in the source project
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        api.NewUUID(),
		Name:      "test-agent",
		Slug:      "test-agent",
		ProjectID: project.ID,
		Phase:     "running",
		CreatedBy: DevUserID,
	}))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": "Agent-Free Clone"})
	require.Equal(t, http.StatusCreated, rec.Code)

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// No agents in the clone
	agents, err := s.ListAgents(ctx, store.AgentFilter{ProjectID: clone.ID}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Empty(t, agents.Items)
}

func TestProjectClone_OnlyActiveHookCopied(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)
	ctx := context.Background()

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]string{"name": "Hook Clone"})
	require.Equal(t, http.StatusCreated, rec.Code)

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	allHooks, err := s.ListProjectPreStartHooks(ctx, clone.ID)
	require.NoError(t, err)

	// The source had 2 hooks (one archived, one active after the second create).
	// Clone should only have 1 hook (the latest active one).
	activeHooks := 0
	for _, h := range allHooks {
		if h.Status == store.ProjectPreStartHookStatusActive {
			activeHooks++
		}
	}
	assert.Equal(t, 1, activeHooks, "clone should have exactly one active hook")
}

// ──────────────────────────────────────────────────────────────────────
// Authorization Tests
// ──────────────────────────────────────────────────────────────────────

func TestProjectClone_Unauthenticated(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Auth Test",
		Slug:      "auth-test",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	rec := doRequestNoAuth(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": "Unauthed Clone"})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestProjectClone_ReadOnly_Succeeds(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Project owned by the dev user — they can read it
	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Readable",
		Slug:      "readable",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": "Read Clone"})
	assert.Equal(t, http.StatusCreated, rec.Code)
}

func TestProjectClone_NotFound(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/nonexistent/clone",
		map[string]string{"name": "Ghost Clone"})
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestProjectClone_MissingName(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Valid Project",
		Slug:      "valid-project",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": ""})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestProjectClone_MethodNotAllowed(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Method Test",
		Slug:      "method-test",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/clone", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

// ──────────────────────────────────────────────────────────────────────
// Concurrency Tests
// ──────────────────────────────────────────────────────────────────────

func TestProjectClone_ConcurrentClones(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Concurrent Source",
		Slug:      "concurrent-source",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Clone twice with the same name
	rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": "Twin Clone"})
	require.Equal(t, http.StatusCreated, rec1.Code)

	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": "Twin Clone"})
	require.Equal(t, http.StatusCreated, rec2.Code)

	var clone1, clone2 store.Project
	require.NoError(t, json.NewDecoder(rec1.Body).Decode(&clone1))
	require.NoError(t, json.NewDecoder(rec2.Body).Decode(&clone2))

	assert.NotEqual(t, clone1.ID, clone2.ID)
	assert.NotEqual(t, clone1.Slug, clone2.Slug)
}

// ──────────────────────────────────────────────────────────────────────
// AsTemplate Tests
// ──────────────────────────────────────────────────────────────────────

func TestProjectClone_AsTemplate_AdminOnly(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Template Source",
		Slug:      "template-source",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Clone with asTemplate: true (dev user is admin)
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]interface{}{"name": "My Template", "asTemplate": true})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// Assert clone has scion.io/template: "true" label
	assert.Equal(t, "true", clone.Labels[store.LabelTemplate])
}

func TestProjectClone_AsTemplate_ScionIOLabelsStripped_WhenNoAsTemplate(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create source with scion.io/template label
	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Existing Template",
		Slug:      "existing-template",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Labels: map[string]string{
			store.LabelTemplate: "true",
			"team":              "backend",
		},
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Clone without asTemplate — should strip scion.io/* labels
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone",
		map[string]string{"name": "Normal Project"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// Assert result has NO scion.io/template label (stripped by existing logic)
	assert.NotEqual(t, "true", clone.Labels[store.LabelTemplate])

	// Assert non-system label IS preserved
	assert.Equal(t, "backend", clone.Labels["team"])

}

func TestProjectClone_StorageFilesCopied(t *testing.T) {
	srv, s := testServer(t)
	src := createSourceProject(t, srv, s)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]string{"name": "Storage Clone"})
	require.Equal(t, http.StatusCreated, rec.Code)

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// Verify cloned harness config has storage set
	cloneHCs, err := s.ListHarnessConfigs(context.Background(), store.HarnessConfigFilter{
		Scope:   store.HarnessConfigScopeProject,
		ScopeID: clone.ID,
	}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	require.Len(t, cloneHCs.Items, 1)
	assert.NotEmpty(t, cloneHCs.Items[0].StoragePath)
	assert.NotEqual(t, "", cloneHCs.Items[0].StoragePath)
	assert.Contains(t, cloneHCs.Items[0].StoragePath, clone.ID)

	// Verify storage files exist at the new path
	stor := srv.GetStorage().(*cloneMockStorage)
	stor.mu.Lock()
	defer stor.mu.Unlock()
	found := false
	for path := range stor.objects {
		if strings.Contains(path, clone.ID) {
			found = true
			break
		}
	}
	assert.True(t, found, "storage files should exist under clone's project ID")
}

func TestProjectClone_CopiesMaxAgentRole(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	src := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Source With MaxRole",
		Slug:      "source-maxrole",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Annotations: map[string]string{
			projectSettingMaxAgentRole: "readonly",
		},
	}
	require.NoError(t, s.CreateProject(ctx, src))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]string{"name": "Cloned MaxRole"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	assert.Equal(t, "readonly", clone.Annotations[projectSettingMaxAgentRole],
		"clone should copy max_agent_role annotation from source")
}

func TestProjectClone_GCPServiceAccountVerifiedAndDefaultRemapped(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a source project with a default SA annotation.
	srcID := api.NewUUID()

	verifiedSA := &store.GCPServiceAccount{
		ID:        api.NewUUID(),
		Scope:     store.ScopeProject,
		ScopeID:   srcID,
		Email:     "verified@proj.iam.gserviceaccount.com",
		ProjectID: "gcp-proj",
		Verified:  true,
		CreatedBy: DevUserID,
	}
	unverifiedSA := &store.GCPServiceAccount{
		ID:        api.NewUUID(),
		Scope:     store.ScopeProject,
		ScopeID:   srcID,
		Email:     "unverified@proj.iam.gserviceaccount.com",
		ProjectID: "gcp-proj",
		Verified:  false,
		CreatedBy: DevUserID,
	}

	src := &store.Project{
		ID:        srcID,
		Name:      "Source SA Project",
		Slug:      "source-sa-proj",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Annotations: map[string]string{
			// Default SA points to the verified SA in the source project.
			projectSettingDefaultGCPIdentitySAID: verifiedSA.ID,
		},
	}
	require.NoError(t, s.CreateProject(ctx, src))
	require.NoError(t, s.CreateGCPServiceAccount(ctx, verifiedSA))
	require.NoError(t, s.CreateGCPServiceAccount(ctx, unverifiedSA))

	// Clone the project.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		map[string]string{"name": "Cloned SA Project"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))

	// Fetch cloned SAs.
	cloneSAs, err := s.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
		Scope:   store.ScopeProject,
		ScopeID: clone.ID,
	})
	require.NoError(t, err)
	require.Len(t, cloneSAs, 2, "both SAs should be cloned")

	// Build a lookup by email for assertions.
	saByEmail := make(map[string]store.GCPServiceAccount, len(cloneSAs))
	for _, sa := range cloneSAs {
		saByEmail[sa.Email] = sa
	}

	// Assert: verified state preserved.
	clonedVerified, ok := saByEmail["verified@proj.iam.gserviceaccount.com"]
	require.True(t, ok, "cloned verified SA should exist")
	assert.True(t, clonedVerified.Verified, "cloned SA should preserve verified=true")

	clonedUnverified, ok := saByEmail["unverified@proj.iam.gserviceaccount.com"]
	require.True(t, ok, "cloned unverified SA should exist")
	assert.False(t, clonedUnverified.Verified, "cloned SA should preserve verified=false")

	// Assert: default SA annotation remapped to the cloned SA's ID.
	// Re-read the clone from the store to get the persisted annotations.
	persistedClone, err := s.GetProject(ctx, clone.ID)
	require.NoError(t, err)

	remappedID := persistedClone.Annotations[projectSettingDefaultGCPIdentitySAID]
	assert.NotEmpty(t, remappedID, "default SA annotation should be set")
	assert.NotEqual(t, verifiedSA.ID, remappedID,
		"default SA annotation must not point to source SA ID")
	assert.Equal(t, clonedVerified.ID, remappedID,
		"default SA annotation should point to the cloned SA with the same email")
}

func TestProjectClone_ReadOnlyMemberDenied(t *testing.T) {
	srv, s, alice, bob, project := setupDemoPolicyTest(t)
	ctx := context.Background()
	addProjectMemberWithRole(t, s, project, bob.ID, store.GroupMemberRoleMember)

	bobIdent := NewAuthenticatedUser(bob.ID, bob.Email, bob.DisplayName, "member", "api")
	require.True(t, srv.authzService.CheckAccess(ctx, bobIdent, projectResource(project), ActionRead).Allowed,
		"bob must read the source project for this test to mean anything")

	rec := doRequestAsUser(t, srv, bob, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone", CloneProjectRequest{Name: "bob-clone"})
	assert.Equal(t, http.StatusForbidden, rec.Code, "a project member with read access may not clone: %s", rec.Body.String())

	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/projects/"+project.ID+"/clone", CloneProjectRequest{Name: "alice-clone"})
	assert.Equal(t, http.StatusCreated, rec.Code, "the source owner clones: %s", rec.Body.String())
}

// ──────────────────────────────────────────────────────────────────────
// Per-User Project Quota Tests (ptone/scion#3086)
// ──────────────────────────────────────────────────────────────────────

func TestProjectClone_QuotaUnderLimitAndDeleteReleases(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setUserProjectQuotaCeiling(t, s, 2)

	// Seed source project directly in store (uncounted) so DevUser starts at 0/2.
	src := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Quota Source",
		Slug:      "quota-source",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, src))
	require.Equal(t, int64(0), countProjectQuotaReservations(t, s, DevUserID))

	// First clone succeeds (1/2).
	rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Clone One"})
	require.Equal(t, http.StatusCreated, rec1.Code, rec1.Body.String())
	var clone1 store.Project
	require.NoError(t, json.NewDecoder(rec1.Body).Decode(&clone1))
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))

	// Second clone succeeds (2/2).
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Clone Two"})
	require.Equal(t, http.StatusCreated, rec2.Code, rec2.Body.String())
	assert.Equal(t, int64(2), countProjectQuotaReservations(t, s, DevUserID))

	// Deleting the first clone frees its slot (1/2), allowing another clone.
	delRec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+clone1.ID, nil)
	require.True(t, delRec.Code == http.StatusNoContent || delRec.Code == http.StatusOK,
		"expected 200 or 204 on delete, got %d: %s", delRec.Code, delRec.Body.String())
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))

	rec3 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Clone Three"})
	require.Equal(t, http.StatusCreated, rec3.Code, rec3.Body.String())
	assert.Equal(t, int64(2), countProjectQuotaReservations(t, s, DevUserID))
}

func TestProjectClone_QuotaAtLimitMatchesProjectCreateError(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setUserProjectQuotaCeiling(t, s, 1)

	// Create the source project through the HTTP create path so it holds 1/1.
	createSrcRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects",
		CreateProjectRequest{Name: "Counted Source"})
	require.Equal(t, http.StatusCreated, createSrcRec.Code, createSrcRec.Body.String())
	var src store.Project
	require.NoError(t, json.NewDecoder(createSrcRec.Body).Decode(&src))
	require.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))

	// Capture the canonical project-create error at the limit.
	createOverRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects",
		CreateProjectRequest{Name: "Over Limit Create"})
	require.Equal(t, http.StatusTooManyRequests, createOverRec.Code, createOverRec.Body.String())
	var createErrResp ErrorResponse
	require.NoError(t, json.NewDecoder(createOverRec.Body).Decode(&createErrResp))

	// Cloning at the limit must return the exact same status, code, and message.
	cloneOverRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Over Limit Clone"})
	require.Equal(t, createOverRec.Code, cloneOverRec.Code, cloneOverRec.Body.String())
	var cloneErrResp ErrorResponse
	require.NoError(t, json.NewDecoder(cloneOverRec.Body).Decode(&cloneErrResp))
	assert.Equal(t, ErrCodeQuotaExceeded, cloneErrResp.Error.Code)
	assert.Equal(t, createErrResp.Error.Code, cloneErrResp.Error.Code)
	assert.Equal(t, createErrResp.Error.Message, cloneErrResp.Error.Message)

	// Source reservation is untouched and no clone project row was persisted.
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))
	listed, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Len(t, listed.Items, 1)
}

func TestProjectClone_QuotaCloneOfAlreadyCountedProject(t *testing.T) {
	srv, s := testServer(t)
	setUserProjectQuotaCeiling(t, s, 2)

	// Create source project via HTTP so it already holds 1/2 quota.
	createRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects",
		CreateProjectRequest{Name: "Already Counted"})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var src store.Project
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&src))
	require.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))

	// First clone consumes the 2nd slot (2/2).
	cloneRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "First Clone"})
	require.Equal(t, http.StatusCreated, cloneRec.Code, cloneRec.Body.String())
	var clone store.Project
	require.NoError(t, json.NewDecoder(cloneRec.Body).Decode(&clone))
	assert.Equal(t, int64(2), countProjectQuotaReservations(t, s, DevUserID))

	// Further clones of either the source or the clone must be rejected with 429.
	overSrcRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Second Clone"})
	assert.Equal(t, http.StatusTooManyRequests, overSrcRec.Code, overSrcRec.Body.String())

	overCloneRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+clone.ID+"/clone",
		CloneProjectRequest{Name: "Clone of Clone"})
	assert.Equal(t, http.StatusTooManyRequests, overCloneRec.Code, overCloneRec.Body.String())
	assert.Equal(t, int64(2), countProjectQuotaReservations(t, s, DevUserID))
}

func TestProjectClone_QuotaReleasedOnFailedClone(t *testing.T) {
	errInjected := errors.New("injected env var copy failure")
	var failNext atomic.Bool
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnCreateEnvVar: func(ctx context.Context, ev *store.EnvVar) error {
				if failNext.Load() {
					return errInjected
				}
				return inner.CreateEnvVar(ctx, ev)
			},
		}
	})
	ctx := context.Background()
	setUserProjectQuotaCeiling(t, s, 2)

	// Create source project via HTTP so it holds 1/2 quota, with a non-secret env var to copy.
	createRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects",
		CreateProjectRequest{Name: "Rollback Quota Source"})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var src store.Project
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&src))
	require.NoError(t, s.CreateEnvVar(ctx, &store.EnvVar{
		ID:        api.NewUUID(),
		Key:       "COPY_ME",
		Value:     "hello",
		Scope:     store.ScopeProject,
		ScopeID:   src.ID,
		CreatedBy: DevUserID,
	}))
	require.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))

	// Arm fault: clone reserves slot 2/2, creates project, then fails during env var copy and rolls back.
	failNext.Store(true)
	fault.Arm()
	failRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Failed Clone", Slug: "failed-clone"})
	require.Equal(t, http.StatusInternalServerError, failRec.Code, failRec.Body.String())
	failNext.Store(false)

	// The failed clone's reservation must be released while the source's reservation remains.
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))
	_, err := s.GetProjectBySlug(ctx, "failed-clone")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Retrying the same clone request after rollback must succeed (2/2).
	retryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Failed Clone", Slug: "failed-clone"})
	require.Equal(t, http.StatusCreated, retryRec.Code, retryRec.Body.String())
	assert.Equal(t, int64(2), countProjectQuotaReservations(t, s, DevUserID))

	// Now at 2/2, another clone must fail with 429.
	overRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Over Cap After Retry"})
	assert.Equal(t, http.StatusTooManyRequests, overRec.Code, overRec.Body.String())
}

func TestProjectClone_QuotaConcurrentClonesAtCap(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setUserProjectQuotaCeiling(t, s, 2)

	// Create source project via HTTP (1/2 used; exactly 1 slot remains).
	createRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects",
		CreateProjectRequest{Name: "Concurrent Cap Source"})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var src store.Project
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&src))
	require.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))

	const workers = 6
	start := make(chan struct{})
	codes := make([]int, workers)
	errCodes := make([]string, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
				CloneProjectRequest{Name: fmt.Sprintf("Race Clone %d", idx)})
			codes[idx] = rec.Code
			if rec.Code == http.StatusTooManyRequests {
				var errResp ErrorResponse
				if err := json.NewDecoder(rec.Body).Decode(&errResp); err == nil {
					errCodes[idx] = errResp.Error.Code
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()

	createdCount := 0
	quotaCount := 0
	for i := 0; i < workers; i++ {
		switch codes[i] {
		case http.StatusCreated:
			createdCount++
		case http.StatusTooManyRequests:
			quotaCount++
			assert.Equal(t, ErrCodeQuotaExceeded, errCodes[i])
		default:
			t.Errorf("worker %d: unexpected status %d", i, codes[i])
		}
	}
	assert.Equal(t, 1, createdCount, "exactly one concurrent clone may win the last slot")
	assert.Equal(t, workers-1, quotaCount, "all remaining concurrent clones must get 429 quota_exceeded")
	assert.Equal(t, int64(2), countProjectQuotaReservations(t, s, DevUserID))

	listed, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Len(t, listed.Items, 2)
}

func TestProjectClone_QuotaIdempotentRetryDoesNotConsumeExtraSlot(t *testing.T) {
	srv, s := testServer(t)
	setUserProjectQuotaCeiling(t, s, 3)

	// Create source project via HTTP (1/3 used).
	createRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects",
		CreateProjectRequest{Name: "Idem Source"})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var src store.Project
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&src))
	require.Equal(t, int64(1), countProjectQuotaReservations(t, s, DevUserID))

	// First clone with explicit slug succeeds (2/3 used).
	rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Idem Clone", Slug: "idem-clone"})
	require.Equal(t, http.StatusCreated, rec1.Code, rec1.Body.String())
	assert.Equal(t, int64(2), countProjectQuotaReservations(t, s, DevUserID))

	// Retrying with the same explicit slug hits 409 before quota reservation and must not consume slot 3/3.
	retryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Idem Clone", Slug: "idem-clone"})
	require.Equal(t, http.StatusConflict, retryRec.Code, retryRec.Body.String())
	assert.Equal(t, int64(2), countProjectQuotaReservations(t, s, DevUserID))

	// The 3rd slot is still available for a distinct clone (3/3 used).
	rec3 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Third Clone"})
	require.Equal(t, http.StatusCreated, rec3.Code, rec3.Body.String())
	assert.Equal(t, int64(3), countProjectQuotaReservations(t, s, DevUserID))

	// 4th clone is rejected with 429.
	overRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Fourth Clone"})
	assert.Equal(t, http.StatusTooManyRequests, overRec.Code, overRec.Body.String())
}

func TestProjectClone_QuotaCrossUserChargesCallerNotSourceOwner(t *testing.T) {
	errInjected := errors.New("injected cross-user env var copy failure")
	var failNext atomic.Bool
	srv, s, alice, bob, _, _, fault := setupDemoPolicyTestWithFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnCreateEnvVar: func(ctx context.Context, ev *store.EnvVar) error {
				if failNext.Load() {
					return errInjected
				}
				return inner.CreateEnvVar(ctx, ev)
			},
		}
	})
	ctx := context.Background()
	setUserProjectQuotaCeiling(t, s, 1)

	// Alice creates a source project via HTTP so she holds 1/1 (at cap), while Bob holds 0/1.
	createRec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/projects",
		CreateProjectRequest{Name: "Alice Counted Source"})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var src store.Project
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&src))
	require.Equal(t, alice.ID, src.OwnerID)
	require.Equal(t, int64(1), countProjectQuotaReservations(t, s, alice.ID))
	require.Equal(t, int64(0), countProjectQuotaReservations(t, s, bob.ID))

	// Grant Bob project-admin access so he is authorized to clone Alice's project,
	// and seed a non-secret env var on the source so we can fault-inject rollback.
	addProjectMemberWithRole(t, s, &src, bob.ID, store.GroupMemberRoleAdmin)
	require.NoError(t, s.CreateEnvVar(ctx, &store.EnvVar{
		ID:        api.NewUUID(),
		Key:       "CROSS_USER_COPY",
		Value:     "val",
		Scope:     store.ScopeProject,
		ScopeID:   src.ID,
		CreatedBy: alice.ID,
	}))

	// 1. Failed cross-user clone: Bob reserves 1/1, fails during env var copy, and rolls back.
	//    Bob's slot must be released (0/1) while Alice's slot stays untouched (1/1).
	failNext.Store(true)
	fault.Arm()
	failRec := doRequestAsUser(t, srv, bob, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Bob Failed Clone", Slug: "bob-failed-clone"})
	require.Equal(t, http.StatusInternalServerError, failRec.Code, failRec.Body.String())
	failNext.Store(false)

	assert.Equal(t, int64(0), countProjectQuotaReservations(t, s, bob.ID))
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, alice.ID))
	_, err := s.GetProjectBySlug(ctx, "bob-failed-clone")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// 2. Successful cross-user clone: Bob clones Alice's project while Alice is at cap (1/1).
	//    Quota must be charged to Bob (callerID, 1/1), leaving Alice untouched (1/1).
	okRec := doRequestAsUser(t, srv, bob, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Bob Clone Of Alice"})
	require.Equal(t, http.StatusCreated, okRec.Code, okRec.Body.String())
	var clone store.Project
	require.NoError(t, json.NewDecoder(okRec.Body).Decode(&clone))
	assert.Equal(t, bob.ID, clone.OwnerID)
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, bob.ID))
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, alice.ID))

	// 3. Bob is now at his 1/1 cap: another clone must fail with 429 quota_exceeded,
	//    leaving both users' counts at 1/1.
	overRec := doRequestAsUser(t, srv, bob, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone",
		CloneProjectRequest{Name: "Bob Over Cap"})
	require.Equal(t, http.StatusTooManyRequests, overRec.Code, overRec.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(overRec.Body).Decode(&errResp))
	assert.Equal(t, ErrCodeQuotaExceeded, errResp.Error.Code)
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, bob.ID))
	assert.Equal(t, int64(1), countProjectQuotaReservations(t, s, alice.ID))
}

// ──────────────────────────────────────────────────────────────────────
// Personal Git Token on Overridden Remote (ptone/scion#2923)
// ──────────────────────────────────────────────────────────────────────

func TestProjectClone_GitHubTokenStoredOnOverriddenRemote(t *testing.T) {
	srv, s := testServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-secret"))
	src := createSourceProject(t, srv, s)
	ctx := context.Background()

	// Seed a source project secret to confirm clone neither copies nor mutates it.
	_, _, err := srv.GetSecretBackend().Set(ctx, &secret.SetSecretInput{
		Name:          "GITHUB_TOKEN",
		Value:         "ghp_source_secret_do_not_copy",
		SecretType:    secret.TypeEnvironment,
		Target:        "GITHUB_TOKEN",
		Scope:         secret.ScopeProject,
		ScopeID:       src.ID,
		Description:   "source token",
		InjectionMode: "always",
		CreatedBy:     DevUserID,
		UpdatedBy:     DevUserID,
	})
	require.NoError(t, err)

	// Create a reference project via POST /api/v1/projects with githubToken to
	// assert secret metadata parity between create and clone.
	const refToken = "ghp_create_reference_token_123"
	createRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name:        "Create Ref Project",
		GitRemote:   "https://github.com/other-org/ref-repo.git",
		GitHubToken: refToken,
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var createdProj store.Project
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&createdProj))
	createSecret, err := srv.GetSecretBackend().Get(ctx, "GITHUB_TOKEN", secret.ScopeProject, createdProj.ID)
	require.NoError(t, err)

	const cloneToken = "ghp_clone_override_token_456"
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone", CloneProjectRequest{
		Name:        "Private Override Clone",
		GitRemote:   "https://github.com/other-org/private-repo.git",
		GitHubToken: "  " + cloneToken + "\n",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), cloneToken, "token must never appear in HTTP response")

	var clone store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clone))
	assert.Equal(t, "github.com/other-org/private-repo", clone.GitRemote)
	assert.Equal(t, "https://github.com/other-org/private-repo.git", clone.Labels[store.LabelCloneURL])
	assert.Equal(t, "https://github.com/other-org/private-repo.git", clone.Labels[store.LabelSourceURL])

	// Token must never leak into remote, labels, or plain env vars.
	assert.NotContains(t, clone.GitRemote, cloneToken)
	for k, v := range clone.Labels {
		assert.NotContains(t, v, cloneToken, "label %s must not contain token", k)
	}
	cloneEnvVars, err := s.ListEnvVars(ctx, store.EnvVarFilter{Scope: store.ScopeProject, ScopeID: clone.ID})
	require.NoError(t, err)
	for _, ev := range cloneEnvVars {
		assert.NotEqual(t, "GITHUB_TOKEN", ev.Key, "token must not be stored as a plain env var")
		assert.NotContains(t, ev.Value, cloneToken)
	}

	// Token must be stored in the secret backend identically to project creation.
	cloneSecret, err := srv.GetSecretBackend().Get(ctx, "GITHUB_TOKEN", secret.ScopeProject, clone.ID)
	require.NoError(t, err)
	assert.Equal(t, cloneToken, cloneSecret.Value)
	assert.Equal(t, "GITHUB_TOKEN", cloneSecret.Name)
	assert.Equal(t, secret.TypeEnvironment, cloneSecret.SecretType)
	assert.Equal(t, "GITHUB_TOKEN", cloneSecret.Target)
	assert.Equal(t, secret.ScopeProject, cloneSecret.Scope)
	assert.Equal(t, "always", cloneSecret.InjectionMode)
	assert.Equal(t, "GitHub token for repository access", cloneSecret.Description)
	assert.Equal(t, createSecret.Name, cloneSecret.Name)
	assert.Equal(t, createSecret.SecretType, cloneSecret.SecretType)
	assert.Equal(t, createSecret.Target, cloneSecret.Target)
	assert.Equal(t, createSecret.Scope, cloneSecret.Scope)
	assert.Equal(t, clone.ID, cloneSecret.ScopeID)
	assert.Equal(t, createSecret.Description, cloneSecret.Description)
	assert.Equal(t, createSecret.InjectionMode, cloneSecret.InjectionMode)
	assert.Equal(t, DevUserID, cloneSecret.CreatedBy)
	assert.Equal(t, DevUserID, cloneSecret.UpdatedBy)

	// Source secret must remain intact and distinct.
	srcSecret, err := srv.GetSecretBackend().Get(ctx, "GITHUB_TOKEN", secret.ScopeProject, src.ID)
	require.NoError(t, err)
	assert.Equal(t, "ghp_source_secret_do_not_copy", srcSecret.Value)
}

func TestProjectClone_GitHubTokenValidation(t *testing.T) {
	srv, s := testServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-secret"))
	src := createSourceProject(t, srv, s)
	ctx := context.Background()

	cases := []struct {
		name      string
		req       CloneProjectRequest
		secretVal string
	}{
		{
			name: "blank token",
			req: CloneProjectRequest{
				Name:        "Blank Token Clone",
				Slug:        "blank-token-clone",
				GitRemote:   "https://github.com/other-org/private-repo.git",
				GitHubToken: "   \t\n  ",
			},
		},
		{
			name: "overlong token",
			req: CloneProjectRequest{
				Name:        "Overlong Token Clone",
				Slug:        "overlong-token-clone",
				GitRemote:   "https://github.com/other-org/private-repo.git",
				GitHubToken: strings.Repeat("t", 501),
			},
			secretVal: strings.Repeat("t", 501),
		},
		{
			name: "token without gitRemote override",
			req: CloneProjectRequest{
				Name:        "No Override Clone",
				Slug:        "no-override-clone",
				GitHubToken: "ghp_should_be_rejected_no_override",
			},
			secretVal: "ghp_should_be_rejected_no_override",
		},
		{
			name: "token with same gitRemote as source",
			req: CloneProjectRequest{
				Name:        "Same Remote Clone",
				Slug:        "same-remote-clone",
				GitRemote:   "https://github.com/test/repo.git",
				GitHubToken: "ghp_should_be_rejected_same_remote",
			},
			secretVal: "ghp_should_be_rejected_same_remote",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone", tc.req)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "githubToken")
			if tc.secretVal != "" {
				assert.NotContains(t, rec.Body.String(), tc.secretVal, "error response must never echo token")
			}
			_, err := s.GetProjectBySlug(ctx, tc.req.Slug)
			assert.ErrorIs(t, err, store.ErrNotFound, "rejected request must not create project")
		})
	}

	t.Run("nil secret backend returns 501 without creating project", func(t *testing.T) {
		srvNoSecrets, sNoSecrets := testServer(t)
		srcNoSecrets := createSourceProject(t, srvNoSecrets, sNoSecrets)
		srvNoSecrets.SetSecretBackend(nil)

		const tok = "ghp_no_backend_token_789"
		rec := doRequest(t, srvNoSecrets, http.MethodPost, "/api/v1/projects/"+srcNoSecrets.ID+"/clone", CloneProjectRequest{
			Name:        "No Backend Clone",
			Slug:        "no-backend-clone",
			GitRemote:   "https://github.com/other-org/private-repo.git",
			GitHubToken: tok,
		})
		require.Equal(t, http.StatusNotImplemented, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), tok)
		_, err := sNoSecrets.GetProjectBySlug(ctx, "no-backend-clone")
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
}

type cloneSpySecretBackend struct {
	secret.SecretBackend
	failSet        bool
	setScopeID     string
	deletedScopeID string
}

func (b *cloneSpySecretBackend) Set(ctx context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	if b.failSet {
		return false, nil, errors.New("injected secret backend set failure")
	}
	b.setScopeID = input.ScopeID
	return b.SecretBackend.Set(ctx, input)
}

func (b *cloneSpySecretBackend) Delete(ctx context.Context, key, scope, scopeID string) error {
	b.deletedScopeID = scopeID
	return b.SecretBackend.Delete(ctx, key, scope, scopeID)
}

func TestProjectClone_GitHubTokenRollbackOnFailure(t *testing.T) {
	t.Run("secret backend Set failure rolls back project", func(t *testing.T) {
		srv, s := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-secret"))
		src := createSourceProject(t, srv, s)
		ctx := context.Background()

		spy := &cloneSpySecretBackend{SecretBackend: srv.GetSecretBackend(), failSet: true}
		srv.SetSecretBackend(spy)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone", CloneProjectRequest{
			Name:        "Fail Secret Set",
			Slug:        "fail-secret-set",
			GitRemote:   "https://github.com/other-org/private-repo.git",
			GitHubToken: "ghp_fail_set_token_123",
		})
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "ghp_fail_set_token_123")

		_, err := s.GetProjectBySlug(ctx, "fail-secret-set")
		assert.ErrorIs(t, err, store.ErrNotFound, "project must be rolled back when secret save fails")
	})

	t.Run("workspace init failure rolls back stored secret and project", func(t *testing.T) {
		srv, s := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-secret"))
		ctx := context.Background()

		// Create a shared-workspace git source project so Step 14 runs
		// cloneSharedWorkspaceProject after Step 13b stores GITHUB_TOKEN.
		src := &store.Project{
			ID:        api.NewUUID(),
			Name:      "Shared Source",
			Slug:      "shared-source-rollback",
			GitRemote: "github.com/test/shared-src",
			OwnerID:   DevUserID,
			CreatedBy: DevUserID,
			Labels: map[string]string{
				store.LabelWorkspaceMode: store.WorkspaceModeShared,
				store.LabelCloneURL:      "https://github.com/test/shared-src.git",
			},
		}
		require.NoError(t, s.CreateProject(ctx, src))

		spy := &cloneSpySecretBackend{SecretBackend: srv.GetSecretBackend()}
		srv.SetSecretBackend(spy)

		// 127.0.0.1 is refused by local-backend shared clone (step 14) after
		// step 13b has already persisted GITHUB_TOKEN.
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone", CloneProjectRequest{
			Name:        "Fail Shared Init",
			Slug:        "fail-shared-init",
			GitRemote:   "https://127.0.0.1/other-org/private-repo.git",
			GitHubToken: "ghp_rollback_after_set_123",
		})
		require.GreaterOrEqual(t, rec.Code, 400, "shared workspace clone must fail: %s", rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "ghp_rollback_after_set_123")

		require.NotEmpty(t, spy.setScopeID, "secret must have been stored before step 14")
		assert.Equal(t, spy.setScopeID, spy.deletedScopeID, "rollback must delete the stored secret")
		_, err := srv.GetSecretBackend().Get(ctx, "GITHUB_TOKEN", secret.ScopeProject, spy.setScopeID)
		assert.ErrorIs(t, err, store.ErrNotFound, "stored secret must not remain after rollback")

		_, err = s.GetProjectBySlug(ctx, "fail-shared-init")
		assert.ErrorIs(t, err, store.ErrNotFound, "project must be rolled back")
	})
}
