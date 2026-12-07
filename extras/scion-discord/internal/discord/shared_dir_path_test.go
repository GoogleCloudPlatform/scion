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

package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

const sharedDirTestProjectID = "abcd1234-ef56-7890-abcd-ef1234567890"

// stubSharedDirSettings replaces the global settings loader with gs.
func stubSharedDirSettings(t *testing.T, gs *config.VersionedSettings) {
	t.Helper()
	orig := loadSharedDirSettings
	loadSharedDirSettings = func() (*config.VersionedSettings, error) { return gs, nil }
	t.Cleanup(func() { loadSharedDirSettings = orig })
}

// nfsSettings returns fake settings selecting the nfs backend with share
// "share1" under mountRoot.
func nfsSettings(mountRoot string) *config.VersionedSettings {
	return &config.VersionedSettings{
		Server: &config.V1ServerConfig{
			SharedDirStorage: &config.V1SharedDirStorageConfig{
				Backend: "nfs",
				NFS: &config.V1NFSConfig{
					MountRoot: mountRoot,
					Shares:    []config.V1NFSShare{{ID: "share1"}},
				},
			},
		},
	}
}

// mountedNFSRoot returns a temp mount root with share1 present, and the
// expected (symlink-resolved) host path of the project's shared dir name.
func mountedNFSRoot(t *testing.T, name string) (mountRoot, sharedDir string) {
	t.Helper()
	mountRoot = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(mountRoot, "share1"), 0o755))
	resolved, err := filepath.EvalSymlinks(mountRoot)
	require.NoError(t, err)
	return mountRoot, filepath.Join(resolved, "share1", "projects", sharedDirTestProjectID, "shared-dirs", name)
}

func localSharedDir(home, name string) string {
	return filepath.Join(home, ".scion", "project-configs", "my-project__abcd1234", "shared-dirs", name)
}

func attachmentServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("attachment-bytes"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func downloadTestAttachment(t *testing.T) (string, error) {
	t.Helper()
	srv := attachmentServer(t)
	b := &DiscordBroker{log: discardLogger(), httpClient: srv.Client()}
	att := &discordgo.MessageAttachment{ID: "att-1", Filename: "note.txt", URL: srv.URL + "/note.txt", Size: 16}
	agentPath, _, err := b.downloadDiscordAttachment(context.Background(), att, "my-project", sharedDirTestProjectID)
	return agentPath, err
}

func TestDownloadDiscordAttachment_LocalBackend(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubSharedDirSettings(t, &config.VersionedSettings{})

	agentPath, err := downloadTestAttachment(t)
	require.NoError(t, err)
	assert.Contains(t, agentPath, "/scion-volumes/scratchpad/.attachments/_discord/")

	entries, err := os.ReadDir(filepath.Join(localSharedDir(home, "scratchpad"), ".attachments", "_discord"))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestDownloadDiscordAttachment_NFSBackend(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mountRoot, nfsDir := mountedNFSRoot(t, "scratchpad")
	stubSharedDirSettings(t, nfsSettings(mountRoot))

	agentPath, err := downloadTestAttachment(t)
	require.NoError(t, err)
	assert.Contains(t, agentPath, "/scion-volumes/scratchpad/.attachments/_discord/")

	entries, err := os.ReadDir(filepath.Join(nfsDir, ".attachments", "_discord"))
	require.NoError(t, err, "attachment must be staged under the nfs shared dir")
	assert.Len(t, entries, 1)
	_, err = os.Stat(localSharedDir(home, "scratchpad"))
	assert.True(t, os.IsNotExist(err), "local shared dir must not be written for nfs")
}

func TestDownloadDiscordAttachment_NFSUnavailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubSharedDirSettings(t, nfsSettings(filepath.Join(t.TempDir(), "not-mounted")))

	_, err := downloadTestAttachment(t)
	require.Error(t, err)
	assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
	_, statErr := os.Stat(localSharedDir(home, "scratchpad"))
	assert.True(t, os.IsNotExist(statErr), "must not fall back to the local shared dir")
	assert.Contains(t, sharedDirUnavailableText("note.txt"), "note.txt")
}

func TestTranslateContainerPath_LocalBackend(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubSharedDirSettings(t, &config.VersionedSettings{})

	got, err := translateContainerPath("/scion-volumes/scratchpad/out/report.md", "my-project", sharedDirTestProjectID)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(localSharedDir(home, "scratchpad"), "out", "report.md"), got)
}

func TestTranslateContainerPath_NFSBackend(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mountRoot, nfsDir := mountedNFSRoot(t, "scratchpad")
	stubSharedDirSettings(t, nfsSettings(mountRoot))

	got, err := translateContainerPath("/workspace/.scion-volumes/scratchpad/out/report.md", "my-project", sharedDirTestProjectID)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(nfsDir, "out", "report.md"), got)
}

func TestTranslateContainerPath_NFSUnavailable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubSharedDirSettings(t, nfsSettings(filepath.Join(t.TempDir(), "not-mounted")))

	_, err := translateContainerPath("/scion-volumes/scratchpad/out/report.md", "my-project", sharedDirTestProjectID)
	require.Error(t, err)
	assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
}

func TestResolveSharedDirAttachmentPath_Backends(t *testing.T) {
	newBroker := func() *DiscordBroker {
		return &DiscordBroker{
			log:            discardLogger(),
			projectSlugMap: map[string]string{sharedDirTestProjectID: "my-project"},
		}
	}

	t.Run("local", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		stubSharedDirSettings(t, &config.VersionedSettings{})
		got := newBroker().resolveSharedDirAttachmentPath(context.Background(), "/scion-volumes/scratchpad/a.png", sharedDirTestProjectID)
		assert.Equal(t, filepath.Join(localSharedDir(home, "scratchpad"), "a.png"), got)
	})

	t.Run("nfs", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		mountRoot, nfsDir := mountedNFSRoot(t, "scratchpad")
		stubSharedDirSettings(t, nfsSettings(mountRoot))
		got := newBroker().resolveSharedDirAttachmentPath(context.Background(), "/scion-volumes/scratchpad/a.png", sharedDirTestProjectID)
		assert.Equal(t, filepath.Join(nfsDir, "a.png"), got)
	})

	t.Run("nfs unavailable", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		stubSharedDirSettings(t, nfsSettings(filepath.Join(t.TempDir(), "not-mounted")))
		got := newBroker().resolveSharedDirAttachmentPath(context.Background(), "/scion-volumes/scratchpad/a.png", sharedDirTestProjectID)
		assert.Empty(t, got)
	})
}

// bodyRecordingTransport answers every Discord REST call with an empty
// object and records each request body.
type bodyRecordingTransport struct {
	mu     sync.Mutex
	bodies []string
}

func (rt *bodyRecordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	rt.mu.Lock()
	rt.bodies = append(rt.bodies, string(body))
	rt.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{}`)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

// sentContents returns the content field of each recorded message send.
func (rt *bodyRecordingTransport) sentContents(t *testing.T) []string {
	t.Helper()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var out []string
	for _, b := range rt.bodies {
		var m struct {
			Content string `json:"content"`
		}
		if json.Unmarshal([]byte(b), &m) == nil && m.Content != "" {
			out = append(out, m.Content)
		}
	}
	return out
}

// TestInboundAttachmentErrorTextHasNoDetails checks, for both inbound
// paths, that a failed attachment tells the sender only fixed text: no
// path and none of the underlying error.
func TestInboundAttachmentErrorTextHasNoDetails(t *testing.T) {
	for _, routed := range []bool{false, true} {
		t.Run(fmt.Sprintf("routed=%v", routed), func(t *testing.T) {
			f := newDiscordRoutedFixture(t)
			if routed {
				f.enableRouted()
			}
			rt := &bodyRecordingTransport{}
			f.session.Client = &http.Client{Transport: rt}

			// A downloads path below a regular file cannot be created;
			// the resulting error names that path.
			blocker := filepath.Join(t.TempDir(), "blocker")
			require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))
			f.broker.downloadsPath = filepath.Join(blocker, "downloads")

			srv := attachmentServer(t)
			att := &discordgo.MessageAttachment{ID: "att-1", Filename: "note.txt", URL: srv.URL + "/note.txt", Size: 16}
			f.simulateMessage("hello", nil, []*discordgo.MessageAttachment{att})

			var failure string
			for _, c := range rt.sentContents(t) {
				if strings.Contains(c, "note.txt") {
					failure = c
				}
			}
			require.NotEmpty(t, failure, "the sender is told the attachment failed")
			assert.Contains(t, failure, "could not be processed")
			assert.NotContains(t, failure, "/", "the sender message must not contain a path")
			assert.NotContains(t, failure, "blocker")
			assert.NotContains(t, failure, "not a directory")
		})
	}
}

func TestAttachmentFailureText(t *testing.T) {
	raw := errors.New("open /srv/private/file: permission denied")
	generic := attachmentFailureText("a.txt", raw)
	assert.NotContains(t, generic, "/")
	assert.NotContains(t, generic, "permission denied")

	unavailable := attachmentFailureText("a.txt", fmt.Errorf("%w: mount missing at /srv/x", scionruntime.ErrSharedDirStorageUnavailable))
	assert.Equal(t, sharedDirUnavailableText("a.txt"), unavailable)
	assert.NotContains(t, unavailable, "/")
}

// --- Resolver results that must not be used as a path ---

// stubEmptyResolvedPath makes the resolver succeed with an empty Path.
func stubEmptyResolvedPath(t *testing.T) {
	t.Helper()
	orig := resolveSharedDirHost
	resolveSharedDirHost = func(*config.VersionedSettings, string, string, string, string) (scionruntime.SharedDirHostPath, error) {
		return scionruntime.SharedDirHostPath{}, nil
	}
	t.Cleanup(func() { resolveSharedDirHost = orig })
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "%s should have no entries", dir)
}

func TestResolveSharedDirHostPath_EmptyPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubSharedDirSettings(t, &config.VersionedSettings{})
	stubEmptyResolvedPath(t)

	got, err := resolveSharedDirHostPath(home, "my-project", sharedDirTestProjectID, "scratchpad")
	require.Error(t, err)
	assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
	assert.Empty(t, got)
}

func TestTranslateContainerPath_EmptyResolvedPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubSharedDirSettings(t, &config.VersionedSettings{})
	stubEmptyResolvedPath(t)

	got, err := translateContainerPath("/scion-volumes/scratchpad/out/report.md", "my-project", sharedDirTestProjectID)
	require.Error(t, err)
	assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
	assert.Empty(t, got)
}

func TestResolveSharedDirAttachmentPath_EmptyResolvedPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubSharedDirSettings(t, &config.VersionedSettings{})
	stubEmptyResolvedPath(t)

	b := &DiscordBroker{
		log:            discardLogger(),
		projectSlugMap: map[string]string{sharedDirTestProjectID: "my-project"},
	}
	assert.Empty(t, b.resolveSharedDirAttachmentPath(context.Background(), "/scion-volumes/scratchpad/a.png", sharedDirTestProjectID))
	assert.Empty(t, b.resolveSharedDirAttachmentPath(context.Background(), "/scion-volumes/scratchpad", sharedDirTestProjectID))
}

func TestDownloadDiscordAttachment_EmptyResolvedPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubSharedDirSettings(t, &config.VersionedSettings{})
	stubEmptyResolvedPath(t)
	cwd := t.TempDir()
	t.Chdir(cwd)

	_, err := downloadTestAttachment(t)
	require.Error(t, err)
	assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
	assertDirEmpty(t, cwd)
	_, statErr := os.Stat(localSharedDir(home, "scratchpad"))
	assert.True(t, os.IsNotExist(statErr), "must not fall back to the local shared dir")
}
