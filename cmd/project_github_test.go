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
	"io"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeProjectGitHubProjects struct {
	hubclient.ProjectService
	info          *hubclient.ProjectGitHub
	getErr        error
	bindCalls     []int64
	bindResp      *hubclient.BindGitHubInstallationResponse
	bindErr       error
	unbindHit     bool
	unbindErr     error
	setPermsCalls []hubclient.GitHubTokenPermissions
	setPermsErr   error
	resetPermsHit bool
	resetPermsErr error

	setExtraReposCalls  []setExtraReposCall
	setExtraReposResp   *hubclient.ProjectGitHubExtraRepos
	setExtraReposErr    error
	clearExtraReposVer  string
	clearExtraReposHit  bool
	clearExtraReposResp *hubclient.ProjectGitHubExtraRepos
	clearExtraReposErr  error
}

type setExtraReposCall struct {
	repos           []string
	expectedVersion string
}

func (f *fakeProjectGitHubProjects) GetGitHub(_ context.Context, _ string) (*hubclient.ProjectGitHub, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.info, nil
}

func (f *fakeProjectGitHubProjects) BindGitHubInstallation(_ context.Context, projectID string, installationID int64) (*hubclient.BindGitHubInstallationResponse, error) {
	f.bindCalls = append(f.bindCalls, installationID)
	if f.bindErr != nil {
		return nil, f.bindErr
	}
	if f.bindResp != nil {
		return f.bindResp, nil
	}
	return &hubclient.BindGitHubInstallationResponse{
		ProjectID:      projectID,
		InstallationID: installationID,
		Status:         "associated",
	}, nil
}

func (f *fakeProjectGitHubProjects) UnbindGitHubInstallation(_ context.Context, _ string) error {
	f.unbindHit = true
	return f.unbindErr
}

func (f *fakeProjectGitHubProjects) SetGitHubPermissions(_ context.Context, _ string, perms hubclient.GitHubTokenPermissions) (*hubclient.GitHubTokenPermissions, error) {
	f.setPermsCalls = append(f.setPermsCalls, perms)
	if f.setPermsErr != nil {
		return nil, f.setPermsErr
	}
	return &perms, nil
}

func (f *fakeProjectGitHubProjects) ResetGitHubPermissions(_ context.Context, _ string) error {
	f.resetPermsHit = true
	return f.resetPermsErr
}

func (f *fakeProjectGitHubProjects) SetGitHubExtraRepos(_ context.Context, _ string, repos []string, expectedVersion string) (*hubclient.ProjectGitHubExtraRepos, error) {
	f.setExtraReposCalls = append(f.setExtraReposCalls, setExtraReposCall{
		repos:           append([]string(nil), repos...),
		expectedVersion: expectedVersion,
	})
	if f.setExtraReposErr != nil {
		return nil, f.setExtraReposErr
	}
	if f.setExtraReposResp != nil {
		return f.setExtraReposResp, nil
	}
	entries := make([]hubclient.ProjectGitHubExtraRepoEntry, 0, len(repos))
	for _, r := range repos {
		entries = append(entries, hubclient.ProjectGitHubExtraRepoEntry{Repo: r, Status: "ok"})
	}
	return &hubclient.ProjectGitHubExtraRepos{
		Policy:  "project_admin",
		Max:     20,
		Version: "v-next",
		Repos:   entries,
	}, nil
}

func (f *fakeProjectGitHubProjects) ClearGitHubExtraRepos(_ context.Context, _ string, expectedVersion string) (*hubclient.ProjectGitHubExtraRepos, error) {
	f.clearExtraReposHit = true
	f.clearExtraReposVer = expectedVersion
	if f.clearExtraReposErr != nil {
		return nil, f.clearExtraReposErr
	}
	if f.clearExtraReposResp != nil {
		return f.clearExtraReposResp, nil
	}
	return &hubclient.ProjectGitHubExtraRepos{
		Policy:  "project_admin",
		Max:     20,
		Version: "v-empty",
		Repos:   []hubclient.ProjectGitHubExtraRepoEntry{},
	}, nil
}

type fakeProjectGitHubApp struct {
	hubclient.GitHubAppService
	installations []hubclient.GitHubInstallation
	listErr       error
}

func (f *fakeProjectGitHubApp) ListInstallations(_ context.Context, _ *hubclient.ListGitHubInstallationsOptions) ([]hubclient.GitHubInstallation, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.installations, nil
}

func TestProjectGitHubStatus_Output(t *testing.T) {
	instID := int64(4412)
	basis := "creator_pull"
	projects := &fakeProjectGitHubProjects{
		info: &hubclient.ProjectGitHub{
			ProjectID: "proj-1",
			App: hubclient.ProjectGitHubApp{
				Configured: true,
				Slug:       "scion-bot",
				WebHost:    "github.com",
			},
			Remote: hubclient.ProjectGitHubRemote{
				Owner:     "acme",
				Repo:      "api",
				OnAppHost: true,
			},
			Association: hubclient.ProjectGitHubAssociation{
				InstallationID: &instID,
				AccountLogin:   "acme",
				Basis:          &basis,
				WriteAllowed:   false,
				Authorized:     true,
				Verified:       true,
			},
			Status: &hubclient.GitHubAppProjectStatus{
				State: "ok",
			},
			Permissions: hubclient.ProjectGitHubPermissions{
				Mode:          "custom",
				AppGrantKnown: true,
				Requested: map[string]string{
					"contents": "write",
					"issues":   "write",
				},
				AppGranted: map[string]string{
					"contents": "write",
					"issues":   "read",
				},
				Effective: map[string]string{
					"contents": "read",
					"issues":   "read",
				},
				Capped: []string{"contents", "issues"},
				CapReasons: map[string]string{
					"contents": "association_read_only",
					"issues":   "app_grant",
				},
			},
		},
	}

	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	var buf bytes.Buffer
	err := runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "acme/api (github.com)")
	assert.Contains(t, out, "@scion-bot (configured)")
	assert.Contains(t, out, "acme (#4412)")
	assert.Contains(t, out, "creator_pull (read-only)")
	assert.Contains(t, out, "Token Permissions (mode: custom)")
	assert.Contains(t, out, "association is read-only")
	assert.Contains(t, out, "app not granted write")

	// Also verify bound_by_name, unverified state, and unloaded app permissions.
	adminBasis := "admin_binding"
	projects.info.Association = hubclient.ProjectGitHubAssociation{
		InstallationID: &instID,
		AccountLogin:   "acme",
		Basis:          &adminBasis,
		WriteAllowed:   true,
		BoundBy:        "user-uuid",
		BoundByName:    "Dana Admin",
		BoundAt:        "2026-11-20T12:00:00Z",
		Authorized:     true,
		Verified:       true,
	}
	projects.info.Permissions.AppGrantKnown = false
	projects.info.Permissions.AppGranted = nil
	buf.Reset()
	require.NoError(t, runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf))
	assert.Contains(t, buf.String(), "admin_binding (Dana Admin, 2026-11-20T12:00:00Z)")
	assert.Contains(t, buf.String(), "App permissions not yet loaded.")

	projects.info.Association = hubclient.ProjectGitHubAssociation{
		InstallationID: &instID,
		AccountLogin:   "acme",
		Authorized:     false,
		Verified:       false,
		ErrorCode:      "association_unverified",
		Reason:         "check unavailable",
	}
	buf.Reset()
	require.NoError(t, runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf))
	assert.Contains(t, buf.String(), "unverified (check unavailable)")
}

func TestProjectGitHubStatus_StripsControlChars(t *testing.T) {
	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	instID := int64(4412)
	adminBasis := "admin_binding"
	projects := &fakeProjectGitHubProjects{
		info: &hubclient.ProjectGitHub{
			ProjectID: "proj-1",
			App:       hubclient.ProjectGitHubApp{Configured: true, Slug: "scion\x1b[31m-bot\x1b[0m", WebHost: "github.com"},
			Remote:    hubclient.ProjectGitHubRemote{Owner: "acme\x1b]0;own\x07", Repo: "api\x1b[2J", OnAppHost: true},
			Association: hubclient.ProjectGitHubAssociation{
				InstallationID: &instID,
				AccountLogin:   "acme\x1b[31m-evil\x1b[0m",
				Basis:          &adminBasis,
				WriteAllowed:   true,
				BoundBy:        "user-uuid",
				BoundByName:    "Dana\x1b]0;pwn\x07 Admin",
				BoundAt:        "2026-11-20T12:00:00Z",
				Authorized:     true,
				Verified:       true,
			},
			Status: &hubclient.GitHubAppProjectStatus{
				State:        "error",
				ErrorMessage: "bad\x1b[2Jtoken\x07",
			},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf))
	out := buf.String()
	assert.NotContains(t, out, "\x1b", "ANSI/OSC escape sequences must be stripped")
	assert.NotContains(t, out, "\x07", "BEL terminator must be stripped")
	assert.Contains(t, out, "acme[31m-evil[0m (#4412)")
	assert.Contains(t, out, "Dana]0;pwn Admin")
	assert.Contains(t, out, "bad[2Jtoken")

	// Also verify reason field in the unverified/unauthorized branch.
	projects.info.Association = hubclient.ProjectGitHubAssociation{
		InstallationID: &instID,
		AccountLogin:   "acme\x1b]0;title\x07",
		Authorized:     false,
		Verified:       false,
		ErrorCode:      "association_unverified",
		Reason:         "check\x1b[31m failed\x1b[0m",
	}
	buf.Reset()
	require.NoError(t, runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf))
	out = buf.String()
	assert.NotContains(t, out, "\x1b")
	assert.NotContains(t, out, "\x07")
	assert.Contains(t, out, "unverified (check[31m failed[0m)")
}

func TestProjectGitHubBind_AutoSelectAndErrors(t *testing.T) {
	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	baseInfo := &hubclient.ProjectGitHub{
		ProjectID: "proj-1",
		App:       hubclient.ProjectGitHubApp{Configured: true, WebHost: "github.com"},
		Remote:    hubclient.ProjectGitHubRemote{Owner: "Acme", Repo: "api", OnAppHost: true},
	}

	t.Run("auto-selects single matching active installation (case-insensitive)", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{info: baseInfo}
		ghApp := &fakeProjectGitHubApp{
			installations: []hubclient.GitHubInstallation{
				{InstallationID: 1001, AccountLogin: "other-org", AccountType: "Organization", Status: "active"},
				{InstallationID: 2002, AccountLogin: "acme", AccountType: "Organization", Status: "suspended"},
				{InstallationID: 4412, AccountLogin: "acme", AccountType: "Organization", Status: "active"},
			},
		}
		var buf bytes.Buffer
		err := runProjectGitHubBind(context.Background(), projects, ghApp, "proj-1", 0, &buf)
		require.NoError(t, err)
		assert.Equal(t, []int64{4412}, projects.bindCalls)
		assert.Contains(t, buf.String(), "acme (#4412)")
	})

	t.Run("errors when zero matching active installations", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{info: baseInfo}
		ghApp := &fakeProjectGitHubApp{
			installations: []hubclient.GitHubInstallation{
				{InstallationID: 1001, AccountLogin: "other-org", AccountType: "Organization", Status: "active"},
				{InstallationID: 2002, AccountLogin: "acme", AccountType: "Organization", Status: "suspended"},
			},
		}
		var buf bytes.Buffer
		err := runProjectGitHubBind(context.Background(), projects, ghApp, "proj-1", 0, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `no active GitHub App installation found matching owner "Acme"`)
		assert.Empty(t, projects.bindCalls)
	})

	t.Run("errors listing candidates when multiple active installations match", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{info: baseInfo}
		ghApp := &fakeProjectGitHubApp{
			installations: []hubclient.GitHubInstallation{
				{InstallationID: 4412, AccountLogin: "acme", AccountType: "Organization", Status: "active"},
				{InstallationID: 5512, AccountLogin: "ACME", AccountType: "Organization", Status: "active"},
			},
		}
		var buf bytes.Buffer
		err := runProjectGitHubBind(context.Background(), projects, ghApp, "proj-1", 0, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "multiple active GitHub App installations match")
		assert.Contains(t, err.Error(), "4412")
		assert.Contains(t, err.Error(), "5512")
		assert.Contains(t, err.Error(), "--installation")
		assert.Empty(t, projects.bindCalls)
	})

	t.Run("explicit --installation binds directly without listing", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{info: baseInfo}
		ghApp := &fakeProjectGitHubApp{}
		var buf bytes.Buffer
		err := runProjectGitHubBind(context.Background(), projects, ghApp, "proj-1", 9999, &buf)
		require.NoError(t, err)
		assert.Equal(t, []int64{9999}, projects.bindCalls)
		assert.Contains(t, buf.String(), "#9999")
	})

	t.Run("strips control characters from candidate account login and type", func(t *testing.T) {
		evilInfo := &hubclient.ProjectGitHub{
			ProjectID: "proj-1",
			App:       hubclient.ProjectGitHubApp{Configured: true, WebHost: "github.com"},
			Remote:    hubclient.ProjectGitHubRemote{Owner: "acme\x1b[31m", Repo: "api", OnAppHost: true},
		}
		projects := &fakeProjectGitHubProjects{info: evilInfo}
		ghApp := &fakeProjectGitHubApp{
			installations: []hubclient.GitHubInstallation{
				{InstallationID: 4412, AccountLogin: "acme\x1b[31m", AccountType: "Org\x1b]0;pwn\x07", Status: "active"},
				{InstallationID: 5512, AccountLogin: "ACME\x1b[31m", AccountType: "User\x07", Status: "active"},
			},
		}
		var buf bytes.Buffer
		err := runProjectGitHubBind(context.Background(), projects, ghApp, "proj-1", 0, &buf)
		require.Error(t, err)
		// Check only the candidate list lines (the %q owner uses Go quoting).
		lines := strings.Split(err.Error(), "\n")
		require.GreaterOrEqual(t, len(lines), 3)
		for _, line := range lines[1:] {
			assert.NotContains(t, line, "\x1b")
			assert.NotContains(t, line, "\x07")
		}
	})
}

func TestProjectGitHubUnbind(t *testing.T) {
	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	projects := &fakeProjectGitHubProjects{}
	var buf bytes.Buffer
	err := runProjectGitHubUnbind(context.Background(), projects, "proj-1", &buf)
	require.NoError(t, err)
	assert.True(t, projects.unbindHit)
	assert.Contains(t, buf.String(), "Removed GitHub App installation from project proj-1.")
}

func TestProjectGitHubPermissions_ShowAndWarnings(t *testing.T) {
	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	projects := &fakeProjectGitHubProjects{
		info: &hubclient.ProjectGitHub{
			ProjectID: "proj-1",
			Permissions: hubclient.ProjectGitHubPermissions{
				Mode:          "custom",
				AppGrantKnown: true,
				Requested: map[string]string{
					"contents": "write",
					"issues":   "write",
					"checks":   "read",
					"metadata": "read",
				},
				AppGranted: map[string]string{
					"contents": "write",
					"issues":   "read",
					"metadata": "read",
				},
				Effective: map[string]string{
					"contents": "read",
					"issues":   "read",
					"checks":   "read",
					"metadata": "read",
				},
				Capped: []string{"contents", "issues"},
				CapReasons: map[string]string{
					"contents": "association_read_only",
				},
			},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, runProjectGitHubPermissionsShow(context.Background(), projects, "proj-1", &buf))
	out := buf.String()
	assert.Contains(t, out, "Token Permissions (mode: custom)")
	assert.Contains(t, out, "association is read-only")
	// Issues (write > read) and Checks (read > none) exceed App grant in custom mode.
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Issues") || strings.HasPrefix(line, "Checks") {
			assert.Contains(t, line, "the App does not grant this; tokens will fail until the App is updated", "line: %s", line)
		}
		if strings.HasPrefix(line, "Contents") || strings.HasPrefix(line, "Metadata") {
			assert.NotContains(t, line, "the App does not grant this", "line: %s", line)
		}
	}

	// When AppGrantKnown is false and AppGranted is nil, do not emit false beyond-grant warnings.
	projects.info.Permissions.AppGrantKnown = false
	projects.info.Permissions.AppGranted = nil
	buf.Reset()
	require.NoError(t, runProjectGitHubPermissionsShow(context.Background(), projects, "proj-1", &buf))
	assert.Contains(t, buf.String(), "App permissions not yet loaded.")
	assert.NotContains(t, buf.String(), "the App does not grant this")
}

func TestProjectGitHubPermissions_ShowWorkflowsRow(t *testing.T) {
	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	projects := &fakeProjectGitHubProjects{
		info: &hubclient.ProjectGitHub{
			ProjectID: "proj-1",
			Permissions: hubclient.ProjectGitHubPermissions{
				Mode:          "custom",
				AppGrantKnown: true,
				Requested:     map[string]string{"contents": "write", "workflows": "write"},
				AppGranted:    map[string]string{"contents": "write", "metadata": "read"},
				Effective:     map[string]string{"contents": "write", "workflows": "write"},
			},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, runProjectGitHubPermissionsShow(context.Background(), projects, "proj-1", &buf))
	var workflowsLine string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(line, "Workflows") {
			workflowsLine = line
		}
	}
	require.NotEmpty(t, workflowsLine, "output:\n%s", buf.String())
	assert.Equal(t, []string{"Workflows", "write", "-", "write"}, strings.Fields(workflowsLine)[:4])
	assert.Contains(t, workflowsLine, "the App does not grant this; tokens will fail until the App is updated")
}

func TestParseGitHubTokenPermissionsArgs(t *testing.T) {
	t.Run("parses valid permissions including none", func(t *testing.T) {
		got, err := parseGitHubTokenPermissionsArgs([]string{
			"contents=write",
			"pull_requests=read",
			"issues=none",
			"metadata=read",
			"checks=write",
			"actions=none",
		})
		require.NoError(t, err)
		assert.Equal(t, hubclient.GitHubTokenPermissions{
			Contents:     "write",
			PullRequests: "read",
			Issues:       "",
			Metadata:     "read",
			Checks:       "write",
			Actions:      "",
		}, got)
	})

	t.Run("parses workflows=write", func(t *testing.T) {
		got, err := parseGitHubTokenPermissionsArgs([]string{
			"contents=write",
			"metadata=read",
			"workflows=write",
		})
		require.NoError(t, err)
		assert.Equal(t, hubclient.GitHubTokenPermissions{
			Contents:  "write",
			Metadata:  "read",
			Workflows: "write",
		}, got)
	})

	t.Run("parses workflows=none", func(t *testing.T) {
		got, err := parseGitHubTokenPermissionsArgs([]string{
			"contents=write",
			"workflows=none",
		})
		require.NoError(t, err)
		assert.Equal(t, hubclient.GitHubTokenPermissions{Contents: "write"}, got)
	})

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"empty args", nil, "at least one permission"},
		{"missing equals", []string{"contents"}, "expected key=level"},
		{"unknown key", []string{"deployments=write"}, "unknown permission"},
		{"invalid level", []string{"contents=admin"}, "invalid level"},
		{"duplicate key", []string{"contents=read", "contents=write"}, "duplicate permission"},
		{"all none", []string{"contents=none", "issues=none"}, "at least one permission must be set"},
		{"workflows read", []string{"contents=write", "workflows=read"}, "GitHub has no read level for workflows"},
		{"workflows invalid level", []string{"workflows=admin"}, `must be "none" or "write"`},
		{"workflows only none", []string{"workflows=none"}, "at least one permission must be set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseGitHubTokenPermissionsArgs(tc.args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestProjectGitHubPermissions_SetAndReset(t *testing.T) {
	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	projects := &fakeProjectGitHubProjects{
		info: &hubclient.ProjectGitHub{
			ProjectID: "proj-1",
			Permissions: hubclient.ProjectGitHubPermissions{
				Mode:          "custom",
				AppGrantKnown: true,
				Requested:     map[string]string{"contents": "read", "metadata": "read"},
				AppGranted:    map[string]string{"contents": "write", "metadata": "read"},
				Effective:     map[string]string{"contents": "read", "metadata": "read"},
			},
		},
	}

	var buf bytes.Buffer
	perms := hubclient.GitHubTokenPermissions{Contents: "read", Metadata: "read"}
	require.NoError(t, runProjectGitHubPermissionsSet(context.Background(), projects, "proj-1", perms, &buf))
	assert.Equal(t, []hubclient.GitHubTokenPermissions{perms}, projects.setPermsCalls)
	assert.Contains(t, buf.String(), "Updated custom GitHub token permissions for project proj-1.")
	assert.Contains(t, buf.String(), "Token Permissions (mode: custom)")

	projects.info.Permissions.Mode = "default"
	buf.Reset()
	require.NoError(t, runProjectGitHubPermissionsReset(context.Background(), projects, "proj-1", &buf))
	assert.True(t, projects.resetPermsHit)
	assert.Contains(t, buf.String(), "Reset GitHub token permissions to defaults for project proj-1.")
	assert.Contains(t, buf.String(), "Token Permissions (mode: default)")
}

func TestProjectGitHubPermissions_StripsControlChars(t *testing.T) {
	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	projects := &fakeProjectGitHubProjects{
		info: &hubclient.ProjectGitHub{
			ProjectID: "proj-1",
			Permissions: hubclient.ProjectGitHubPermissions{
				Mode:          "custom\x1b[31m\x07",
				AppGrantKnown: true,
				Requested: map[string]string{
					"contents": "write\x1b[31m",
					"issues":   "write\x1b]0;title\x07",
					"checks":   "\x1b\x07",
					"metadata": "read",
				},
				AppGranted: map[string]string{
					"contents": "read\x1b[2J",
					"issues":   "read\x7f",
					"metadata": "read",
				},
				Effective: map[string]string{
					"contents": "read\x07",
					"issues":   "read\x1b[0m",
					"metadata": "read",
				},
				CapReasons: map[string]string{
					"issues": "app_grant",
					"checks": "app_grant",
				},
			},
		},
	}

	t.Run("show table strips control chars and preserves normal values", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, runProjectGitHubPermissionsShow(context.Background(), projects, "proj-1", &buf))
		out := buf.String()
		assert.NotContains(t, out, "\x1b", "ESC control characters must be stripped")
		assert.NotContains(t, out, "\x07", "BEL control characters must be stripped")
		assert.NotContains(t, out, "\x7f", "DEL control characters must be stripped")
		assert.Contains(t, out, "Token Permissions (mode: custom[31m)")
		assert.Contains(t, out, "write[31m")
		assert.Contains(t, out, "read[2J")
		assert.Contains(t, out, "app not granted write]0;title")
		assert.Contains(t, out, "capped by app grant")
		// Normal values remain unchanged.
		var metadataLine string
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "Metadata") {
				metadataLine = line
				break
			}
		}
		require.NotEmpty(t, metadataLine)
		assert.Equal(t, []string{"Metadata", "read", "read", "read"}, strings.Fields(metadataLine))
	})

	t.Run("set and reset strip control chars from project ID and table", func(t *testing.T) {
		var buf bytes.Buffer
		perms := hubclient.GitHubTokenPermissions{Contents: "read", Metadata: "read"}
		require.NoError(t, runProjectGitHubPermissionsSet(context.Background(), projects, "proj\x1b[31m-1\x07", perms, &buf))
		out := buf.String()
		assert.NotContains(t, out, "\x1b")
		assert.NotContains(t, out, "\x07")
		assert.NotContains(t, out, "\x7f")
		assert.Contains(t, out, "Updated custom GitHub token permissions for project proj[31m-1.")
		assert.Contains(t, out, "Token Permissions (mode: custom[31m)")

		buf.Reset()
		require.NoError(t, runProjectGitHubPermissionsReset(context.Background(), projects, "proj\x1b[31m-1\x07", &buf))
		out = buf.String()
		assert.NotContains(t, out, "\x1b")
		assert.NotContains(t, out, "\x07")
		assert.NotContains(t, out, "\x7f")
		assert.Contains(t, out, "Reset GitHub token permissions to defaults for project proj[31m-1.")
		assert.Contains(t, out, "Token Permissions (mode: custom[31m)")
	})
}

func TestProjectGitHub_SanitizesSingleLineAndBidi(t *testing.T) {
	prevFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFmt })

	assertNoUnsafeChars := func(t *testing.T, out string) {
		t.Helper()
		for _, bad := range []string{"\x1b", "\x07", "\x7f", "\r", "\t", "\u0085", "\u202a", "\u202e", "\u202c", "\u2066", "\u2069", "\u200e", "\u200f", "\u200b", "\ufeff", "\u2028", "\u2029", "\U000e0067", "\U000e007f"} {
			assert.NotContains(t, out, bad, "output must not contain %q", bad)
		}
	}

	t.Run("status sanitizes all fields including WebHost, BoundAt, BoundBy, custom basis, and preserves non-ASCII", func(t *testing.T) {
		instID := int64(4412)
		adminBasis := "admin_binding"
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: "proj-1",
				App: hubclient.ProjectGitHubApp{
					Configured: true,
					Slug:       "scion\n\r\t\u202ebot\u202c-café",
					WebHost:    "github.com\nFake: line\r\t\u2066host\u2069\u2028ls",
				},
				Remote: hubclient.ProjectGitHubRemote{
					Owner:     "acme\n\r\t\u200eorg",
					Repo:      "api\n\r\t\u200f日本語",
					OnAppHost: true,
				},
				Association: hubclient.ProjectGitHubAssociation{
					InstallationID: &instID,
					AccountLogin:   "acme\n\r\t\u202elogin",
					Basis:          &adminBasis,
					WriteAllowed:   true,
					BoundBy:        "user\n\r\t\u2066id",
					BoundByName:    "Dana\n\r\t\u202eAdmin می\u200cخواهم 👨\u200d👩\u200d👧",
					BoundAt:        "2026-11-20T12:00:00Z\nForged: line\r\t\u202e\u2029ps",
					Authorized:     true,
					Verified:       true,
				},
				Status: &hubclient.GitHubAppProjectStatus{
					State:        "error\n\r\t\u202estate",
					ErrorMessage: "bad\n\r\t\u0085\u2066token\u2069\U000e0067\U000e007f 日本語",
				},
				Permissions: hubclient.ProjectGitHubPermissions{
					Mode:          "custom\nForged\r\t\u202e",
					AppGrantKnown: true,
					Requested:     map[string]string{"contents": "write\nForged\tcol\r\u202e\u2028sep"},
					AppGranted:    map[string]string{"contents": "read\n\r\t\u2066\u2029ps"},
					Effective:     map[string]string{"contents": "read\n\r\t\u200f\u0085nel"},
					CapReasons:    map[string]string{"contents": "app_grant"},
				},
			},
		}

		var buf bytes.Buffer
		require.NoError(t, runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf))
		out := buf.String()
		assertNoUnsafeChars(t, out)
		assert.NotContains(t, out, "\nFake: line")
		assert.NotContains(t, out, "\nForged: line")
		assert.NotContains(t, out, "\nForged")
		assert.Contains(t, out, "Repository:    acme  org/api  日本語 (github.com Fake: line host ls)")
		assert.Contains(t, out, "GitHub App:    @scion  bot-café (configured)")
		assert.Contains(t, out, "Installation:  acme  login (#4412)")
		assert.Contains(t, out, "Authorized by: admin_binding (Dana  Admin می\u200cخواهم 👨\u200d👩\u200d👧, 2026-11-20T12:00:00Z Forged: line  ps)")
		assert.Contains(t, out, "Status:        error  state (bad   token 日本語)")
		assert.Contains(t, out, "Token Permissions (mode: custom Forged )")
		assert.Contains(t, out, "write Forgedcol  sep")
		assert.Contains(t, out, "read   ps")
		assert.Contains(t, out, "read   nel")

		// Fallback to BoundBy when BoundByName is empty, and custom basis + unauthorized reason.
		projects.info.Association.BoundByName = ""
		buf.Reset()
		require.NoError(t, runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf))
		assertNoUnsafeChars(t, buf.String())
		assert.Contains(t, buf.String(), "Authorized by: admin_binding (user  id, 2026-11-20T12:00:00Z Forged: line  ps)")

		customBasis := "custom\nForged\r\t\u202ebasis"
		projects.info.Association.Basis = &customBasis
		buf.Reset()
		require.NoError(t, runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf))
		assertNoUnsafeChars(t, buf.String())
		assert.NotContains(t, buf.String(), "\nForged")
		assert.Contains(t, buf.String(), "Authorized by: custom Forged basis")

		projects.info.Association.Authorized = false
		projects.info.Association.Verified = true
		projects.info.Association.Reason = "denied\nForged\r\t\u202e café"
		buf.Reset()
		require.NoError(t, runProjectGitHubStatus(context.Background(), projects, "proj-1", &buf))
		assertNoUnsafeChars(t, buf.String())
		assert.NotContains(t, buf.String(), "\nForged")
		assert.Contains(t, buf.String(), "Authorized:    no (denied Forged  café)")
	})

	t.Run("bind sanitizes project ID, account login, candidates, and web host error", func(t *testing.T) {
		rawProjID := "proj\nForged\r\t\u202e-café"
		rawLogin := "acme\n\r\t\u2066org"
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: rawProjID,
				App:       hubclient.ProjectGitHubApp{Configured: true, WebHost: "github.com"},
				Remote:    hubclient.ProjectGitHubRemote{Owner: rawLogin, Repo: "api", OnAppHost: true},
			},
			bindResp: &hubclient.BindGitHubInstallationResponse{
				ProjectID:      rawProjID,
				InstallationID: 4412,
				Status:         "associated",
			},
		}
		ghApp := &fakeProjectGitHubApp{
			installations: []hubclient.GitHubInstallation{
				{InstallationID: 4412, AccountLogin: rawLogin, AccountType: "Organization", Status: "active"},
			},
		}

		// Auto-select branch.
		var buf bytes.Buffer
		require.NoError(t, runProjectGitHubBind(context.Background(), projects, ghApp, rawProjID, 0, &buf))
		out := buf.String()
		assertNoUnsafeChars(t, out)
		assert.Equal(t, 1, strings.Count(out, "\n"), "output must be a single line: %q", out)
		assert.Contains(t, out, "Bound GitHub App installation acme  org (#4412) to project proj Forged -café.")

		// Explicit --installation branch.
		projects.bindResp.InstallationID = 9999
		buf.Reset()
		require.NoError(t, runProjectGitHubBind(context.Background(), projects, ghApp, rawProjID, 9999, &buf))
		out = buf.String()
		assertNoUnsafeChars(t, out)
		assert.Equal(t, 1, strings.Count(out, "\n"), "output must be a single line: %q", out)
		assert.Contains(t, out, "Bound GitHub App installation #9999 to project proj Forged -café.")

		// Multiple candidates error.
		ghApp.installations = []hubclient.GitHubInstallation{
			{InstallationID: 4412, AccountLogin: rawLogin, AccountType: "Org\nForged\r\t\u202e", Status: "active"},
			{InstallationID: 5512, AccountLogin: rawLogin, AccountType: "User\n\r\t\u2066日本語", Status: "active"},
		}
		buf.Reset()
		err := runProjectGitHubBind(context.Background(), projects, ghApp, rawProjID, 0, &buf)
		require.Error(t, err)
		lines := strings.Split(err.Error(), "\n")
		require.Len(t, lines, 3, "expected header + 2 candidate lines, got: %q", err.Error())
		for _, line := range lines[1:] {
			assertNoUnsafeChars(t, line)
		}
		assert.Contains(t, lines[2], "User  日本語")

		// Non-App-host error sanitizes WebHost.
		projects.info.Remote.OnAppHost = false
		projects.info.App.WebHost = "ghe.example.com\nForged\r\t\u202e"
		err = runProjectGitHubBind(context.Background(), projects, ghApp, rawProjID, 0, &buf)
		require.Error(t, err)
		assertNoUnsafeChars(t, err.Error())
		assert.NotContains(t, err.Error(), "\n")
		assert.Contains(t, err.Error(), "(ghe.example.com Forged )")
	})

	t.Run("unbind sanitizes project ID and preserves non-ASCII", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{}
		var buf bytes.Buffer
		err := runProjectGitHubUnbind(context.Background(), projects, "proj\nForged\r\t\u202e-日本語", &buf)
		require.NoError(t, err)
		out := buf.String()
		assertNoUnsafeChars(t, out)
		assert.Equal(t, 1, strings.Count(out, "\n"), "output must be a single line: %q", out)
		assert.Contains(t, out, "Removed GitHub App installation from project proj Forged -日本語.")
	})

	t.Run("permissions show, set, and reset sanitize newlines, tabs, CR, and bidi in table and project ID", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: "proj-1",
				Permissions: hubclient.ProjectGitHubPermissions{
					Mode:          "custom\nForged\r\t\u202e",
					AppGrantKnown: true,
					Requested: map[string]string{
						"contents": "write\nForged\tcol\r\u202e\u2028ls\u2029ps\u0085nel",
						"metadata": "read",
					},
					AppGranted: map[string]string{
						"contents": "read\n\r\t\u2066",
						"metadata": "read",
					},
					Effective: map[string]string{
						"contents": "read\n\r\t\u200f",
						"metadata": "read",
					},
					CapReasons: map[string]string{
						"contents": "app_grant",
					},
				},
			},
		}

		var buf bytes.Buffer
		require.NoError(t, runProjectGitHubPermissionsShow(context.Background(), projects, "proj-1", &buf))
		out := buf.String()
		assertNoUnsafeChars(t, out)
		assert.NotContains(t, out, "\nForged")
		// Header + column header + 7 permission rows = 9 lines.
		assert.Len(t, strings.Split(strings.TrimRight(out, "\n"), "\n"), 9, "table must keep exact row count: %q", out)

		rawProjID := "proj\nForged\r\t\u202e-café"
		buf.Reset()
		perms := hubclient.GitHubTokenPermissions{Contents: "read", Metadata: "read"}
		require.NoError(t, runProjectGitHubPermissionsSet(context.Background(), projects, rawProjID, perms, &buf))
		out = buf.String()
		assertNoUnsafeChars(t, out)
		assert.NotContains(t, out, "\nForged")
		assert.Contains(t, out, "Updated custom GitHub token permissions for project proj Forged -café.")

		buf.Reset()
		require.NoError(t, runProjectGitHubPermissionsReset(context.Background(), projects, rawProjID, &buf))
		out = buf.String()
		assertNoUnsafeChars(t, out)
		assert.NotContains(t, out, "\nForged")
		assert.Contains(t, out, "Reset GitHub token permissions to defaults for project proj Forged -café.")
	})

	t.Run("JSON output preserves raw values faithfully across status, bind, unbind, and permissions", func(t *testing.T) {
		outputFormat = "json"
		t.Cleanup(func() { outputFormat = "" })

		rawProjID := "proj\n\t\u202e-1"
		rawHost := "github.com\n\u202e"
		rawMode := "custom\n\u2066"
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: rawProjID,
				App:       hubclient.ProjectGitHubApp{Configured: true, WebHost: rawHost},
				Permissions: hubclient.ProjectGitHubPermissions{
					Mode: rawMode,
				},
			},
			bindResp: &hubclient.BindGitHubInstallationResponse{
				ProjectID:      rawProjID,
				InstallationID: 9999,
				Status:         "associated",
			},
		}
		ghApp := &fakeProjectGitHubApp{}

		// status --json
		stdout, _ := captureStdoutStderr(t, func() {
			require.NoError(t, runProjectGitHubStatus(context.Background(), projects, rawProjID, io.Discard))
		})
		var gotStatus hubclient.ProjectGitHub
		require.NoError(t, json.Unmarshal([]byte(stdout), &gotStatus))
		assert.Equal(t, rawHost, gotStatus.App.WebHost)
		assert.Equal(t, rawMode, gotStatus.Permissions.Mode)

		// bind --json
		stdout, _ = captureStdoutStderr(t, func() {
			require.NoError(t, runProjectGitHubBind(context.Background(), projects, ghApp, rawProjID, 9999, io.Discard))
		})
		var gotBind hubclient.BindGitHubInstallationResponse
		require.NoError(t, json.Unmarshal([]byte(stdout), &gotBind))
		assert.Equal(t, rawProjID, gotBind.ProjectID)

		// unbind --json
		stdout, _ = captureStdoutStderr(t, func() {
			require.NoError(t, runProjectGitHubUnbind(context.Background(), projects, rawProjID, io.Discard))
		})
		var gotUnbind ActionResult
		require.NoError(t, json.Unmarshal([]byte(stdout), &gotUnbind))
		assert.Equal(t, rawProjID, gotUnbind.Details["project_id"])

		// permissions --json
		stdout, _ = captureStdoutStderr(t, func() {
			require.NoError(t, runProjectGitHubPermissionsShow(context.Background(), projects, rawProjID, io.Discard))
		})
		var gotPerms hubclient.ProjectGitHubPermissions
		require.NoError(t, json.Unmarshal([]byte(stdout), &gotPerms))
		assert.Equal(t, rawMode, gotPerms.Mode)
	})
}

func TestProjectGitHub_AgentModeAndWindowsGates(t *testing.T) {
	// Agent mode: status, permissions (read), and repos list allowed;
	// bind, unbind, permissions set/reset, and repos add/remove NOT allowed.
	assert.True(t, agentAllowed["project.github"], "project.github must be allowed in agent mode")
	assert.True(t, agentAllowed["project.github.status"], "project.github.status must be allowed in agent mode")
	assert.True(t, agentAllowed["project.github.permissions"], "project.github.permissions must be allowed in agent mode")
	assert.True(t, agentAllowed["project.github.repos"], "project.github.repos must be allowed in agent mode")
	assert.True(t, agentAllowed["project.github.repos.list"], "project.github.repos.list must be allowed in agent mode")
	assert.False(t, agentAllowed["project.github.bind"], "project.github.bind must NOT be allowed in agent mode")
	assert.False(t, agentAllowed["project.github.unbind"], "project.github.unbind must NOT be allowed in agent mode")
	assert.False(t, agentAllowed["project.github.permissions.set"], "project.github.permissions.set must NOT be allowed in agent mode")
	assert.False(t, agentAllowed["project.github.permissions.reset"], "project.github.permissions.reset must NOT be allowed in agent mode")
	assert.False(t, agentAllowed["project.github.repos.add"], "project.github.repos.add must NOT be allowed in agent mode")
	assert.False(t, agentAllowed["project.github.repos.remove"], "project.github.repos.remove must NOT be allowed in agent mode")

	// Windows gate: all subcommands + parents allowed (pure Hub API).
	root, ran := gateTestTree(t)
	applyPlatformRestrictions(root, "windows")
	for _, args := range [][]string{
		{"project", "github", "status"},
		{"project", "github", "bind"},
		{"project", "github", "unbind"},
		{"project", "github", "permissions"},
		{"project", "github", "permissions", "set"},
		{"project", "github", "permissions", "reset"},
		{"project", "github", "repos"},
		{"project", "github", "repos", "list"},
		{"project", "github", "repos", "add"},
		{"project", "github", "repos", "remove"},
	} {
		*ran = nil
		root.SetArgs(args)
		err := root.Execute()
		require.NoError(t, err, "expected %v to be allowed on Windows", args)
		assert.NotEmpty(t, *ran, "expected %v to execute on Windows", args)
	}
}

func TestProjectGitHubRepos_ListAddRemove(t *testing.T) {
	t.Run("experiment off returns clear error", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{ProjectID: "proj-1", ExtraRepos: nil},
		}
		var buf bytes.Buffer
		err := runProjectGitHubReposList(context.Background(), projects, "proj-1", &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hub.github_extra_repos")
	})

	t.Run("list renders table and policy", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: "proj-1",
				ExtraRepos: &hubclient.ProjectGitHubExtraRepos{
					Policy:  "project_admin",
					Max:     20,
					Version: "v1",
					Repos: []hubclient.ProjectGitHubExtraRepoEntry{
						{Repo: "acme/shared-lib", Status: "ok", AddedBy: "alice"},
						{Repo: "acme/skills", Status: "removed_from_installation", AddedBy: "bob"},
					},
				},
			},
		}
		var buf bytes.Buffer
		require.NoError(t, runProjectGitHubReposList(context.Background(), projects, "proj-1", &buf))
		out := buf.String()
		assert.Contains(t, out, "Extra Read-Only Repositories (2 of 20, policy: project_admin)")
		assert.Contains(t, out, "acme/shared-lib")
		assert.Contains(t, out, "removed_from_installation")
	})

	t.Run("add merges into existing list with expected version", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: "proj-1",
				ExtraRepos: &hubclient.ProjectGitHubExtraRepos{
					Policy:  "project_admin",
					Max:     20,
					Version: "v1",
					Repos: []hubclient.ProjectGitHubExtraRepoEntry{
						{Repo: "acme/shared-lib", Status: "ok"},
					},
				},
			},
		}
		var buf bytes.Buffer
		require.NoError(t, runProjectGitHubReposAdd(context.Background(), projects, "proj-1", []string{"acme/protos"}, &buf))
		require.Len(t, projects.setExtraReposCalls, 1)
		assert.Equal(t, []string{"acme/shared-lib", "acme/protos"}, projects.setExtraReposCalls[0].repos)
		assert.Equal(t, "v1", projects.setExtraReposCalls[0].expectedVersion)
		assert.Contains(t, buf.String(), "Added acme/protos")
	})

	t.Run("add rejects invalid format and duplicates", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: "proj-1",
				ExtraRepos: &hubclient.ProjectGitHubExtraRepos{
					Policy:  "project_admin",
					Max:     20,
					Version: "v1",
					Repos:   []hubclient.ProjectGitHubExtraRepoEntry{{Repo: "acme/shared-lib", Status: "ok"}},
				},
			},
		}
		var buf bytes.Buffer
		err := runProjectGitHubReposAdd(context.Background(), projects, "proj-1", []string{"not-a-repo"}, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected owner/name")

		err = runProjectGitHubReposAdd(context.Background(), projects, "proj-1", []string{"ACME/SHARED-LIB"}, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already in")
	})

	t.Run("remove partial uses PUT and remove last uses DELETE", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: "proj-1",
				ExtraRepos: &hubclient.ProjectGitHubExtraRepos{
					Policy:  "project_admin",
					Max:     20,
					Version: "v2",
					Repos: []hubclient.ProjectGitHubExtraRepoEntry{
						{Repo: "acme/shared-lib", Status: "ok"},
						{Repo: "acme/protos", Status: "ok"},
					},
				},
			},
		}
		var buf bytes.Buffer
		require.NoError(t, runProjectGitHubReposRemove(context.Background(), projects, "proj-1", []string{"ACME/SHARED-LIB"}, &buf))
		require.Len(t, projects.setExtraReposCalls, 1)
		assert.Equal(t, []string{"acme/protos"}, projects.setExtraReposCalls[0].repos)
		assert.Equal(t, "v2", projects.setExtraReposCalls[0].expectedVersion)
		assert.False(t, projects.clearExtraReposHit)

		// Now remove the last remaining repo -> calls DELETE (ClearGitHubExtraRepos).
		projects.info.ExtraRepos.Repos = []hubclient.ProjectGitHubExtraRepoEntry{{Repo: "acme/protos", Status: "ok"}}
		projects.info.ExtraRepos.Version = "v3"
		buf.Reset()
		require.NoError(t, runProjectGitHubReposRemove(context.Background(), projects, "proj-1", []string{"acme/protos"}, &buf))
		assert.True(t, projects.clearExtraReposHit)
		assert.Equal(t, "v3", projects.clearExtraReposVer)
		assert.Contains(t, buf.String(), "No extra read-only repositories configured.")
	})

	t.Run("remove rejects repo not in list", func(t *testing.T) {
		projects := &fakeProjectGitHubProjects{
			info: &hubclient.ProjectGitHub{
				ProjectID: "proj-1",
				ExtraRepos: &hubclient.ProjectGitHubExtraRepos{
					Policy:  "project_admin",
					Max:     20,
					Version: "v1",
					Repos:   []hubclient.ProjectGitHubExtraRepoEntry{{Repo: "acme/shared-lib", Status: "ok"}},
				},
			},
		}
		var buf bytes.Buffer
		err := runProjectGitHubReposRemove(context.Background(), projects, "proj-1", []string{"acme/missing"}, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not in the project's extra repositories list")
	})
}
