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

//go:build !no_sqlite

package hub

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Clients send a provider's local path either as the project's .scion
// directory or as the project root. On the embedded broker the hub
// initializes that .scion directory itself, never a .scion nested inside it.

func TestLinkedProjectScionDir(t *testing.T) {
	cases := map[string]string{
		"/work/repo":             "/work/repo/.scion",
		"/work/repo/":            "/work/repo/.scion",
		"/work/repo/.scion":      "/work/repo/.scion",
		"/work/repo/.scion/":     "/work/repo/.scion",
		"/work/repo/x/../.scion": "/work/repo/.scion",
		"/work/repo/.scionx":     "/work/repo/.scionx/.scion",
		"/work/scion":            "/work/scion/.scion",
	}
	for in, want := range cases {
		assert.Equal(t, want, linkedProjectScionDir(in), "input %q", in)
	}
}

func TestProviderLocalPath_EmbeddedAddProviderScionDirPath(t *testing.T) {
	f := brokerAssocSetup(t, "localpath-scion-dir")
	f.srv.SetEmbeddedBrokerID(f.ownBroker.ID)
	dirs := stubLinkedProjectInit(t)

	root := filepath.Join(t.TempDir(), "repo")
	scionDir := filepath.Join(root, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o755))

	rec := doRequestAsUser(t, f.srv, f.projectOwner, http.MethodPost, f.providersPath(),
		AddProviderRequest{BrokerID: f.ownBroker.ID, LocalPath: scionDir})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, []string{scionDir}, *dirs, "a path ending in .scion is initialized as is")

	rec = doRequestAsUser(t, f.srv, f.projectOwner, http.MethodPost, f.providersPath(),
		AddProviderRequest{BrokerID: f.ownBroker.ID, LocalPath: root})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, []string{scionDir, scionDir}, *dirs, "a project root gets .scion appended")
}

func TestProviderLocalPath_EmbeddedRegisterScionDirPath(t *testing.T) {
	f := brokerAssocSetup(t, "localpath-register-scion-dir")
	f.srv.SetEmbeddedBrokerID(f.ownBroker.ID)
	dirs := stubLinkedProjectInit(t)

	root := filepath.Join(t.TempDir(), "repo")
	scionDir := filepath.Join(root, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o755))

	rec := doRequestAsUser(t, f.srv, f.projectOwner, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:       f.project.ID,
		Name:     f.project.Name,
		BrokerID: f.ownBroker.ID,
		Path:     scionDir,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{scionDir}, *dirs, "a path ending in .scion is initialized as is")
}

func TestProviderLocalPath_EmbeddedRegisterProjectRootPath(t *testing.T) {
	f := brokerAssocSetup(t, "localpath-register-root")
	f.srv.SetEmbeddedBrokerID(f.ownBroker.ID)
	dirs := stubLinkedProjectInit(t)

	root := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(root, 0o755))

	rec := doRequestAsUser(t, f.srv, f.projectOwner, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:       f.project.ID,
		Name:     f.project.Name,
		BrokerID: f.ownBroker.ID,
		Path:     root,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{filepath.Join(root, ".scion")}, *dirs, "a project root gets .scion appended")
}

// With the real project init, a provider path ending in .scion initializes
// that directory: no .scion level inside it and no project config named
// after the .scion directory.
func TestProviderLocalPath_EmbeddedScionDirPathNoNestedProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Cleanup(config.OverrideIsGitRepo(func() bool { return true }))

	f := brokerAssocSetup(t, "localpath-scion-dir-real")
	f.srv.SetEmbeddedBrokerID(f.ownBroker.ID)

	root := filepath.Join(t.TempDir(), "repo")
	scionDir := filepath.Join(root, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o755))

	rec := doRequestAsUser(t, f.srv, f.projectOwner, http.MethodPost, f.providersPath(),
		AddProviderRequest{BrokerID: f.ownBroker.ID, LocalPath: scionDir})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	_, err := os.Lstat(filepath.Join(scionDir, ".scion"))
	assert.True(t, os.IsNotExist(err), "no .scion inside the provider's .scion directory, got %v", err)
	info, err := os.Stat(filepath.Join(scionDir, "templates"))
	require.NoError(t, err, "the provider's .scion directory is initialized")
	assert.True(t, info.IsDir())

	entries, err := os.ReadDir(filepath.Join(home, ".scion", "project-configs"))
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), "scion__"),
			"no project config named after the .scion directory, got %s", e.Name())
	}
}

func TestLinkedProjectInitDir_SkipsBrokerGlobalDir(t *testing.T) {
	for _, path := range []string{"/root", "/root/.scion", "/home/u", "/home/u/.scion", "/Users/u/.scion/"} {
		dir, ok := linkedProjectInitDir(path)
		assert.False(t, ok, "path %q is the broker's global directory and is not initialized", path)
		assert.Empty(t, dir, "path %q", path)
	}
	for in, want := range map[string]string{
		"/home/u/repo":        "/home/u/repo/.scion",
		"/home/u/repo/.scion": "/home/u/repo/.scion",
	} {
		dir, ok := linkedProjectInitDir(in)
		assert.True(t, ok, "path %q", in)
		assert.Equal(t, want, dir, "path %q", in)
	}
}

// The global project registered with the embedded broker's global directory
// is stored, but the hub does not run linked-project init on that directory.
func TestProviderLocalPath_EmbeddedRegisterGlobalDirIsNotInitialized(t *testing.T) {
	inits := stubLinkedProjectInit(t)
	srv, s := testServer(t)
	broker := newLocalPathTestBroker(t, s, "gd-embedded-global-broker")
	srv.SetEmbeddedBrokerID(broker.ID)

	resp, code, body := registerWithBroker(t, srv, "global", broker.ID, brokerGlobalDir)
	require.Equal(t, http.StatusOK, code, "body: %s", body)
	assert.Equal(t, "global", resp.Project.Slug)
	provider, err := s.GetProjectProvider(context.Background(), resp.Project.ID, broker.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerGlobalDir, provider.LocalPath)
	assert.Empty(t, *inits, "the broker's global directory is not initialized as a linked project")
}

// The embedded broker shares the hub's filesystem, so its own global
// directory is skipped even when its home is outside the /root, /home and
// /Users shapes that isBrokerGlobalDirPath recognizes.
func TestLinkedProjectInitDir_SkipsOwnGlobalDir(t *testing.T) {
	home := filepath.Join(t.TempDir(), "var", "lib", "svc")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.False(t, isBrokerGlobalDirPath(home), "the home must be outside the recognized shapes")

	for _, path := range []string{home, home + "/", filepath.Join(home, ".scion"), filepath.Join(home, ".scion") + "/"} {
		dir, ok := linkedProjectInitDir(path)
		assert.False(t, ok, "path %q is this process's global directory and is not initialized", path)
		assert.Empty(t, dir, "path %q", path)
	}

	// A symbolic link to the home is another spelling of the same global
	// directory.
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion"), 0o755))
	link := filepath.Join(t.TempDir(), "home-link")
	require.NoError(t, os.Symlink(home, link))
	for _, path := range []string{link, filepath.Join(link, ".scion")} {
		dir, ok := linkedProjectInitDir(path)
		assert.False(t, ok, "path %q links to this process's global directory and is not initialized", path)
		assert.Empty(t, dir, "path %q", path)
	}

	repo := filepath.Join(home, "repo")
	for _, path := range []string{repo, filepath.Join(repo, ".scion")} {
		dir, ok := linkedProjectInitDir(path)
		assert.True(t, ok, "path %q", path)
		assert.Equal(t, filepath.Join(repo, ".scion"), dir, "path %q", path)
	}
}

func TestLinkedProjectInitDir_SkipsProjectConfigsTree(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	externalProj := filepath.Join(home, ".scion", "project-configs", "myproj__12345678")
	externalScion := filepath.Join(externalProj, ".scion")
	require.NoError(t, os.MkdirAll(externalScion, 0o755))

	linkHome := filepath.Join(t.TempDir(), "home-link")
	require.NoError(t, os.Symlink(home, linkHome))

	for _, path := range []string{
		externalScion,
		externalScion + "/",
		externalProj,
		filepath.Join(linkHome, ".scion", "project-configs", "myproj__12345678", ".scion"),
	} {
		dir, ok := linkedProjectInitDir(path)
		assert.False(t, ok, "external project-configs path %q must be skipped by linked-project init", path)
		assert.Empty(t, dir, "path %q", path)
	}

	// Prefix siblings and real outdated non-git directories outside
	// project-configs must still be returned for initialization.
	sibling := filepath.Join(home, ".scion", "project-configs-other", "proj", ".scion")
	dir, ok := linkedProjectInitDir(sibling)
	assert.True(t, ok, "prefix sibling %q must not be skipped", sibling)
	assert.Equal(t, sibling, dir)

	outdatedRoot := filepath.Join(home, "old-nongit")
	outdatedScion := filepath.Join(outdatedRoot, ".scion")
	for _, path := range []string{outdatedRoot, outdatedScion} {
		dir, ok := linkedProjectInitDir(path)
		assert.True(t, ok, "real outdated directory %q must still be initialized (so it warns)", path)
		assert.Equal(t, outdatedScion, dir)
	}
}

// Linking a freshly initialized non-git project whose provider path is its
// external configuration directory under ~/.scion/project-configs produces no
// InitProject error and skips InitProject, while a workspace-root .scion
// directory outside project-configs still invokes InitProject (ptone/scion#7523).
func TestProviderLocalPath_EmbeddedRegisterExternalProjectConfigNoInitError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Cleanup(config.OverrideIsGitRepo(func() bool { return false }))

	// Initialize a real non-git project: creates .scion/ directory with project-id
	// and external config directory under ~/.scion/project-configs/<slug>__<id>/.scion.
	projRoot := filepath.Join(t.TempDir(), "fresh-nongit")
	require.NoError(t, os.MkdirAll(projRoot, 0o755))
	require.NoError(t, config.InitProject(filepath.Join(projRoot, ".scion"), nil, config.InitProjectOpts{SkipRuntimeCheck: true}))

	resolvedScionDir, isGlobal, err := config.ResolveProjectPath(projRoot)
	require.NoError(t, err)
	require.False(t, isGlobal)
	externalScionDir := config.GetProjectConfigDir(resolvedScionDir)
	require.Contains(t, externalScionDir, filepath.Join(".scion", "project-configs"))

	f := brokerAssocSetup(t, "localpath-external-config")
	f.srv.SetEmbeddedBrokerID(f.ownBroker.ID)

	// Spy on initLinkedProjectDir while still executing the real config.InitProject.
	origInit := initLinkedProjectDir
	var initErrs []error
	var initCalls []string
	initLinkedProjectDir = func(targetDir string, harnesses []api.Harness, opts ...config.InitProjectOpts) error {
		initCalls = append(initCalls, targetDir)
		err := origInit(targetDir, harnesses, opts...)
		if err != nil {
			initErrs = append(initErrs, err)
		}
		return err
	}
	t.Cleanup(func() { initLinkedProjectDir = origInit })

	rec := doRequestAsUser(t, f.srv, f.projectOwner, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:       f.project.ID,
		Name:     f.project.Name,
		BrokerID: f.ownBroker.ID,
		Path:     externalScionDir,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, initErrs, "linking an external project-configs directory must produce no InitProject error")
	assert.Empty(t, initCalls, "external project-configs directory is already initialized and must be skipped")

	// A non-external .scion directory in a non-git workspace root must still
	// run InitProject (not be skipped like project-configs).
	outdatedRoot := filepath.Join(t.TempDir(), "outdated-nongit")
	outdatedScion := filepath.Join(outdatedRoot, ".scion")
	require.NoError(t, os.MkdirAll(outdatedScion, 0o755))

	f2 := brokerAssocSetup(t, "localpath-outdated-nongit")
	f2.srv.SetEmbeddedBrokerID(f2.ownBroker.ID)
	rec2 := doRequestAsUser(t, f2.srv, f2.projectOwner, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:       f2.project.ID,
		Name:     f2.project.Name,
		BrokerID: f2.ownBroker.ID,
		Path:     outdatedScion,
	})
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	require.Len(t, initCalls, 1, "a workspace-root .scion directory must still invoke InitProject")
	assert.Empty(t, initErrs, "initializing a non-git .scion directory must succeed")
}
