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

package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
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

func stageTestFile(t *testing.T) (string, error) {
	t.Helper()
	staged, err := legacyStage("my-project", sharedDirTestProjectID, "note.txt", strings.NewReader("0123456789"))
	return staged.agentPath, err
}

func TestLegacyStage_LocalBackend(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubSharedDirSettings(t, &config.VersionedSettings{})

	agentPath, err := stageTestFile(t)
	require.NoError(t, err)
	assert.Contains(t, agentPath, "/scion-volumes/scratchpad/.attachments/_telegram/")

	entries, err := os.ReadDir(filepath.Join(localSharedDir(home, "scratchpad"), ".attachments", "_telegram"))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestLegacyStage_NFSBackend(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mountRoot, nfsDir := mountedNFSRoot(t, "scratchpad")
	stubSharedDirSettings(t, nfsSettings(mountRoot))

	agentPath, err := stageTestFile(t)
	require.NoError(t, err)
	assert.Contains(t, agentPath, "/scion-volumes/scratchpad/.attachments/_telegram/")

	entries, err := os.ReadDir(filepath.Join(nfsDir, ".attachments", "_telegram"))
	require.NoError(t, err, "attachment must be staged under the nfs shared dir")
	assert.Len(t, entries, 1)
	_, err = os.Stat(localSharedDir(home, "scratchpad"))
	assert.True(t, os.IsNotExist(err), "local shared dir must not be written for nfs")
}

func TestLegacyStage_NFSUnavailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubSharedDirSettings(t, nfsSettings(filepath.Join(t.TempDir(), "not-mounted")))

	_, err := stageTestFile(t)
	require.Error(t, err)
	assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
	_, statErr := os.Stat(localSharedDir(home, "scratchpad"))
	assert.True(t, os.IsNotExist(statErr), "must not fall back to the local shared dir")

	att, ok := telegramAttachmentOf(&TGMessage{Document: &TGDocument{FileID: "f1", FileName: "note.txt"}})
	require.True(t, ok)
	text := sharedDirUnavailableText(att.Name)
	assert.Contains(t, text, "note.txt")
	assert.NotContains(t, text, "not-mounted", "the sender message must not name host paths")
}

func TestResolveSharedDirAttachmentPath_Backends(t *testing.T) {
	newBroker := func(t *testing.T) *TelegramBrokerV2 {
		b := newTestBrokerV2(t, newFakeTGServerV2(t))
		b.projectSlugMap = map[string]string{sharedDirTestProjectID: "my-project"}
		return b
	}
	const attach = "/scion-volumes/scratchpad/out/a.png"

	t.Run("local", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		stubSharedDirSettings(t, &config.VersionedSettings{})
		got, err := newBroker(t).resolveSharedDirAttachmentPath(context.Background(), nil, attach, sharedDirTestProjectID)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(localSharedDir(home, "scratchpad"), "out", "a.png"), got)
	})

	t.Run("nfs", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		mountRoot, nfsDir := mountedNFSRoot(t, "scratchpad")
		stubSharedDirSettings(t, nfsSettings(mountRoot))
		got, err := newBroker(t).resolveSharedDirAttachmentPath(context.Background(), nil, attach, sharedDirTestProjectID)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(nfsDir, "out", "a.png"), got)
	})

	t.Run("nfs unavailable", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		stubSharedDirSettings(t, nfsSettings(filepath.Join(t.TempDir(), "not-mounted")))
		got, err := newBroker(t).resolveSharedDirAttachmentPath(context.Background(), nil, attach, sharedDirTestProjectID)
		require.Error(t, err)
		assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
		assert.Empty(t, got, "an unresolved path is never returned, as the container path or the local dir")
	})
}

// TestPublish_UnresolvedSharedDirAttachment_NeverOpened checks that an
// outbound attachment whose shared dir cannot be resolved is skipped: no
// path is opened on this host, no document is sent, and the message text
// is still delivered.
func TestPublish_UnresolvedSharedDirAttachment_NeverOpened(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubSharedDirSettings(t, nfsSettings(filepath.Join(t.TempDir(), "not-mounted")))

	var opened []string
	orig := openAttachmentFile
	t.Cleanup(func() { openAttachmentFile = orig })
	openAttachmentFile = func(name string) (*os.File, error) {
		opened = append(opened, name)
		return orig(name)
	}

	tgSrv := newFakeTGServerV2(t)
	b := newTestBrokerV2(t, tgSrv)
	b.projectSlugMap = map[string]string{sharedDirTestProjectID: "my-project"}

	msg := messages.NewInstruction("agent:coder", "user:alice", "report attached")
	msg.Attachments = []string{"/scion-volumes/scratchpad/out/report.txt"}
	msg.Metadata = map[string]string{"telegram_chat_id": "-300"}

	err := b.Publish(context.Background(), "scion.project."+sharedDirTestProjectID+".agent.coder.messages", msg)
	require.NoError(t, err)

	assert.Empty(t, opened, "no attachment path may be opened when the shared dir is unresolved")
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1, "the message text is delivered without the attachment")
	assert.Contains(t, sent[0].Text, "report attached")
}

// TestPublish_ResolvedSharedDirAttachment_Opened is the control for the
// test above: with the shared dir mounted, the resolved host path is the
// one opened.
func TestPublish_ResolvedSharedDirAttachment_Opened(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mountRoot, nfsDir := mountedNFSRoot(t, "scratchpad")
	stubSharedDirSettings(t, nfsSettings(mountRoot))

	var opened []string
	orig := openAttachmentFile
	t.Cleanup(func() { openAttachmentFile = orig })
	openAttachmentFile = func(name string) (*os.File, error) {
		opened = append(opened, name)
		return orig(name)
	}

	tgSrv := newFakeTGServerV2(t)
	b := newTestBrokerV2(t, tgSrv)
	b.projectSlugMap = map[string]string{sharedDirTestProjectID: "my-project"}

	msg := messages.NewInstruction("agent:coder", "user:alice", "report attached")
	msg.Attachments = []string{"/scion-volumes/scratchpad/out/report.txt"}
	msg.Metadata = map[string]string{"telegram_chat_id": "-300"}

	// The file does not exist, so the send fails after the open; only the
	// opened path matters here.
	_ = b.Publish(context.Background(), "scion.project."+sharedDirTestProjectID+".agent.coder.messages", msg)
	assert.Equal(t, []string{filepath.Join(nfsDir, "out", "report.txt")}, opened)
}

// TestPublish_DisableOutboundAttachments: with disable_outbound_attachments set, even with the shared dir mounted
// and the path resolvable, no file is opened and no document is sent; the message text is delivered.
func TestPublish_DisableOutboundAttachments(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mountRoot, nfsDir := mountedNFSRoot(t, "scratchpad")
	stubSharedDirSettings(t, nfsSettings(mountRoot))
	require.NoError(t, os.MkdirAll(filepath.Join(nfsDir, "out"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nfsDir, "out", "report.txt"), []byte("secret"), 0o644))

	var opened []string
	orig := openAttachmentFile
	t.Cleanup(func() { openAttachmentFile = orig })
	openAttachmentFile = func(name string) (*os.File, error) {
		opened = append(opened, name)
		return orig(name)
	}

	tgSrv := newFakeTGServerV2(t)
	b := newTestBrokerV2WithConfig(t, tgSrv, map[string]string{configKeyDisableOutboundAttachments: "true"})
	b.projectSlugMap = map[string]string{sharedDirTestProjectID: "my-project"}

	// distinct texts: the broker drops a message equal to the previous one (msgDedupKey)
	for i, m := range []func(*messages.StructuredMessage){
		func(msg *messages.StructuredMessage) {
			msg.Attachments = []string{"/scion-volumes/scratchpad/out/report.txt"}
		},
		func(msg *messages.StructuredMessage) {
			msg.Metadata["telegram_attachment_path"] = "/scion-volumes/scratchpad/out/report.txt"
		},
	} {
		msg := messages.NewInstruction("agent:coder", "user:alice", fmt.Sprintf("report attached %d", i+1))
		msg.Metadata = map[string]string{"telegram_chat_id": "-300"}
		m(msg)
		require.NoError(t, b.Publish(context.Background(), "scion.project."+sharedDirTestProjectID+".agent.coder.messages", msg))
	}
	assert.Empty(t, opened, "no attachment file may be opened")
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 2, "the message texts are delivered without the attachment")
	for _, s := range sent {
		assert.Contains(t, s.Text, "report attached")
	}
}

// newTestBrokerV2WithConfig is newTestBrokerV2 with extra config keys, set
// through Configure.
func newTestBrokerV2WithConfig(t *testing.T, tgSrv *fakeTGServerV2, extra map[string]string) *TelegramBrokerV2 {
	t.Helper()
	b := NewV2(slog.Default())
	t.Cleanup(func() { b.Close() })
	require.NoError(t, b.Configure(testV2Config(t, tgSrv, extra)))
	return b
}

func testV2Config(t *testing.T, tgSrv *fakeTGServerV2, extra map[string]string) map[string]string {
	t.Helper()
	cfg := map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"hub_url":      "http://hub.test",
		"broker_id":    "broker-test",
		"db_path":      filepath.Join(t.TempDir(), "test.db"),
	}
	for k, v := range extra {
		cfg[k] = v
	}
	return cfg
}

func TestV2_Configure_DisableOutboundAttachments(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    bool
		wantErr bool
	}{
		{"", false, false},
		{"false", false, false},
		{"true", true, false},
		{" TRUE ", true, false},
		{"1", true, false},
		{"ture", false, true},
		{"yes", false, true},
	} {
		t.Run(fmt.Sprintf("%q", tc.value), func(t *testing.T) {
			tgSrv := newFakeTGServerV2(t)
			b := NewV2(slog.Default())
			t.Cleanup(func() { b.Close() })
			err := b.Configure(testV2Config(t, tgSrv, map[string]string{configKeyDisableOutboundAttachments: tc.value}))
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), configKeyDisableOutboundAttachments)
				return
			}
			require.NoError(t, err)
			b.mu.RLock()
			defer b.mu.RUnlock()
			assert.Equal(t, tc.want, b.disableOutboundAttachments)
		})
	}
}

// A failed reconfigure with an invalid value keeps the running setting.
func TestV2_Configure_InvalidDisableOutboundAttachmentsKeepsSetting(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := newTestBrokerV2WithConfig(t, tgSrv, map[string]string{configKeyDisableOutboundAttachments: "true"})
	require.Error(t, b.Configure(testV2Config(t, tgSrv, map[string]string{configKeyDisableOutboundAttachments: "nope"})))
	b.mu.RLock()
	defer b.mu.RUnlock()
	assert.True(t, b.disableOutboundAttachments)
}

// A message whose only content was a dropped attachment says so.
func TestPublish_DisableOutboundAttachments_AttachmentOnlyMessage(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := newTestBrokerV2WithConfig(t, tgSrv, map[string]string{configKeyDisableOutboundAttachments: "true"})
	var opened []string
	orig := openAttachmentFile
	t.Cleanup(func() { openAttachmentFile = orig })
	openAttachmentFile = func(name string) (*os.File, error) {
		opened = append(opened, name)
		return orig(name)
	}

	msg := messages.NewInstruction("agent:coder", "user:alice", "")
	msg.Metadata = map[string]string{"telegram_chat_id": "-300"}
	msg.Attachments = []string{"/workspace/report.txt"}
	require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", msg))

	assert.Empty(t, opened)
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, outboundAttachmentOmitted)
	assert.Empty(t, msg.Msg, "the caller's message is not changed")
}

// Publish reads disable_outbound_attachments while Configure changes it;
// run with -race.
func TestV2_PublishDuringConfigure_DisableOutboundAttachments(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := newTestBrokerV2WithConfig(t, tgSrv, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5; i++ {
			_ = b.Configure(testV2Config(t, tgSrv, map[string]string{configKeyDisableOutboundAttachments: fmt.Sprint(i%2 == 0)}))
		}
	}()
	for i := 0; i < 20; i++ {
		msg := messages.NewInstruction("agent:coder", "user:alice", fmt.Sprintf("report %d", i))
		msg.Metadata = map[string]string{"telegram_chat_id": "-300"}
		msg.Attachments = []string{"/workspace/missing.txt"}
		_ = b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", msg)
	}
	<-done
}

// TestHandleGroupMessage_AttachmentErrorTextHasNoDetails checks that a
// failed inbound attachment tells the sender only fixed text: no path and
// none of the underlying error.
func TestHandleGroupMessage_AttachmentErrorTextHasNoDetails(t *testing.T) {
	b, tgSrv, hub := newRoutingTestBroker(t)
	hub.agents["proj-1"] = []AgentInfo{{Slug: "coder"}}
	linkTestUser(t, b.store, 456, "alice@example.com")
	serveAttachmentCheck(t, b, attachmentCheckAnswer{Authorized: true, Uploads: attachmentUploadsLegacy})

	// A scratchpad below a regular file cannot be created; the resulting
	// error names that path.
	blocker := filepath.Join(t.TempDir(), "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))
	t.Setenv("HOME", filepath.Join(blocker, "home"))
	stubSharedDirSettings(t, &config.VersionedSettings{})

	msg := plainGroupMessage(456, "")
	msg.Document = &TGDocument{FileID: "doc1", FileUniqueID: "u1", FileName: "note.txt", FileSize: 10}
	b.handleGroupMessage(b.gen, msg)

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1, "the sender is told the attachment failed")
	text := sent[0].Text
	assert.Contains(t, text, "note.txt")
	assert.Contains(t, text, "could not be processed")
	assert.NotContains(t, text, "/", "the sender message must not contain a path")
	assert.NotContains(t, text, "blocker")
	assert.NotContains(t, text, "not a directory")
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

func TestResolveSharedDirAttachmentPath_EmptyResolvedPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubSharedDirSettings(t, &config.VersionedSettings{})
	stubEmptyResolvedPath(t)

	b := newTestBrokerV2(t, newFakeTGServerV2(t))
	b.projectSlugMap = map[string]string{sharedDirTestProjectID: "my-project"}

	for _, attach := range []string{
		"/scion-volumes/scratchpad/out/a.png",
		"/scion-volumes/scratchpad",
	} {
		t.Run(attach, func(t *testing.T) {
			got, err := b.resolveSharedDirAttachmentPath(context.Background(), nil, attach, sharedDirTestProjectID)
			require.Error(t, err)
			assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
			assert.Empty(t, got)
		})
	}
}

func TestLegacyStage_EmptyResolvedPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubSharedDirSettings(t, &config.VersionedSettings{})
	stubEmptyResolvedPath(t)
	cwd := t.TempDir()
	t.Chdir(cwd)

	_, err := stageTestFile(t)
	require.Error(t, err)
	assert.True(t, isSharedDirStorageUnavailable(err), "err = %v", err)
	assertDirEmpty(t, cwd)
	_, statErr := os.Stat(localSharedDir(home, "scratchpad"))
	assert.True(t, os.IsNotExist(statErr), "must not fall back to the local shared dir")
}
