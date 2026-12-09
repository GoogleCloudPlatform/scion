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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// Tests for the welcome project (ptone/scion#7534). Every network seam is
// faked: ref resolution (resolveRef) and archive download (fetcher). No test
// reaches the network.

const (
	welcomePreviewPath = "/api/v1/system/welcome/preview"
	welcomeInstallPath = "/api/v1/system/welcome/install"
	welcomeSkipPath    = "/api/v1/system/welcome/skip"

	wpTeamSHA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wpSkillsSHA   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	wpPlaywright  = "cccccccccccccccccccccccccccccccccccccccc"
	wpTeamSkillAt = "dddddddddddddddddddddddddddddddddddddddd"
)

// wpEntry is one tar entry of a fixture archive. Name is relative to the
// archive's top-level directory unless raw is set.
type wpEntry struct {
	name     string
	body     string
	typeflag byte
	linkname string
	raw      bool
	size     int64 // when set, overrides len(body) in the header
	mode     int64 // when set, overrides default 0o644 mode in the header
}

// wpArchive builds a GitHub-style archive: a pax global header carrying
// comment (omitted when comment is ""), then the entries under top/.
func wpArchive(t *testing.T, comment, top string, entries []wpEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if comment != "" {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Typeflag:   tar.TypeXGlobalHeader,
			Name:       "pax_global_header",
			PAXRecords: map[string]string{"comment": comment},
		}))
	}
	require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: top + "/", Mode: 0o755}))
	for _, e := range entries {
		name := e.name
		if !e.raw {
			name = top + "/" + e.name
		}
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{Typeflag: tf, Name: name, Mode: mode, Linkname: e.linkname, Format: tar.FormatPAX}
		if tf == tar.TypeReg {
			hdr.Size = int64(len(e.body))
			if e.size > 0 {
				hdr.Size = e.size
			}
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if tf == tar.TypeReg && e.body != "" {
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

// fakeWelcomeFetcher serves fixture archives by URL and records requests.
type fakeWelcomeFetcher struct {
	mu     sync.Mutex
	bodies map[string][]byte
	calls  []string
}

func (f *fakeWelcomeFetcher) FetchBytes(_ context.Context, rawURL string) (*remotefetch.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, rawURL)
	b, ok := f.bodies[rawURL]
	if !ok {
		return nil, &remotefetch.Error{Reason: remotefetch.ReasonStatus, Detail: "not found"}
	}
	return &remotefetch.Result{Body: b}, nil
}

func (f *fakeWelcomeFetcher) fetched(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func wpArchiveURL(t *testing.T, owner, repo, sha string) string {
	t.Helper()
	u, err := config.GitHubArchiveURLBySHA(owner, repo, sha)
	require.NoError(t, err)
	return u
}

// welcomeFixture is a workstation hub with the welcome experiment on and
// faked network seams serving a default agent-team source.
type welcomeFixture struct {
	t        *testing.T
	srv      *Server
	store    store.Store
	home     string
	fetch    *fakeWelcomeFetcher
	refs     map[string]string // "owner/repo@ref" -> sha
	refMu    sync.Mutex
	refCalls []string
	creds    bool
	now      time.Time
}

// wpTeamEntries is the default agent-team repository content.
func wpTeamEntries() []wpEntry {
	return []wpEntry{
		{name: ".antigravitycli/config.json", body: "{}"},
		{name: "README.md", body: "agent team"},
		{name: "templates/README.md", body: "templates index"},
		{name: "templates/coordinator/scion-agent.yaml", body: "default_harness_config: claude\n" +
			"skills:\n" +
			"  - uri: gh://addyosmani/agent-skills/planning@v1\n" +
			"  - uri: gh://microsoft/playwright-cli/playwright-cli\n"},
		{name: "templates/coordinator/agents.md", body: "Coordinate the team.\n"},
		{name: "templates/developer/scion-agent.yaml", body: "default_harness_config: claude\n" +
			"skills:\n" +
			"  - uri: gh://scion-frontiers/agent-team/tdd@" + wpTeamSkillAt + "\n"},
		{name: "templates/developer/skills/local/SKILL.md", body: "local skill\n"},
	}
}

// newWelcomeFixture builds the workstation server and the fakes. Each hook
// runs right after the server is built and its startup sweep has ended,
// before any audited setup, which is where installStoreFault must run.
func newWelcomeFixture(t *testing.T, hooks ...func(*Server)) *welcomeFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, s := testWorkstationServer(t)
	if len(hooks) > 0 {
		waitUserScopedDataSweep(t, srv)
		for _, h := range hooks {
			h(srv)
		}
	}
	srv.SetStorage(newMockStorage("test-bucket"))
	welcomeSetExperiment(t, srv, true)

	f := &welcomeFixture{
		t: t, srv: srv, store: s, home: home,
		fetch: &fakeWelcomeFetcher{bodies: map[string][]byte{}},
		refs: map[string]string{
			"scion-frontiers/agent-team@":    wpTeamSHA,
			"addyosmani/agent-skills@v1":     wpSkillsSHA,
			"microsoft/playwright-cli@":      wpPlaywright,
			"scion-frontiers/agent-team@dev": wpTeamSHA,
		},
		now: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC),
	}
	srv.welcome.fetcher = f.fetch
	srv.welcome.resolveRef = func(_ context.Context, owner, repo, ref string) (string, error) {
		f.refMu.Lock()
		defer f.refMu.Unlock()
		key := owner + "/" + repo + "@" + ref
		f.refCalls = append(f.refCalls, key)
		sha, ok := f.refs[key]
		if !ok {
			return "", config.ErrGitRefUnresolvable
		}
		return sha, nil
	}
	srv.welcome.now = func() time.Time { return f.now }
	srv.welcome.credentials = func(context.Context, *store.Project, string) (bool, error) { return f.creds, nil }

	f.setTeam(wpTeamEntries())
	f.fetch.bodies[wpArchiveURL(t, "addyosmani", "agent-skills", wpSkillsSHA)] = wpArchive(t, wpSkillsSHA, "agent-skills-"+wpSkillsSHA, []wpEntry{
		{name: "skills/planning/SKILL.md", body: "plan well\n"},
		{name: "skills/planning/ref/notes.md", body: "notes\n"},
		{name: "skills/other/SKILL.md", body: "not taken\n"},
	})
	f.fetch.bodies[wpArchiveURL(t, "microsoft", "playwright-cli", wpPlaywright)] = wpArchive(t, wpPlaywright, "playwright-cli-"+wpPlaywright, []wpEntry{
		{name: "skills/playwright-cli/SKILL.md", body: "browse\n"},
	})
	f.fetch.bodies[wpArchiveURL(t, "scion-frontiers", "agent-team", wpTeamSkillAt)] = wpArchive(t, wpTeamSkillAt, "agent-team-"+wpTeamSkillAt, []wpEntry{
		{name: "skills/tdd/SKILL.md", body: "red green\n"},
	})
	return f
}

// setTeam replaces the agent-team archive served at wpTeamSHA.
func (f *welcomeFixture) setTeam(entries []wpEntry) {
	f.fetch.bodies[wpArchiveURL(f.t, "scion-frontiers", "agent-team", wpTeamSHA)] =
		wpArchive(f.t, wpTeamSHA, "agent-team-"+wpTeamSHA, entries)
}

// withEmbeddedBroker registers an online auto-provide broker as the embedded
// broker, so the welcome project gets a provider at create.
func (f *welcomeFixture) withEmbeddedBroker() {
	f.t.Helper()
	b := &store.RuntimeBroker{
		ID: tid("welcome-broker"), Name: "welcome-broker", Slug: "welcome-broker",
		Status: store.BrokerStatusOnline, AutoProvide: true, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(f.t, f.store.CreateRuntimeBroker(context.Background(), b))
	f.srv.SetEmbeddedBrokerID(b.ID)
}

func welcomeSetExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.WelcomeProject {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.Equal(t, on, srv.experimentEnabled(experiments.WelcomeProject))
}

func (f *welcomeFixture) post(path string, body interface{}) *httptest.ResponseRecorder {
	f.t.Helper()
	return doWorkstationRequest(f.t, f.srv, http.MethodPost, path, body)
}

func (f *welcomeFixture) preview() welcomePreviewResponse {
	f.t.Helper()
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(f.t, http.StatusOK, rec.Code, rec.Body.String())
	var resp welcomePreviewResponse
	require.NoError(f.t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func (f *welcomeFixture) install(previewID string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.post(welcomeInstallPath, welcomeInstallRequest{PreviewID: previewID})
}

func (f *welcomeFixture) ledger() welcomeLedgerDoc {
	f.t.Helper()
	l, err := f.srv.loadWelcomeLedger(context.Background())
	require.NoError(f.t, err)
	return l.doc
}

func (f *welcomeFixture) requireNoProject(projectID string) {
	f.t.Helper()
	if projectID != "" {
		_, err := f.store.GetProject(context.Background(), projectID)
		require.ErrorIs(f.t, err, store.ErrNotFound, "the welcome project must not exist")
	}
	res, err := f.store.ListProjects(context.Background(), store.ProjectFilter{}, store.ListOptions{Limit: 1000})
	require.NoError(f.t, err)
	for _, p := range res.Items {
		assert.NotEqual(f.t, welcomeProjectName, p.Name, "no project named welcome may exist")
	}
}

// stagingDirs lists the staging dirs currently on disk.
func (f *welcomeFixture) stagingDirs() []string {
	f.t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.home, ".scion", welcomeStagingDirName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(f.t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func decodeWelcomeState(t *testing.T, rec *httptest.ResponseRecorder) welcomeStateResponse {
	t.Helper()
	var resp welcomeStateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
	return resp
}

// wpLogBuffer is a goroutine-safe log sink.
type wpLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *wpLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *wpLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// wpCaptureLog routes slog.Default to a buffer for the test.
func wpCaptureLog(t *testing.T) *wpLogBuffer {
	t.Helper()
	buf := &wpLogBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// --- 1, 4 (templates/ only): shas recorded, no gh:// left -------------------

func TestWelcome_InstallPinsShasVendorsSkillsAndTakesTemplatesOnly(t *testing.T) {
	f := newWelcomeFixture(t)
	staged := map[string]map[string]string{} // template -> rel -> content
	f.srv.welcome.importHook = func(name, dir string) error {
		files := map[string]string{}
		require.NoError(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			require.NoError(t, err)
			if d.Type().IsRegular() {
				b, rerr := os.ReadFile(p)
				require.NoError(t, rerr)
				rel, _ := filepath.Rel(dir, p)
				files[filepath.ToSlash(rel)] = string(b)
			}
			return nil
		}))
		staged[name] = files
		return nil
	}

	pv := f.preview()
	assert.Equal(t, "scion-frontiers/agent-team", pv.Source.Repo)
	assert.Equal(t, "templates", pv.Source.Path)
	assert.Equal(t, wpTeamSHA, pv.Source.SHA)
	assert.Equal(t, []string{"coordinator", "developer"}, pv.Manifest.Templates)
	assert.ElementsMatch(t, []welcomeSkillPin{
		{Repo: "addyosmani/agent-skills", Ref: "v1", SHA: wpSkillsSHA},
		{Repo: "microsoft/playwright-cli", Ref: "", SHA: wpPlaywright},
		{Repo: "scion-frontiers/agent-team", Ref: wpTeamSkillAt, SHA: wpTeamSkillAt},
	}, pv.Manifest.Skills)
	assert.NotEmpty(t, pv.PreviewID)
	assert.Len(t, pv.PreviewID, 64, "256-bit preview id")
	assert.Equal(t, welcomeStatePreviewed, f.ledger().State)

	// Refs: HEAD for the source and for a skill with no ref, the skill's own
	// ref otherwise; a full sha is used as is with no resolution.
	assert.ElementsMatch(t, []string{
		"scion-frontiers/agent-team@", "addyosmani/agent-skills@v1", "microsoft/playwright-cli@",
	}, f.refCalls)
	assert.False(t, f.fetch.fetched("api.github.com"), "no GitHub API call")

	rec := f.install(pv.PreviewID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	st := decodeWelcomeState(t, rec)
	// No broker on this hub: the project is installed, no agent is created.
	assert.Equal(t, welcomeStatePendingBroker, st.State)
	assert.Empty(t, st.AgentID)

	ctx := context.Background()
	led := f.ledger()
	assert.Equal(t, welcomeStatePendingBroker, led.State)
	require.NotNil(t, led.Manifest)
	assert.Equal(t, wpTeamSHA, led.Manifest.AgentTeamSHA)
	assert.Equal(t, pv.Manifest, *led.Manifest)
	assert.Equal(t, st.ProjectID, led.ProjectID)

	project, err := f.store.GetProject(ctx, led.ProjectID)
	require.NoError(t, err)
	assert.Equal(t, welcomeProjectName, project.Name)
	assert.Equal(t, []api.SharedDir{{Name: "scratchpad"}}, project.SharedDirs)
	var annotated welcomeManifest
	require.NoError(t, json.Unmarshal([]byte(project.Annotations[welcomeManifestAnnotation]), &annotated))
	assert.Equal(t, *led.Manifest, annotated, "the annotation matches the ledger")

	_, err = f.store.GetAgentBySlug(ctx, project.ID, welcomeCoordinatorAgent)
	assert.ErrorIs(t, err, store.ErrNotFound, "pending_broker creates no agent")

	// Staged trees: templates/ only, skills vendored, no skills[] left.
	require.Len(t, staged, 2)
	coord := staged["coordinator"]
	assert.Equal(t, "plan well\n", coord["skills/planning/SKILL.md"])
	assert.Equal(t, "notes\n", coord["skills/planning/ref/notes.md"])
	assert.Equal(t, "browse\n", coord["skills/playwright-cli/SKILL.md"])
	assert.NotContains(t, coord, "skills/other/SKILL.md")
	dev := staged["developer"]
	assert.Equal(t, "red green\n", dev["skills/tdd/SKILL.md"])
	assert.Equal(t, "local skill\n", dev["skills/local/SKILL.md"])
	for name, files := range staged {
		for rel, content := range files {
			assert.NotContains(t, content, "gh://", "%s/%s", name, rel)
			assert.NotContains(t, rel, ".antigravitycli", name)
		}
		assert.NotContains(t, files["scion-agent.yaml"], "skills:", name)
		assert.Contains(t, files["scion-agent.yaml"], "default_harness_config: claude", name)
	}

	// Stored templates are project-scoped and carry the same files.
	for _, name := range []string{"coordinator", "developer"} {
		tmpl, err := f.store.GetTemplateBySlug(ctx, name, store.TemplateScopeProject, project.ID)
		require.NoError(t, err, name)
		var paths []string
		for _, fl := range tmpl.Files {
			paths = append(paths, fl.Path)
		}
		sort.Strings(paths)
		var want []string
		for rel := range staged[name] {
			want = append(want, rel)
		}
		sort.Strings(want)
		assert.Equal(t, want, paths, name)
	}
	_, err = f.store.GetTemplateBySlug(ctx, "readme", store.TemplateScopeProject, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	ok, err := f.srv.VerifyWelcomeProjectTemplates(ctx)
	require.NoError(t, err)
	assert.True(t, ok, "fresh install matches its manifest")
	assert.Empty(t, f.stagingDirs(), "the staging dir is removed after install")
}

// --- sec 1: drift detection ---------------------------------------------------

func TestWelcome_TemplateChangeAfterInstallIsDrift(t *testing.T) {
	f := newWelcomeFixture(t)
	pv := f.preview()
	require.Equal(t, http.StatusOK, f.install(pv.PreviewID).Code)
	ctx := context.Background()
	led := f.ledger()
	stor := f.srv.GetStorage()

	tmpl, err := f.store.GetTemplateBySlug(ctx, "developer", store.TemplateScopeProject, led.ProjectID)
	require.NoError(t, err)
	require.NotEmpty(t, tmpl.Files)
	require.True(t, isBlobLayout(tmpl))
	original := tmpl.Files[0].Hash

	// setFirstHash points the first manifest entry at hash. The manifest is a
	// content column: UpdateTemplate does not write it, so the change goes
	// through UpdateTemplateContent, and the read-back proves it was stored.
	setFirstHash := func(hash string) *store.Template {
		t.Helper()
		cur, err := f.store.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		expected := store.TemplateContentPrecondition{ContentHash: cur.ContentHash, Layout: cur.Layout}
		cur.Files[0].Hash = hash
		require.NoError(t, f.store.UpdateTemplateContent(ctx, cur, expected))
		after, err := f.store.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		require.Equal(t, hash, after.Files[0].Hash, "the changed manifest entry is stored")
		return after
	}

	// A manifest entry whose blob is missing is a mismatch.
	setFirstHash("sha256:" + strings.Repeat("0", 64))
	ok, err := f.srv.VerifyWelcomeProjectTemplates(ctx)
	require.NoError(t, err)
	assert.False(t, ok, "a manifest entry with no stored blob is a manifest mismatch")

	// Control: the original entry matches again.
	setFirstHash(original)
	ok, err = f.srv.VerifyWelcomeProjectTemplates(ctx)
	require.NoError(t, err)
	require.True(t, ok, "the restored manifest matches the install")

	// A consistent change after install: new bytes stored as their own blob
	// and a manifest entry that names them, so only the install's pinned
	// digest can tell.
	changed := []byte("changed after install\n")
	changedHash := transfer.HashBytes(changed)
	changedHex, isHash := templateBlobHex(changedHash)
	require.True(t, isHash)
	_, err = stor.Upload(ctx, templateBlobPath(tmpl.StoragePath, changedHex), bytes.NewReader(changed), storage.UploadOptions{})
	require.NoError(t, err)
	after := setFirstHash(changedHash)
	data, err := readTemplateObject(ctx, stor, templateObjectPath(after, after.Files[0]), defaultWelcomeLimits.MaxFile)
	require.NoError(t, err)
	require.Equal(t, changed, data, "the manifest entry and the stored bytes agree")
	ok, err = f.srv.VerifyWelcomeProjectTemplates(ctx)
	require.NoError(t, err)
	assert.False(t, ok, "a changed template file is drift from the install's pinned digest")

	require.NoError(t, f.store.DeleteTemplate(ctx, tmpl.ID))
	ok, err = f.srv.VerifyWelcomeProjectTemplates(ctx)
	require.NoError(t, err)
	assert.False(t, ok, "a removed template is a manifest mismatch")
}

// --- 2: allow-list -------------------------------------------------------------

func TestWelcome_SkillRepoOutsideAllowListFailsClosed(t *testing.T) {
	f := newWelcomeFixture(t)
	entries := wpTeamEntries()
	entries[5] = wpEntry{name: "templates/developer/scion-agent.yaml", body: "default_harness_config: claude\nskills:\n  - uri: gh://evil-org/agent-skills/planning@v1\n"}
	f.setTeam(entries)

	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "evil-org/agent-skills is not on the allow-list")
	led := f.ledger()
	assert.Equal(t, welcomeStateFailed, led.State)
	assert.Contains(t, led.Reason, "allow-list")
	f.requireNoProject(led.ProjectID)
	assert.False(t, f.fetch.fetched("evil-org"), "a refused repository is never downloaded")
	assert.Empty(t, f.stagingDirs())

	// Failed is final: no retry, no skip.
	rec = f.post(welcomePreviewPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	rec = f.post(welcomeSkipPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
}

func TestWelcome_SkillRepoIdentityIsCanonical(t *testing.T) {
	f := newWelcomeFixture(t)
	entries := wpTeamEntries()
	// Case variants and a .git suffix name the same allowed repository.
	entries[5] = wpEntry{name: "templates/developer/scion-agent.yaml", body: "default_harness_config: claude\nskills:\n" +
		"  - uri: gh://AddyOsmani/Agent-Skills.git/planning@v1\n"}
	f.setTeam(entries)
	f.refs["addyosmani/agent-skills@v1"] = wpSkillsSHA

	pv := f.preview()
	for _, p := range pv.Manifest.Skills {
		assert.Equal(t, strings.ToLower(p.Repo), p.Repo)
		assert.NotContains(t, p.Repo, ".git")
	}
	assert.Contains(t, pv.Manifest.Skills, welcomeSkillPin{Repo: "addyosmani/agent-skills", Ref: "v1", SHA: wpSkillsSHA})
}

func TestWelcome_SkillURIOnAnotherHostOrWithCredentialIsRefused(t *testing.T) {
	for _, uri := range []string{
		"https://gitlab.com/addyosmani/agent-skills/planning",
		"gh://addyosmani/agent-skills/planning?token=GH_TOKEN",
		"file:///etc/skills/planning",
		// https form: userinfo, a port, plain http, a query (O3).
		"https://user@github.com/addyosmani/agent-skills/tree/v1/skills/planning",
		"https://github.com:443/addyosmani/agent-skills/tree/v1/skills/planning",
		"http://github.com/addyosmani/agent-skills/tree/v1/skills/planning",
		"https://github.com/addyosmani/agent-skills/tree/v1/skills/planning?x=1",
	} {
		t.Run(uri, func(t *testing.T) {
			f := newWelcomeFixture(t)
			entries := wpTeamEntries()
			entries[5] = wpEntry{name: "templates/developer/scion-agent.yaml", body: "default_harness_config: claude\nskills:\n  - uri: " + uri + "\n"}
			f.setTeam(entries)
			rec := f.post(welcomePreviewPath, nil)
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			f.requireNoProject(f.ledger().ProjectID)
		})
	}
}

// --- 3: refs ---------------------------------------------------------------------

func TestWelcome_UnresolvableSkillRefFails(t *testing.T) {
	f := newWelcomeFixture(t)
	entries := wpTeamEntries()
	entries[5] = wpEntry{name: "templates/developer/scion-agent.yaml", body: "default_harness_config: claude\nskills:\n  - uri: gh://addyosmani/agent-skills/planning@missing\n"}
	f.setTeam(entries)

	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "could not resolve skill planning")
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	f.requireNoProject(f.ledger().ProjectID)
}

func TestWelcome_UnresolvableSourceFails(t *testing.T) {
	f := newWelcomeFixture(t)
	delete(f.refs, "scion-frontiers/agent-team@")
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	assert.Empty(t, f.fetch.calls, "nothing is downloaded")
}

// --- 4: pax verification ---------------------------------------------------------

func wpExtract(t *testing.T, body []byte, sha string, lim welcomeLimits, sel func(string) []string) (string, error) {
	t.Helper()
	var roots []string
	if sel == nil {
		roots = []string{"templates"}
	}
	return wpExtractRoots(t, body, sha, lim, sel, roots)
}

// wpExtractRoots is wpExtract with explicit selection roots.
func wpExtractRoots(t *testing.T, body []byte, sha string, lim welcomeLimits, sel func(string) []string, roots []string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	if sel == nil {
		sel = func(rel string) []string {
			if strings.HasPrefix(rel, "templates/") {
				return []string{strings.TrimPrefix(rel, "templates/")}
			}
			return nil
		}
	}
	return dir, extractWelcomeArchive(body, sha, root, sel, roots, &welcomeBudget{lim: lim})
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing may be written")
}

func TestExtractWelcomeArchive_PaxCommitVerifiedBeforeExtraction(t *testing.T) {
	entries := []wpEntry{{name: "templates/a/f.txt", body: "x"}}

	dir, err := wpExtract(t, wpArchive(t, wpTeamSHA, "r-"+wpTeamSHA, entries), wpSkillsSHA, defaultWelcomeLimits, nil)
	require.ErrorIs(t, err, errWelcomePaxMismatch)
	requireEmptyDir(t, dir)

	dir, err = wpExtract(t, wpArchive(t, "", "r-"+wpTeamSHA, entries), wpTeamSHA, defaultWelcomeLimits, nil)
	require.ErrorIs(t, err, errWelcomePaxMissing)
	requireEmptyDir(t, dir)

	dir, err = wpExtract(t, wpArchive(t, wpTeamSHA, "r-"+wpTeamSHA, entries), wpTeamSHA, defaultWelcomeLimits, nil)
	require.NoError(t, err)
	b, err := os.ReadFile(filepath.Join(dir, "a", "f.txt"))
	require.NoError(t, err)
	assert.Equal(t, "x", string(b))
}

func TestWelcome_PaxMismatchFailsWithNoProject(t *testing.T) {
	f := newWelcomeFixture(t)
	logs := wpCaptureLog(t)
	f.fetch.bodies[wpArchiveURL(t, "scion-frontiers", "agent-team", wpTeamSHA)] =
		wpArchive(t, wpSkillsSHA, "agent-team-x", wpTeamEntries())
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "is not commit "+wpTeamSHA)
	f.requireNoProject(f.ledger().ProjectID)
	assert.Empty(t, f.stagingDirs())
	assertNoLocalPathOrMember(t, f, rec.Body.String()+logs.String())
}

// --- 5: refusal set and caps -----------------------------------------------------

func TestExtractWelcomeArchive_RefusalSet(t *testing.T) {
	top := "r-" + wpTeamSHA
	cases := map[string]wpEntry{
		"symlink":         {name: "templates/a/link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
		"hardlink":        {name: "templates/a/hard", typeflag: tar.TypeLink, linkname: top + "/README.md"},
		"char device":     {name: "templates/a/dev", typeflag: tar.TypeChar},
		"fifo":            {name: "templates/a/fifo", typeflag: tar.TypeFifo},
		"symlinked dir":   {name: "templates/a", typeflag: tar.TypeSymlink, linkname: "/tmp"},
		"absolute name":   {name: "/etc/templates/a/x", body: "x", raw: true},
		"dot-dot name":    {name: top + "/templates/../../escape", body: "x", raw: true},
		"second top":      {name: "other/templates/a/x", body: "x", raw: true},
		"dot-dot in path": {name: "templates/a/../../../x", body: "x"},
	}
	for name, e := range cases {
		t.Run(name, func(t *testing.T) {
			body := wpArchive(t, wpTeamSHA, top, []wpEntry{{name: "README.md", body: "r"}, e, {name: "templates/b/ok.txt", body: "ok"}})
			_, err := wpExtract(t, body, wpTeamSHA, defaultWelcomeLimits, nil)
			require.ErrorIs(t, err, errWelcomeRefused)
		})
	}

	// A link outside the selected tree is not taken and does not fail.
	body := wpArchive(t, wpTeamSHA, top, []wpEntry{
		{name: "CLAUDE.md", typeflag: tar.TypeSymlink, linkname: "AGENTS.md"},
		{name: "templates/b/ok.txt", body: "ok"},
	})
	_, err := wpExtract(t, body, wpTeamSHA, defaultWelcomeLimits, nil)
	require.NoError(t, err)
}

// A link standing in for a selection root (templates/, a skill's source dir)
// or for any directory on the way to one is refused, not skipped (sec S1);
// the same names as real directories pass.
func TestExtractWelcomeArchive_LinkAtOrAboveASelectionRootIsRefused(t *testing.T) {
	top := "r-" + wpSkillsSHA
	skillSel := func(rel string) []string {
		if rest, ok := strings.CutPrefix(rel, "skills/planning/"); ok && rest != "" {
			return []string{"dev/skills/planning/" + rest}
		}
		return nil
	}
	skillRoots := []string{"skills/planning"}
	file := wpEntry{name: "skills/planning/SKILL.md", body: "plan\n"}

	for name, e := range map[string]wpEntry{
		"link at the skill source dir":  {name: "skills/planning", typeflag: tar.TypeSymlink, linkname: "/tmp"},
		"link at its parent":            {name: "skills", typeflag: tar.TypeSymlink, linkname: "/tmp"},
		"fifo at its parent":            {name: "skills", typeflag: tar.TypeFifo},
		"hardlink at the skill src dir": {name: "skills/planning", typeflag: tar.TypeLink, linkname: top + "/README.md"},
	} {
		t.Run(name, func(t *testing.T) {
			body := wpArchive(t, wpSkillsSHA, top, []wpEntry{e, file})
			dir, err := wpExtractRoots(t, body, wpSkillsSHA, defaultWelcomeLimits, skillSel, skillRoots)
			require.ErrorIs(t, err, errWelcomeRefused)
			requireEmptyDir(t, dir)
		})
	}
	t.Run("regular dirs at the same names pass", func(t *testing.T) {
		body := wpArchive(t, wpSkillsSHA, top, []wpEntry{
			{name: "skills/", typeflag: tar.TypeDir}, {name: "skills/planning/", typeflag: tar.TypeDir}, file,
			{name: "other-link", typeflag: tar.TypeSymlink, linkname: "README.md"},
		})
		dir, err := wpExtractRoots(t, body, wpSkillsSHA, defaultWelcomeLimits, skillSel, skillRoots)
		require.NoError(t, err)
		b, err := os.ReadFile(filepath.Join(dir, "dev", "skills", "planning", "SKILL.md"))
		require.NoError(t, err)
		assert.Equal(t, "plan\n", string(b))
	})

	tt := "r-" + wpTeamSHA
	t.Run("link at templates/", func(t *testing.T) {
		body := wpArchive(t, wpTeamSHA, tt, []wpEntry{{name: "templates", typeflag: tar.TypeSymlink, linkname: "/tmp"}, {name: "templates/a/f.txt", body: "x"}})
		dir, err := wpExtract(t, body, wpTeamSHA, defaultWelcomeLimits, nil)
		require.ErrorIs(t, err, errWelcomeRefused)
		requireEmptyDir(t, dir)
	})
	t.Run("templates/ as a regular dir passes", func(t *testing.T) {
		body := wpArchive(t, wpTeamSHA, tt, []wpEntry{{name: "templates/", typeflag: tar.TypeDir}, {name: "templates/a/f.txt", body: "x"}})
		_, err := wpExtract(t, body, wpTeamSHA, defaultWelcomeLimits, nil)
		require.NoError(t, err)
	})
}

// The same refusal through the whole stage: a link at templates/ in the
// agent-team archive, and a link at a skill source dir's parent in a skill
// archive, each fail the preview by name with no project.
func TestWelcome_LinkAtTemplatesOrSkillParentFailsTheStage(t *testing.T) {
	t.Run("templates", func(t *testing.T) {
		f := newWelcomeFixture(t)
		f.setTeam(append([]wpEntry{{name: "templates", typeflag: tar.TypeSymlink, linkname: "elsewhere"}}, wpTeamEntries()...))
		rec := f.post(welcomePreviewPath, nil)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "the archive of scion-frontiers/agent-team at "+wpTeamSHA+" was refused")
		assert.Equal(t, welcomeStateFailed, f.ledger().State)
		assert.Empty(t, f.stagingDirs())
	})
	t.Run("skill source parent", func(t *testing.T) {
		f := newWelcomeFixture(t)
		f.fetch.bodies[wpArchiveURL(t, "addyosmani", "agent-skills", wpSkillsSHA)] = wpArchive(t, wpSkillsSHA, "agent-skills-"+wpSkillsSHA, []wpEntry{
			{name: "skills", typeflag: tar.TypeSymlink, linkname: "elsewhere"},
			{name: "skills/planning/SKILL.md", body: "plan well\n"},
		})
		rec := f.post(welcomePreviewPath, nil)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "the archive of addyosmani/agent-skills at "+wpSkillsSHA+" was refused")
		assert.Equal(t, welcomeStateFailed, f.ledger().State)
		assert.Empty(t, f.stagingDirs())
	})
	t.Run("regular dirs control", func(t *testing.T) {
		f := newWelcomeFixture(t)
		f.setTeam(append([]wpEntry{{name: "templates/", typeflag: tar.TypeDir}}, wpTeamEntries()...))
		f.fetch.bodies[wpArchiveURL(t, "addyosmani", "agent-skills", wpSkillsSHA)] = wpArchive(t, wpSkillsSHA, "agent-skills-"+wpSkillsSHA, []wpEntry{
			{name: "skills/", typeflag: tar.TypeDir},
			{name: "skills/planning/", typeflag: tar.TypeDir},
			{name: "skills/planning/SKILL.md", body: "plan well\n"},
		})
		rec := f.post(welcomePreviewPath, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

// F-3: a template whose agent config sets auth_selectedType outside the
// agent schema's enum (the no-auth sentinel "none", or any other value) fails
// the stage by name, with no project; a listed auth type passes.
func TestWelcome_TemplateWithDisallowedAuthTypeFailsByName(t *testing.T) {
	// The allowed set is a copy of the agent schema's auth_selectedType enum;
	// a value added to the schema must be added here too.
	raw, err := os.ReadFile(filepath.Join("..", "config", "schemas", "agent-v1.schema.json"))
	require.NoError(t, err)
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	enum := schema.Properties["auth_selectedType"].Enum
	require.NotEmpty(t, enum, "the schema lists auth_selectedType values")
	assert.ElementsMatch(t, enum, slices.Collect(maps.Keys(welcomeAllowedAuthTypes)), "welcomeAllowedAuthTypes matches the schema enum")

	yamlAuth := func(line string) wpEntry {
		return wpEntry{name: "templates/developer/scion-agent.yaml", body: "default_harness_config: claude\n" +
			line + "\n" +
			"skills:\n" +
			"  - uri: gh://scion-frontiers/agent-team/tdd@" + wpTeamSkillAt + "\n"}
	}
	// jsonAuth writes the config as JSON with the given auth members, in order.
	jsonAuth := func(members string) wpEntry {
		return wpEntry{name: "templates/developer/scion-agent.json", body: `{"default_harness_config": "claude", ` + members +
			`, "skills": [{"uri": "gh://scion-frontiers/agent-team/tdd@` + wpTeamSkillAt + `"}]}`}
	}
	// The broker's decoder maps hyphenated YAML keys and case variants of JSON
	// keys to AuthSelectedType too, so those spellings are judged as well.
	// "json variant then exact" passes the first check (the decoder takes the
	// last matching key, api-key) and is refused only by the re-check after the
	// skills rewrite, which re-marshals with sorted keys so the variant is last.
	for name, tc := range map[string]struct {
		config wpEntry
		ok     bool
	}{
		"none":                    {config: yamlAuth("auth_selectedType: none")},
		"other invalid":           {config: yamlAuth("auth_selectedType: magic")},
		"control":                 {config: yamlAuth("auth_selectedType: api-key"), ok: true},
		"yaml hyphenated key":     {config: yamlAuth("auth-selectedType: none")},
		"json case-variant key":   {config: jsonAuth(`"AUTH_SELECTEDTYPE": "none"`)},
		"json exact then variant": {config: jsonAuth(`"auth_selectedType": "api-key", "AUTH_SELECTEDTYPE": "none"`)},
		"json variant then exact": {config: jsonAuth(`"auth_selectedtype": "none", "auth_selectedType": "api-key"`)},
		"json control":            {config: jsonAuth(`"auth_selectedType": "api-key"`), ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWelcomeFixture(t)
			entries := wpTeamEntries()
			entries[5] = tc.config
			f.setTeam(entries)
			rec := f.post(welcomePreviewPath, nil)
			if tc.ok {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				return
			}
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "template developer sets an auth type that is not allowed")
			assert.Equal(t, welcomeStateFailed, f.ledger().State)
			assert.Empty(t, f.stagingDirs())
			f.requireNoProject(f.ledger().ProjectID)
		})
	}
}

func TestWelcome_FullSchemaValidationBehindExperiment(t *testing.T) {
	invalidEntry := wpEntry{
		name: "templates/developer/scion-agent.yaml",
		body: "default_harness_config: claude\nmax_duration: \"2 hours\"\nskills:\n  - uri: gh://scion-frontiers/agent-team/tdd@" + wpTeamSkillAt + "\n",
	}

	t.Run("flag_on_refuses_at_preview_naming_field", func(t *testing.T) {
		f := newWelcomeFixture(t)
		setTemplateValidationExperiment(t, f.srv, true)
		entries := wpTeamEntries()
		entries[5] = invalidEntry
		f.setTeam(entries)

		rec := f.post(welcomePreviewPath, nil)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "max_duration")
		assert.Equal(t, welcomeStateFailed, f.ledger().State)
	})

	t.Run("flag_off_accepts_non_auth_finding_with_warning", func(t *testing.T) {
		f := newWelcomeFixture(t)
		setTemplateValidationExperiment(t, f.srv, false)
		logs := captureSlogDefault(t)
		entries := wpTeamEntries()
		entries[5] = invalidEntry
		f.setTeam(entries)

		rec := f.post(welcomePreviewPath, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, logs.String(), "template agent config failed schema validation")
	})
}

func TestExtractWelcomeArchive_CapsCountedWhileStreaming(t *testing.T) {
	top := "r-" + wpTeamSHA
	small := welcomeLimits{MaxDownload: 1 << 20, MaxUnpacked: 1 << 20, MaxTotal: 10, MaxFiles: 2, MaxFile: 6}

	t.Run("per-file", func(t *testing.T) {
		body := wpArchive(t, wpTeamSHA, top, []wpEntry{{name: "templates/a/big", body: "1234567"}})
		_, err := wpExtract(t, body, wpTeamSHA, small, nil)
		require.ErrorIs(t, err, errWelcomeTooLarge)
	})
	t.Run("file count", func(t *testing.T) {
		body := wpArchive(t, wpTeamSHA, top, []wpEntry{
			{name: "templates/a/1", body: "1"}, {name: "templates/a/2", body: "2"}, {name: "templates/a/3", body: "3"},
		})
		dir, err := wpExtract(t, body, wpTeamSHA, small, nil)
		require.ErrorIs(t, err, errWelcomeTooLarge)
		_, statErr := os.Stat(filepath.Join(dir, "a", "3"))
		assert.ErrorIs(t, statErr, os.ErrNotExist, "the cap stops extraction at the breaching entry")
	})
	t.Run("total", func(t *testing.T) {
		body := wpArchive(t, wpTeamSHA, top, []wpEntry{{name: "templates/a/1", body: "123456"}, {name: "templates/a/2", body: "123456"}})
		_, err := wpExtract(t, body, wpTeamSHA, small, nil)
		require.ErrorIs(t, err, errWelcomeTooLarge)
	})
	t.Run("decompressed stream", func(t *testing.T) {
		lim := small
		lim.MaxUnpacked = 4096
		lim.MaxFile, lim.MaxTotal = 1<<20, 1<<20
		body := wpArchive(t, wpTeamSHA, top, []wpEntry{{name: "outside/zeros", body: strings.Repeat("0", 64<<10)}})
		_, err := wpExtract(t, body, wpTeamSHA, lim, nil)
		require.ErrorIs(t, err, errWelcomeTooLarge, "entries outside the selection still count against the stream cap")
	})
	t.Run("cumulative budget across archives", func(t *testing.T) {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { _ = root.Close() }()

		budget := &welcomeBudget{lim: small} // MaxFiles: 2, MaxTotal: 10
		sel := func(rel string) []string {
			if rest, ok := strings.CutPrefix(rel, "templates/"); ok && rest != "" {
				return []string{rest}
			}
			return nil
		}
		first := wpArchive(t, wpTeamSHA, top, []wpEntry{
			{name: "templates/a/1", body: "12345"},
		})
		require.NoError(t, extractWelcomeArchive(first, wpTeamSHA, root, sel, []string{"templates"}, budget))
		assert.Equal(t, 1, budget.files)
		assert.Equal(t, int64(5), budget.total)

		// Second archive pushes cumulative total over MaxTotal (5 + 6 > 10).
		second := wpArchive(t, wpTeamSHA, top, []wpEntry{
			{name: "templates/a/2", body: "123456"},
		})
		err = extractWelcomeArchive(second, wpTeamSHA, root, sel, []string{"templates"}, budget)
		require.ErrorIs(t, err, errWelcomeTooLarge)
		_, statErr := os.Stat(filepath.Join(dir, "a", "2"))
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})
}

func TestExtractWelcomeArchive_RepresentativeTreeModesAndMultiDest(t *testing.T) {
	top := "r-" + wpTeamSHA
	body := wpArchive(t, wpTeamSHA, top, []wpEntry{
		{name: "README.md", body: "ignored\n"},
		{name: "CLAUDE.md", typeflag: tar.TypeSymlink, linkname: "AGENTS.md"},
		{name: "docs/dev", typeflag: tar.TypeFifo},
		{name: "templates/", typeflag: tar.TypeDir},
		{name: "templates/empty-dir/", typeflag: tar.TypeDir},
		{name: "templates/shared/SKILL.md", body: "skill\n", mode: 0o600},
		{name: "templates/shared/bin/run.sh", body: "#!/bin/sh\n", mode: 0o750},
	})
	sel := func(rel string) []string {
		if rest, ok := strings.CutPrefix(rel, "templates/shared/"); ok && rest != "" {
			return []string{"coord/skills/shared/" + rest, "dev/skills/shared/" + rest}
		}
		return nil
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	budget := &welcomeBudget{lim: defaultWelcomeLimits}
	require.NoError(t, extractWelcomeArchive(body, wpTeamSHA, root, sel, []string{"templates/shared"}, budget))

	assert.Equal(t, 4, budget.files)
	assert.Equal(t, int64(2*(len("skill\n")+len("#!/bin/sh\n"))), budget.total)
	assert.Equal(t, 2, budget.skipped)

	_, err = os.Lstat(filepath.Join(dir, "empty-dir"))
	assert.ErrorIs(t, err, os.ErrNotExist, "standalone empty dirs are not created")

	for _, tpl := range []string{"coord", "dev"} {
		skillPath := filepath.Join(dir, tpl, "skills", "shared", "SKILL.md")
		b, err := os.ReadFile(skillPath)
		require.NoError(t, err)
		assert.Equal(t, "skill\n", string(b))
		fi, err := os.Stat(skillPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), fi.Mode().Perm())

		runPath := filepath.Join(dir, tpl, "skills", "shared", "bin", "run.sh")
		b, err = os.ReadFile(runPath)
		require.NoError(t, err)
		assert.Equal(t, "#!/bin/sh\n", string(b))
		fi, err = os.Stat(runPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), fi.Mode().Perm())

		dirInfo, err := os.Stat(filepath.Join(dir, tpl, "skills", "shared", "bin"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	}
}

func TestWelcome_DownloadCapFailsClosed(t *testing.T) {
	f := newWelcomeFixture(t)
	f.srv.welcome.limits = defaultWelcomeLimits
	f.srv.welcome.limits.MaxDownload = 64
	f.srv.welcome.limitsSet = true
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "exceeds the download limit")
	f.requireNoProject(f.ledger().ProjectID)
}

func TestWelcome_ExtractRefusalFailsWithNoProject(t *testing.T) {
	f := newWelcomeFixture(t)
	logs := wpCaptureLog(t)
	entries := append(wpTeamEntries(), wpEntry{name: "templates/coordinator/escape", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"})
	f.setTeam(entries)
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	f.requireNoProject(f.ledger().ProjectID)
	assert.Empty(t, f.stagingDirs(), "the staging dir is removed after a failure")
	assertNoLocalPathOrMember(t, f, rec.Body.String()+logs.String())
}

// --- 6: staged change after preview -------------------------------------------

func TestWelcome_StagedChangeAfterPreviewFailsInstall(t *testing.T) {
	f := newWelcomeFixture(t)
	pv := f.preview()
	var dir string
	for _, p := range f.srv.welcome.previews {
		dir = p.staged.dir
	}
	require.NotEmpty(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "coordinator", "agents.md"), []byte("tampered\n"), 0o600))

	rec := f.install(pv.PreviewID)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "changed after the preview")
	led := f.ledger()
	assert.Equal(t, welcomeStateFailed, led.State)
	f.requireNoProject(led.ProjectID)
	_, err := os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist, "the staging dir is removed")
}

// --- add 3: failure after project create rolls back ---------------------------

func TestWelcome_ImportFailureRollsBackProject(t *testing.T) {
	f := newWelcomeFixture(t)
	f.srv.welcome.importHook = func(name, _ string) error {
		if name == "developer" {
			return errors.New("injected import failure")
		}
		return nil
	}
	pv := f.preview()
	led := f.ledger()
	rec := f.install(pv.PreviewID)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "could not import template developer")
	assert.NotContains(t, rec.Body.String(), "injected", "internal errors are not echoed")
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	f.requireNoProject(led.ProjectID)
	_, err := f.store.GetTemplateBySlug(context.Background(), "coordinator", store.TemplateScopeProject, led.ProjectID)
	assert.ErrorIs(t, err, store.ErrNotFound, "templates imported before the failure are gone too")
}

// --- 7: preview_id rules -----------------------------------------------------------

func TestWelcome_PreviewIDSingleUseOwnerOnlyAndExpiring(t *testing.T) {
	f := newWelcomeFixture(t)
	pv := f.preview()

	rec := f.install("unknown-preview")
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	rec = f.install("")
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// Another hub admin cannot use it, and the attempt does not burn it.
	otherID := hubConfigTokenUser(t, f.store, "welcome-other-admin", store.SystemRoleSuperAdmin)
	other, err := f.store.GetUser(context.Background(), otherID)
	require.NoError(t, err)
	rec = doRequestAsUserLoopback(t, f.srv, other, http.MethodPost, welcomeInstallPath, welcomeInstallRequest{PreviewID: pv.PreviewID})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	rec = doRequestAsUserLoopback(t, f.srv, other, http.MethodPost, welcomePreviewPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, "the step belongs to its first user: %s", rec.Body.String())
	assert.Len(t, f.srv.welcome.previews, 1)

	// Expired after 30 minutes.
	f.now = f.now.Add(welcomePreviewTTL + time.Second)
	rec = f.install(pv.PreviewID)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Empty(t, f.stagingDirs(), "an expired preview's staging dir is removed")

	pv2 := f.preview()
	rec = f.install(pv2.PreviewID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = f.install(pv2.PreviewID)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "a preview id works once: %s", rec.Body.String())
}

func TestWelcome_PreviewMapIsBounded(t *testing.T) {
	f := newWelcomeFixture(t)
	f.srv.welcome.mu.Lock()
	defer f.srv.welcome.mu.Unlock()
	var ids []string
	for i := 0; i < welcomePreviewMax+5; i++ {
		dir, err := newWelcomeStagingDir()
		require.NoError(t, err)
		f.now = f.now.Add(time.Second)
		p, err := f.srv.addWelcomePreview(DevUserID, "p", &welcomeStaged{dir: dir})
		require.NoError(t, err)
		ids = append(ids, p.id)
	}
	assert.Len(t, f.srv.welcome.previews, welcomePreviewMax)
	assert.Len(t, f.stagingDirs(), welcomePreviewMax, "evicted previews' staging dirs are removed")
	assert.Nil(t, f.srv.takeWelcomePreview(ids[0], DevUserID), "the oldest preview was evicted")

	// Expired previews are evicted first.
	f.now = f.now.Add(welcomePreviewTTL + time.Minute)
	dir, err := newWelcomeStagingDir()
	require.NoError(t, err)
	_, err = f.srv.addWelcomePreview(DevUserID, "p", &welcomeStaged{dir: dir})
	require.NoError(t, err)
	assert.Len(t, f.srv.welcome.previews, 1)
	assert.Len(t, f.stagingDirs(), 1)
}

func TestWelcome_PreviewWithoutStagedTreeIsRefused(t *testing.T) {
	f := newWelcomeFixture(t)
	f.srv.welcome.mu.Lock()
	defer f.srv.welcome.mu.Unlock()
	p, err := f.srv.addWelcomePreview(DevUserID, "p", nil)
	require.Error(t, err)
	assert.Nil(t, p)
	assert.Empty(t, f.srv.welcome.previews, "a refused preview is not stored")
}

// --- 8: staging dir mode and no local path ---------------------------------------

// assertNoLocalPathOrMember asserts text holds no local path and none of the
// fixture's archive member names.
func assertNoLocalPathOrMember(t *testing.T, f *welcomeFixture, text string) {
	t.Helper()
	assert.NotContains(t, text, f.home)
	assert.NotContains(t, text, welcomeStagingDirName)
	for _, member := range []string{"agents.md", "SKILL.md", "README.md", ".antigravitycli", "notes.md", "escape", "pax_global_header"} {
		assert.NotContains(t, text, member)
	}
}

func TestWelcome_StagingDirPrivateAndNoLocalPathInResponsesOrLogs(t *testing.T) {
	logs := wpCaptureLog(t)
	f := newWelcomeFixture(t)
	// The welcome code logs through slog.Default; the template import it calls
	// (bootstrapSingleTemplate) logs through the server's template and
	// resource subsystem loggers, so those go to the same sink here.
	sink := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.srv.templateLog, f.srv.resourceLog = sink, sink
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	bodies := rec.Body.String()

	var dir string
	for _, p := range f.srv.welcome.previews {
		dir = p.staged.dir
	}
	fi, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "the staging dir is owner-only")
	base, err := os.Stat(filepath.Dir(dir))
	require.NoError(t, err)
	assert.Zero(t, base.Mode().Perm()&0o077, "the staging base is owner-only")

	var pv welcomePreviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pv))
	rec = f.install(pv.PreviewID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	bodies += rec.Body.String()

	assert.NotContains(t, bodies, f.home)
	assert.NotContains(t, bodies, welcomeStagingDirName)
	assert.NotContains(t, logs.String(), dir)
	assert.NotContains(t, logs.String(), welcomeStagingDirName)
	assert.Contains(t, logs.String(), wpTeamSHA, "the hub log records the shas")
}

func TestRemoveWelcomeStagingDir_ConfinedToHubStaging(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	require.NoError(t, os.WriteFile(keep, []byte("k"), 0o600))

	// A path outside the staging base is never removed.
	require.Error(t, removeWelcomeStagingDirChecked(outside))
	// A link standing in for a staging dir is not followed.
	base, err := welcomeStagingBase()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(base, 0o700))
	link := filepath.Join(base, strings.Repeat("a", 32))
	require.NoError(t, os.Symlink(outside, link))
	require.Error(t, removeWelcomeStagingDirChecked(link))
	// A link inside a staging dir is removed as a link, not followed.
	dir, err := newWelcomeStagingDir()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "inner")))
	require.NoError(t, removeWelcomeStagingDirChecked(dir))
	_, err = os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist)

	b, err := os.ReadFile(keep)
	require.NoError(t, err)
	assert.Equal(t, "k", string(b), "nothing outside the staging dir is touched")
}

// --- 9: experiment off --------------------------------------------------------------

func TestWelcome_ExperimentOffRefusesAllRoutes(t *testing.T) {
	f := newWelcomeFixture(t)
	welcomeSetExperiment(t, f.srv, false)
	for _, path := range []string{welcomePreviewPath, welcomeInstallPath, welcomeSkipPath} {
		rec := f.post(path, welcomeInstallRequest{PreviewID: "x"})
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s: %s", path, rec.Body.String())
	}
	l, err := f.srv.loadWelcomeLedger(context.Background())
	require.NoError(t, err)
	assert.False(t, l.exists(), "nothing is recorded")
	assert.Empty(t, f.fetch.calls, "nothing is downloaded")
}

// --- 10: skip, and never re-created -----------------------------------------------

func TestWelcome_SkipIsIdempotentAndFinal(t *testing.T) {
	f := newWelcomeFixture(t)
	f.preview()
	rec := f.post(welcomeSkipPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateSkipped, decodeWelcomeState(t, rec).State)
	assert.Empty(t, f.stagingDirs(), "skip removes outstanding previews")

	rec = f.post(welcomeSkipPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, "a repeat skip answers the same: %s", rec.Body.String())
	assert.Equal(t, welcomeStateSkipped, decodeWelcomeState(t, rec).State)

	rec = f.post(welcomePreviewPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	rec = f.install("anything")
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateSkipped, f.ledger().State)
	f.requireNoProject("")
}

func TestWelcome_DeletedProjectIsNeverRecreated(t *testing.T) {
	f := newWelcomeFixture(t)
	pv := f.preview()
	require.Equal(t, http.StatusOK, f.install(pv.PreviewID).Code)
	led := f.ledger()

	rec := doWorkstationRequest(t, f.srv, http.MethodDelete, "/api/v1/projects/"+led.ProjectID+"?force=true", nil)
	require.Less(t, rec.Code, 300, rec.Body.String())

	rec = f.post(welcomePreviewPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	rec = f.post(welcomeSkipPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, "skip refuses after the project was created: %s", rec.Body.String())
	rec = f.install(pv.PreviewID)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	f.requireNoProject(led.ProjectID)
	assert.Equal(t, led.State, f.ledger().State, "a delete changes nothing in the ledger")
}

// --- 11: no credential ------------------------------------------------------------

func TestWelcome_NoCredentialGivesPendingCredentialsAndNoAgent(t *testing.T) {
	f := newWelcomeFixture(t)
	f.withEmbeddedBroker()
	f.creds = false
	pv := f.preview()
	rec := f.install(pv.PreviewID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	st := decodeWelcomeState(t, rec)
	assert.Equal(t, welcomeStatePendingCredentials, st.State)
	assert.Empty(t, st.AgentID)

	ctx := context.Background()
	_, err := f.store.GetProject(ctx, st.ProjectID)
	require.NoError(t, err, "the project exists")
	agents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: st.ProjectID}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Empty(t, agents.Items, "no agent, so no NoAuth agent")
	assert.Equal(t, welcomeStatePendingCredentials, f.ledger().State)
}

func TestWelcomeCoordinatorHasCredentials_UnresolvedHarnessConfigIsNoCredential(t *testing.T) {
	f := newWelcomeFixture(t)
	f.withEmbeddedBroker()
	f.srv.welcome.credentials = nil // the production check
	pv := f.preview()
	rec := f.install(pv.PreviewID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStatePendingCredentials, decodeWelcomeState(t, rec).State,
		"a coordinator whose harness config does not resolve is not started")
}

// --- 12, add 2: coordinator role and task --------------------------------------------

func TestWelcome_CoordinatorRoleIsProjectScopedWithNoHubWideRole(t *testing.T) {
	f := newWelcomeFixture(t)
	f.withEmbeddedBroker()
	f.creds = true
	pv := f.preview()
	rec := f.install(pv.PreviewID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	st := decodeWelcomeState(t, rec)
	require.Equal(t, welcomeStateStarted, st.State, rec.Body.String())
	require.NotEmpty(t, st.AgentID)
	ctx := context.Background()

	agent, err := f.store.GetAgent(ctx, st.AgentID)
	require.NoError(t, err)
	assert.Equal(t, st.ProjectID, agent.ProjectID)
	require.NotNil(t, agent.AppliedConfig)
	// (1) the tier.
	assert.Equal(t, string(AgentRoleFull), agent.AppliedConfig.AgentRole)
	assert.False(t, agent.AppliedConfig.NoAuth)
	// add 2: the task text.
	assert.True(t, strings.HasPrefix(agent.AppliedConfig.Task, "Greet "), agent.AppliedConfig.Task)
	assert.True(t, strings.HasSuffix(agent.AppliedConfig.Task,
		" (user:"+DevUserID+") once with scion message; ask what project they want to start; then wait."), agent.AppliedConfig.Task)

	// (2) scopes: project:agent:create, and every scope is project-bounded.
	// ScopeSystemOneEvaluate ("system_one:evaluate") is granted to baseline and
	// full agent roles under D7(a) (ptone/scion#10138); its name does not carry
	// a project:/agent: prefix, so assert via the permission registry that any
	// such scope targets only existing project-scoped resources (no hub-wide or
	// collection target).
	scopes := ScopesForRole(AgentRole(agent.AppliedConfig.AgentRole))
	assert.Contains(t, scopes, ScopeAgentCreate)
	assert.Contains(t, scopes, ScopeSystemOneEvaluate)
	for _, sc := range scopes {
		if strings.HasPrefix(string(sc), "project:") || strings.HasPrefix(string(sc), "agent:") {
			continue
		}
		var matched []permissions.Permission
		for _, p := range permissions.Registry {
			if slices.Contains(p.AgentScopes, string(sc)) {
				matched = append(matched, p)
			}
		}
		require.NotEmpty(t, matched, "scope %s must map to a registered permission", sc)
		for _, p := range matched {
			assert.Equal(t, permissions.ResourceProject, p.Resource,
				"scope %s permission %s must target project resources only", sc, p.ID)
			applies, reviewed := permissions.AppliesToExistingProjectTarget(p.ID)
			assert.True(t, reviewed && applies,
				"scope %s permission %s must apply to an existing project target", sc, p.ID)
			assert.Equal(t, []permissions.TargetClassKind{permissions.TargetClassKindProjectScoped},
				permissions.SupportedTargetClassesFor(p.ID),
				"scope %s permission %s must be project-scoped only (no hub-wide target class)", sc, p.ID)
		}
	}
	// (3) the token is bound to the welcome project.
	tok, err := f.srv.GenerateAgentToken(agent.ID, agent.ProjectID, nil, AgentRole(agent.AppliedConfig.AgentRole), nil)
	require.NoError(t, err)
	claims, err := f.srv.agentTokenService.ValidateAgentToken(tok)
	require.NoError(t, err)
	assert.Equal(t, st.ProjectID, claims.ProjectID)

	// (4) no system-scope binding and none on another project.
	bindings, err := f.store.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalAgent, agent.ID)
	require.NoError(t, err)
	for _, b := range bindings {
		assert.NotEqual(t, store.RoleScopeSystem, b.ScopeType, "no hub-wide role")
		assert.Equal(t, st.ProjectID, b.ScopeID, "no role on another project")
	}

	// (5) creating an agent in another project is denied.
	other := &store.Project{ID: tid("welcome-other-project"), Name: "Other", Slug: "welcome-other", OwnerID: DevUserID}
	require.NoError(t, f.store.CreateProject(ctx, other))
	rec = doLoopbackSystemRequest(f.srv, http.MethodPost, "/api/v1/projects/"+other.ID+"/agents",
		`{"name":"intruder"}`, map[string]string{"X-Scion-Agent-Token": tok})
	assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code, rec.Body.String())
	_, err = f.store.GetAgentBySlug(ctx, other.ID, "intruder")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// (5b) system_one:evaluate on the coordinator token is also strictly
	// project-bounded: with both experiment gates open, calling another
	// project's evaluation route is rejected by cross-project isolation (404),
	// whereas the welcome project's own route reaches the project-scoped gate (403).
	setServerExperimentDefault(t, f.srv, experiments.SystemOne, true)
	setServerExperimentDefault(t, f.srv, experiments.SystemOneEvaluate, true)
	rec = doLoopbackSystemRequest(f.srv, http.MethodPost, "/api/v1/projects/"+other.ID+"/system-one/evaluations",
		`{}`, map[string]string{"X-Scion-Agent-Token": tok})
	assert.Equal(t, http.StatusNotFound, rec.Code, "cross-project system_one:evaluate must be denied: %s", rec.Body.String())
	rec = doLoopbackSystemRequest(f.srv, http.MethodPost, "/api/v1/projects/"+st.ProjectID+"/system-one/evaluations",
		`{}`, map[string]string{"X-Scion-Agent-Token": tok})
	assert.Equal(t, http.StatusForbidden, rec.Code, "own-project route must pass experiment and project-boundary gates: %s", rec.Body.String())
	var evalErr struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &evalErr), rec.Body.String())
	assert.Equal(t, ErrCodeEvaluationNotEnabled, evalErr.Error.Code,
		"own-project 403 must come from project opt-in gate, not authz: %s", rec.Body.String())

	// Q4: the coordinator resolves --type <role> against the welcome
	// project's templates.
	rec = doLoopbackSystemRequest(f.srv, http.MethodGet,
		"/api/v1/templates?scope=project&projectId="+st.ProjectID+"&name=developer", "",
		map[string]string{"X-Scion-Agent-Token": tok})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list ListTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.NotEmpty(t, list.Templates)
	assert.Equal(t, "developer", list.Templates[0].Name)

	// Skip refuses after started.
	rec = f.post(welcomeSkipPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
}

// --- sec 4: hosts ----------------------------------------------------------------------

func TestWelcomeArchiveFetcher_OnlyGitHubArchiveHosts(t *testing.T) {
	assert.Equal(t, []string{"github.com", "codeload.github.com"}, welcomeArchiveHosts)
	fetcher := newWelcomeArchiveFetcher(defaultWelcomeLimits, slog.Default())
	// Every hop, the first and each redirect target, passes the same host
	// check (remotefetch TestFetchAllowedHosts covers the redirect hop); a
	// refused host is refused before any connection.
	for _, u := range []string{
		"https://api.github.com/repos/o/r/tarball/" + wpTeamSHA,
		"https://raw.githubusercontent.com/o/r/" + wpTeamSHA + "/x",
		"https://codeload.github.com.example.invalid/o/r/tar.gz/" + wpTeamSHA,
		"http://github.com/o/r/archive/" + wpTeamSHA + ".tar.gz",
	} {
		_, err := fetcher.FetchBytes(context.Background(), u)
		var fe *remotefetch.Error
		require.True(t, errors.As(err, &fe), u)
		assert.Contains(t, []remotefetch.Reason{remotefetch.ReasonHostNotAllowed, remotefetch.ReasonScheme}, fe.Reason, u)
	}
}

// --- ledger CAS ---------------------------------------------------------------------------

func TestWelcomeLedger_CASRefusesStaleTransition(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx := context.Background()
	l, err := f.srv.loadWelcomeLedger(ctx)
	require.NoError(t, err)
	l, err = f.srv.transitionWelcomeLedger(ctx, l, welcomeLedgerDoc{State: welcomeStateClaimed, OwnerUserID: "u"}, "")
	require.NoError(t, err)
	_, err = f.srv.transitionWelcomeLedger(ctx, &welcomeLedger{}, welcomeLedgerDoc{State: welcomeStateClaimed, OwnerUserID: "v"}, "")
	require.ErrorIs(t, err, errWelcomeLedgerConflict, "a second claim loses")
	stale, err := f.srv.loadWelcomeLedger(ctx)
	require.NoError(t, err)
	_, err = f.srv.transitionWelcomeLedger(ctx, l, welcomeLedgerDoc{State: welcomeStateSkipped}, welcomeStateClaimed)
	require.NoError(t, err)
	err = f.srv.saveWelcomeLedger(ctx, stale, welcomeLedgerDoc{State: welcomeStateStarted})
	require.ErrorIs(t, err, errWelcomeLedgerConflict, "a write from a stale revision loses")
	assert.Equal(t, welcomeStateSkipped, f.ledger().State)
	assert.Equal(t, fmt.Sprint(welcomeLedgerSchemaVersion), fmt.Sprint(f.ledger().SchemaVersion))
}

// --- round 1: R1 detached context ------------------------------------------

// wpServeWithContext sends a workstation request with ctx through the full
// handler, as the dev super-admin.
func wpServeWithContext(f *welcomeFixture, ctx context.Context, path string, body interface{}) *httptest.ResponseRecorder {
	f.t.Helper()
	var b []byte
	if body != nil {
		var err error
		b, err = json.Marshal(body)
		require.NoError(f.t, err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestWelcome_ClientGoneMidInstallStillRollsBackAndRecordsFailed(t *testing.T) {
	f := newWelcomeFixture(t)
	pv := f.preview()
	led := f.ledger()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.srv.welcome.importHook = func(name, _ string) error {
		if name == "developer" {
			cancel() // the client goes away between create and this import
			return errors.New("injected import failure")
		}
		return nil
	}
	rec := wpServeWithContext(f, ctx, welcomeInstallPath, welcomeInstallRequest{PreviewID: pv.PreviewID})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateFailed, f.ledger().State, "the failure is recorded on the detached context")
	f.requireNoProject(led.ProjectID)
}

func TestWelcome_ClientGoneMidInstallDoesNotAbortIt(t *testing.T) {
	f := newWelcomeFixture(t)
	pv := f.preview()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.srv.welcome.importHook = func(name, _ string) error {
		if name == "coordinator" {
			cancel()
		}
		return nil
	}
	rec := wpServeWithContext(f, ctx, welcomeInstallPath, welcomeInstallRequest{PreviewID: pv.PreviewID})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	led := f.ledger()
	assert.Equal(t, welcomeStatePendingBroker, led.State)
	_, err := f.store.GetProject(context.Background(), led.ProjectID)
	require.NoError(t, err, "the install completed after the client went away")
}

// O-1 (release-manager 3fa0dc4e): a client that cancels mid-preview leaves
// the ledger at claimed with no staging dir, and the same owner's next
// preview proceeds from claimed.
func TestWelcome_ClientCancelMidPreviewKeepsClaimedThenPreviewSucceeds(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inner := f.srv.welcome.resolveRef
	f.srv.welcome.resolveRef = func(c context.Context, owner, repo, ref string) (string, error) {
		cancel()
		if c.Err() != nil {
			return "", c.Err()
		}
		return inner(c, owner, repo, ref)
	}
	rec := wpServeWithContext(f, ctx, welcomePreviewPath, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	led := f.ledger()
	assert.Equal(t, welcomeStateClaimed, led.State, "a client cancel records nothing final")
	assert.Empty(t, led.Reason)
	assert.Empty(t, f.stagingDirs(), "the staging dir is removed")
	f.requireNoProject(led.ProjectID)

	f.srv.welcome.resolveRef = inner
	pv := f.preview()
	require.NotEmpty(t, pv.PreviewID)
	again := f.ledger()
	assert.Equal(t, welcomeStatePreviewed, again.State)
	assert.Equal(t, led.ProjectID, again.ProjectID, "the claimed project id is kept")
}

// wpCancelFetcher cancels the request inside the archive fetch, after the
// staging dir exists, and records how many staging dirs were on disk then.
type wpCancelFetcher struct {
	cancel   context.CancelFunc
	base     string
	dirsSeen int
	canceled bool // ctx.Err() is context.Canceled after the cancel
}

func (c *wpCancelFetcher) FetchBytes(ctx context.Context, _ string) (*remotefetch.Result, error) {
	entries, _ := os.ReadDir(c.base)
	c.dirsSeen = len(entries)
	c.cancel()
	c.canceled = errors.Is(ctx.Err(), context.Canceled)
	return nil, ctx.Err()
}

// L-2: a client cancel AFTER the staging dir exists (inside the fetch)
// removes that dir and keeps the claim. Control: the dir existed when the
// cancel fired, so the empty assertion is not vacuous.
func TestWelcome_ClientCancelAfterStagingRemovesTheStagingDir(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cf := &wpCancelFetcher{cancel: cancel, base: filepath.Join(f.home, ".scion", welcomeStagingDirName)}
	f.srv.welcome.fetcher = cf
	rec := wpServeWithContext(f, ctx, welcomePreviewPath, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, 1, cf.dirsSeen, "the staging dir existed when the client cancelled")
	require.True(t, cf.canceled, "the fetcher saw the request context cancelled")
	assert.Empty(t, f.stagingDirs(), "the staging dir is removed")
	led := f.ledger()
	assert.Equal(t, welcomeStateClaimed, led.State, "a client cancel records nothing final")
	assert.Empty(t, led.Reason)
	f.requireNoProject(led.ProjectID)
}

// wpGetProjectFailOnce, once its switch is armed, fails the first successful
// GetProject of one id, once. The create route's own existence check reads a
// missing project, so the failure lands on the welcome flow's read after the
// create. Until it is armed it only delegates.
type wpGetProjectFailOnce struct {
	store.Store
	fault *storeFaultSwitch
	mu    sync.Mutex
	id    string
	fired bool
}

func (w *wpGetProjectFailOnce) GetProject(ctx context.Context, id string) (*store.Project, error) {
	p, err := w.Store.GetProject(ctx, id)
	if err != nil || !w.fault.Active() {
		return p, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if id == w.id && !w.fired {
		w.fired = true
		return nil, errors.New("injected read failure")
	}
	return p, err
}

func (w *wpGetProjectFailOnce) target(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.id = id
}

func (w *wpGetProjectFailOnce) didFire() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fired
}

// N-c: a project read that fails right after a successful create rolls the
// project back, as the later error paths do.
func TestWelcome_ProjectReadFailureAfterCreateRollsBack(t *testing.T) {
	var fs *wpGetProjectFailOnce
	var fault *storeFaultSwitch
	f := newWelcomeFixture(t, func(srv *Server) {
		fs, fault = installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *wpGetProjectFailOnce {
			return &wpGetProjectFailOnce{Store: inner, fault: sw}
		})
	})
	pv := f.preview()
	fs.target(f.ledger().ProjectID)
	fault.Arm()
	rec := f.install(pv.PreviewID)
	require.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
	require.True(t, fs.didFire(), "the injected read failure fired after the create")
	f.requireNoProject(f.ledger().ProjectID)
}

// O-1 condition (a): a deadline (or any error other than a client cancel)
// still records failed.
func TestWelcome_DeadlineMidPreviewStillRecordsFailed(t *testing.T) {
	f := newWelcomeFixture(t)
	f.srv.welcome.resolveRef = func(context.Context, string, string, string) (string, error) {
		return "", context.DeadlineExceeded
	}
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	assert.Empty(t, f.stagingDirs())
	f.requireNoProject(f.ledger().ProjectID)
}

// O-2: only one preview is outstanding. A new preview replaces the earlier
// one: the earlier preview_id no longer installs and only one staging dir is
// left.
func TestWelcome_NewPreviewReplacesTheEarlierOne(t *testing.T) {
	f := newWelcomeFixture(t)
	first := f.preview()
	require.Len(t, f.stagingDirs(), 1)
	second := f.preview()
	require.NotEqual(t, first.PreviewID, second.PreviewID)
	assert.Len(t, f.stagingDirs(), 1, "the earlier preview's staging dir is removed")

	rec := f.install(first.PreviewID)
	require.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), errCodeWelcomePreviewInvalid)

	require.Equal(t, http.StatusOK, f.install(second.PreviewID).Code)
}

// L-1: a failed re-preview ends the step, so the earlier preview is
// forgotten: its staging dir is removed and its preview_id is gone.
func TestWelcome_FailedRePreviewDropsTheEarlierPreview(t *testing.T) {
	f := newWelcomeFixture(t)
	first := f.preview()
	require.Len(t, f.stagingDirs(), 1)
	require.Len(t, f.srv.welcome.previews, 1)

	delete(f.fetch.bodies, wpArchiveURL(t, "scion-frontiers", "agent-team", wpTeamSHA))
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	assert.Empty(t, f.stagingDirs(), "the earlier preview's staging dir is removed")
	assert.Empty(t, f.srv.welcome.previews, "the earlier preview is forgotten")

	require.NotEqual(t, http.StatusOK, f.install(first.PreviewID).Code)
	f.requireNoProject(f.ledger().ProjectID)
}

// L-1: the first preview call of a process sweeps the staging dirs an
// earlier process left behind. Only <32-hex> real directories under the
// staging base go; other names and links stay, and a link's target is
// untouched. L4-1: the sweep runs before the final-state early return, so a
// final-state ledger still clears a stale dir (the call itself answers 409).
func TestWelcome_FirstPreviewSweepsStaleStagingDirs(t *testing.T) {
	t.Run("first preview", func(t *testing.T) {
		f := newWelcomeFixture(t)
		base := filepath.Join(f.home, ".scion", welcomeStagingDirName)
		stale := filepath.Join(base, strings.Repeat("a", 32))
		require.NoError(t, os.MkdirAll(filepath.Join(stale, "t"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(stale, "t", "f"), []byte("x"), 0o600))
		other := filepath.Join(base, "not-a-staging-dir")
		require.NoError(t, os.Mkdir(other, 0o700))
		// Creating a symlink needs a privilege on Windows, so the link case runs
		// on the other platforms only.
		withLink := runtime.GOOS != "windows"
		outside := t.TempDir()
		link := filepath.Join(base, strings.Repeat("b", 32))
		if withLink {
			require.NoError(t, os.WriteFile(filepath.Join(outside, "keep"), []byte("keep"), 0o600))
			require.NoError(t, os.Symlink(outside, link))
		}

		f.preview()

		_, err := os.Lstat(stale)
		assert.ErrorIs(t, err, os.ErrNotExist, "a stale staging dir is removed")
		_, err = os.Lstat(other)
		assert.NoError(t, err, "a name that is not a staging dir stays")
		want := 2 // the new preview's dir and the other name
		if withLink {
			fi, err := os.Lstat(link)
			require.NoError(t, err, "a link is not removed")
			assert.NotZero(t, fi.Mode()&os.ModeSymlink)
			b, err := os.ReadFile(filepath.Join(outside, "keep"))
			require.NoError(t, err)
			assert.Equal(t, "keep", string(b), "a link's target is untouched")
			want = 3 // and the link
		}
		assert.Len(t, f.stagingDirs(), want)
	})
	t.Run("final-state ledger", func(t *testing.T) {
		f := newWelcomeFixture(t)
		require.Equal(t, http.StatusOK, f.post(welcomeSkipPath, nil).Code)
		require.True(t, welcomeStateFinal(f.ledger().State), "skip leaves a final state")
		require.False(t, f.srv.welcome.stagingSwept, "skip does not sweep")
		stale := filepath.Join(f.home, ".scion", welcomeStagingDirName, strings.Repeat("c", 32))
		require.NoError(t, os.MkdirAll(stale, 0o700))
		require.Len(t, f.stagingDirs(), 1, "control: the stale dir exists before the call")

		rec := f.post(welcomePreviewPath, nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		_, err := os.Lstat(stale)
		assert.ErrorIs(t, err, os.ErrNotExist, "the stale dir is removed even though the step is done")
		assert.Empty(t, f.stagingDirs())
	})
}

// R2-1: CRLF content in a template file and in a vendored skill file is
// normalized before the manifest hash, so the manifest matches the stored
// (normalized) bytes and a fresh install reports no drift. Control: the raw
// CRLF bytes would not match, so the test cannot pass vacuously.
func TestWelcome_CRLFFilesHashAsStoredAndFreshInstallHasNoDrift(t *testing.T) {
	f := newWelcomeFixture(t)
	const tplCRLF = "Coordinate\r\nthe team.\r\n"
	const skillCRLF = "plan\r\nwell\r\n"
	entries := wpTeamEntries()
	entries[4] = wpEntry{name: "templates/coordinator/agents.md", body: tplCRLF}
	f.setTeam(entries)
	f.fetch.bodies[wpArchiveURL(t, "addyosmani", "agent-skills", wpSkillsSHA)] = wpArchive(t, wpSkillsSHA, "agent-skills-"+wpSkillsSHA, []wpEntry{
		{name: "skills/planning/SKILL.md", body: skillCRLF},
		{name: "skills/planning/ref/notes.md", body: "notes\n"},
	})

	pv := f.preview()
	require.Equal(t, http.StatusOK, f.install(pv.PreviewID).Code)
	ctx := context.Background()
	ok, err := f.srv.VerifyWelcomeProjectTemplates(ctx)
	require.NoError(t, err)
	require.True(t, ok, "a fresh install holding CRLF files reports no drift")

	led := f.ledger()
	tmpl, err := f.store.GetTemplateBySlug(ctx, "coordinator", store.TemplateScopeProject, led.ProjectID)
	require.NoError(t, err)
	stored := map[string][]byte{}
	files := map[string]string{}
	for _, name := range led.Manifest.Templates {
		tt, err := f.store.GetTemplateBySlug(ctx, api.Slugify(name), store.TemplateScopeProject, led.ProjectID)
		require.NoError(t, err)
		for _, fe := range tt.Files {
			data, err := readTemplateObject(ctx, f.srv.GetStorage(), templateObjectPath(tt, fe), defaultWelcomeLimits.MaxFile)
			require.NoError(t, err)
			stored[name+"/"+fe.Path] = data
			files[name+"/"+fe.Path] = transfer.HashBytes(data)
		}
	}
	require.NotNil(t, tmpl)
	assert.Equal(t, "Coordinate\nthe team.\n", string(stored["coordinator/agents.md"]))
	assert.Equal(t, "plan\nwell\n", string(stored["coordinator/skills/planning/SKILL.md"]))
	assert.Equal(t, led.Manifest.FilesSHA256, welcomeFilesDigest(files), "the stored bytes hash to the manifest")

	raw := maps.Clone(files)
	raw["coordinator/agents.md"] = transfer.HashBytes([]byte(tplCRLF))
	raw["coordinator/skills/planning/SKILL.md"] = transfer.HashBytes([]byte(skillCRLF))
	assert.NotEqual(t, led.Manifest.FilesSHA256, welcomeFilesDigest(raw), "the raw CRLF bytes do not match the manifest")
}

// --- round 1: O1 drift re-hashes stored bytes --------------------------------

func TestWelcome_StoredByteChangeIsDriftEvenWithUnchangedHashField(t *testing.T) {
	f := newWelcomeFixture(t)
	pv := f.preview()
	require.Equal(t, http.StatusOK, f.install(pv.PreviewID).Code)
	ctx := context.Background()
	ok, err := f.srv.VerifyWelcomeProjectTemplates(ctx)
	require.NoError(t, err)
	require.True(t, ok)

	tmpl, err := f.store.GetTemplateBySlug(ctx, "coordinator", store.TemplateScopeProject, f.ledger().ProjectID)
	require.NoError(t, err)
	require.NotEmpty(t, tmpl.Files)
	obj := templateObjectPath(tmpl, tmpl.Files[0])
	_, err = f.srv.GetStorage().Upload(ctx, obj, bytes.NewReader([]byte("tampered bytes\n")), storage.UploadOptions{})
	require.NoError(t, err)

	after, err := f.store.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, tmpl.Files, after.Files, "the stored hash metadata is untouched")
	ok, err = f.srv.VerifyWelcomeProjectTemplates(ctx)
	require.NoError(t, err)
	assert.False(t, ok, "changed stored bytes are a mismatch")
}

// --- round 1: O2 no-auth fallback forbidden ------------------------------------

func TestWelcome_NoAuthFallbackIsRefusedAndNoAgentSurvives(t *testing.T) {
	f := newWelcomeFixture(t)
	f.withEmbeddedBroker()
	f.creds = true // the welcome pre-check passes; the create path's own check finds no credential
	ctx := context.Background()
	require.NoError(t, f.store.CreateHarnessConfig(ctx, &store.HarnessConfig{
		ID: tid("wp-dts-hc"), Name: "wp-dts", Slug: "wp-dts", Harness: "claude",
		ContentHash: "wp-dts-hash", Scope: store.HarnessConfigScopeGlobal, Status: store.HarnessConfigStatusActive,
		Config: &store.HarnessConfigData{
			NoAuthBehavior: "drop-to-shell",
			AuthMeta: &api.HarnessAuthMetadata{Types: map[string]api.HarnessAuthTypeMetadata{
				"api-key": {RequiredEnv: []api.HarnessAuthEnvRequirement{{AnyOf: []string{"WP_ABSENT_API_KEY"}}}},
			}},
		},
	}))
	entries := wpTeamEntries()
	entries[3] = wpEntry{name: "templates/coordinator/scion-agent.yaml", body: "default_harness_config: wp-dts\n"}
	f.setTeam(entries)

	pv := f.preview()
	led := f.ledger()
	rec := f.install(pv.PreviewID)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "no credentials")
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	agents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: led.ProjectID, IncludeDeleted: true}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Empty(t, agents.Items, "no agent was ever created without credentials")
	f.requireNoProject(led.ProjectID)
}

// --- round 1: N1, N2 -----------------------------------------------------------

func TestWelcome_DuplicateSkillNameInATemplateFails(t *testing.T) {
	f := newWelcomeFixture(t)
	entries := wpTeamEntries()
	entries[5] = wpEntry{name: "templates/developer/scion-agent.yaml", body: "default_harness_config: claude\nskills:\n" +
		"  - uri: gh://addyosmani/agent-skills/planning@v1\n" +
		"  - uri: gh://microsoft/playwright-cli/playwright-cli\n    as: planning\n"}
	f.setTeam(entries)
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "two skills named planning")
	f.requireNoProject(f.ledger().ProjectID)
}

func TestWelcome_TemplateWithTwoAgentConfigsFails(t *testing.T) {
	f := newWelcomeFixture(t)
	entries := append(wpTeamEntries(), wpEntry{name: "templates/developer/scion-agent.json", body: "{}"})
	f.setTeam(entries)
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "more than one agent config")
	f.requireNoProject(f.ledger().ProjectID)
}

// --- round 1: SEC-2 narrowing ----------------------------------------------------

func TestWelcome_SpecialEntryOutsideSelectionIsSkippedAndCounted(t *testing.T) {
	f := newWelcomeFixture(t)
	entries := append(wpTeamEntries(),
		wpEntry{name: "CLAUDE.md", typeflag: tar.TypeSymlink, linkname: "AGENTS.md"},
		wpEntry{name: "docs/dev", typeflag: tar.TypeChar})
	f.setTeam(entries)
	f.fetch.bodies[wpArchiveURL(t, "addyosmani", "agent-skills", wpSkillsSHA)] = wpArchive(t, wpSkillsSHA, "agent-skills-"+wpSkillsSHA, []wpEntry{
		{name: "skills/planning/SKILL.md", body: "plan well\n"},
		{name: "skills/planning/ref/notes.md", body: "notes\n"},
		{name: "skills/other/link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
	})
	pv := f.preview()
	assert.Equal(t, 3, pv.Manifest.SkippedEntries, "the 3 special entries outside the selected subtrees are counted")
	var dir string
	for _, p := range f.srv.welcome.previews {
		dir = p.staged.dir
	}
	for _, rel := range []string{"CLAUDE.md", "docs", "coordinator/skills/other"} {
		_, err := os.Lstat(filepath.Join(dir, rel))
		assert.ErrorIs(t, err, os.ErrNotExist, "%s is never extracted", rel)
	}
	assert.Equal(t, 3, f.ledger().Manifest.SkippedEntries, "the count is in the ledger")
}

func TestWelcome_SpecialEntryInsideASkillSubtreeRefusesTheInstall(t *testing.T) {
	f := newWelcomeFixture(t)
	f.fetch.bodies[wpArchiveURL(t, "addyosmani", "agent-skills", wpSkillsSHA)] = wpArchive(t, wpSkillsSHA, "agent-skills-"+wpSkillsSHA, []wpEntry{
		{name: "skills/planning/SKILL.md", body: "plan well\n"},
		{name: "skills/planning/dev", typeflag: tar.TypeChar},
	})
	rec := f.post(welcomePreviewPath, nil)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	f.requireNoProject(f.ledger().ProjectID)
}

// --- round 1: SEC-1, SEC-3 ---------------------------------------------------------

// wpCallAs calls a welcome handler directly with identity u in the context,
// bypassing the route guard, to show what the in-process handler calls
// enforce on their own.
func wpCallAs(f *welcomeFixture, u *store.User, h func(http.ResponseWriter, *http.Request), path string, body interface{}) *httptest.ResponseRecorder {
	f.t.Helper()
	var b []byte
	if body != nil {
		var err error
		b, err = json.Marshal(body)
		require.NoError(f.t, err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	ident := authUser(u)
	ctx := contextWithIdentity(req.Context(), ident)
	ctx = context.WithValue(ctx, userContextKey{}, UserIdentity(ident))
	rec := httptest.NewRecorder()
	h(rec, req.WithContext(ctx))
	return rec
}

func TestWelcome_CallerWithoutProjectCreateGetsAFailedInstall(t *testing.T) {
	f := newWelcomeFixture(t)
	// A hub viewer, not in the hub-members group, holds no project.create
	// (hub members do).
	viewerID := tid("welcome-viewer")
	createTestUserWithRole(t, f.store, viewerID, viewerID+"@test.com", "member", store.SystemRoleHubViewer)
	member, err := f.store.GetUser(context.Background(), viewerID)
	require.NoError(t, err)
	rec := wpCallAs(f, member, f.srv.handleWelcomePreview, welcomePreviewPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var pv welcomePreviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pv))
	led := f.ledger()

	rec = wpCallAs(f, member, f.srv.handleWelcomeInstall, welcomeInstallPath, welcomeInstallRequest{PreviewID: pv.PreviewID})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "could not create the welcome project")
	assert.Equal(t, welcomeStateFailed, f.ledger().State)
	f.requireNoProject(led.ProjectID)
}

func TestWelcome_AnotherAdminCannotSkipAClaimedStep(t *testing.T) {
	f := newWelcomeFixture(t)
	f.preview()
	otherID := hubConfigTokenUser(t, f.store, "welcome-skip-other", store.SystemRoleSuperAdmin)
	other, err := f.store.GetUser(context.Background(), otherID)
	require.NoError(t, err)
	rec := doRequestAsUserLoopback(t, f.srv, other, http.MethodPost, welcomeSkipPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStatePreviewed, f.ledger().State, "another admin's skip changes nothing")
	rec = f.post(welcomeSkipPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, "the owner can still skip: %s", rec.Body.String())
}

// --- round 1: FYI existing "welcome" slug ---------------------------------------

// An existing project with slug "welcome" does not fail the install: project
// create picks the next free slug, as it does for any create.
func TestWelcome_ExistingWelcomeSlugGetsTheNextFreeSlug(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx := context.Background()
	require.NoError(t, f.store.CreateProject(ctx, &store.Project{ID: tid("welcome-taken"), Name: "welcome", Slug: "welcome", OwnerID: DevUserID}))
	pv := f.preview()
	rec := f.install(pv.PreviewID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	project, err := f.store.GetProject(ctx, f.ledger().ProjectID)
	require.NoError(t, err)
	assert.NotEqual(t, "welcome", project.Slug)
	assert.True(t, strings.HasPrefix(project.Slug, "welcome"), project.Slug)
	st := decodeWelcomeState(t, rec)
	assert.Equal(t, project.Slug, st.ProjectSlug, "the install result names the project as created")
	assert.Equal(t, project.Name, st.ProjectName)
	assert.Equal(t, project.Slug, f.ledger().ProjectSlug, "the ledger records the actual slug")
}

// wpSlowCreateDispatcher delays coordinator creation to verify handleWelcomeInstall
// extends the real HTTP ResponseWriter's write deadline (ptone/scion#5698).
type wpSlowCreateDispatcher struct {
	createAgentDispatcher
	delay time.Duration
}

func (d *wpSlowCreateDispatcher) DispatchAgentCreateWithGather(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	select {
	case <-time.After(d.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return d.createAgentDispatcher.DispatchAgentCreateWithGather(ctx, agent)
}

func TestWelcome_SlowCoordinatorCreateAfterWriteTimeout_GetsResponse(t *testing.T) {
	const (
		listenerWriteTimeout = 200 * time.Millisecond
		launch               = 600 * time.Millisecond
	)
	for _, tc := range []struct {
		name       string
		configured time.Duration
	}{
		{"standalone", listenerWriteTimeout},
		{"combo-configured-unbounded", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortenSyncDispatchTimeout(t, 3*time.Second)
			require.Greater(t, launch, listenerWriteTimeout)
			require.Less(t, launch, syncDispatchTimeout)

			f := newWelcomeFixture(t)
			f.withEmbeddedBroker()
			f.creds = true
			f.srv.SetDispatcher(&wpSlowCreateDispatcher{delay: launch})
			f.srv.config.WriteTimeout = tc.configured

			pv := f.preview()

			hs := httptest.NewUnstartedServer(f.srv.Handler())
			hs.Config.WriteTimeout = listenerWriteTimeout
			hs.Start()
			t.Cleanup(hs.Close)

			body, err := json.Marshal(welcomeInstallRequest{PreviewID: pv.PreviewID})
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodPost, hs.URL+welcomeInstallPath, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testDevToken)

			start := time.Now()
			resp, err := hs.Client().Do(req)
			require.NoError(t, err, "welcome install response must not be severed at WriteTimeout")
			defer func() { _ = resp.Body.Close() }()
			assert.GreaterOrEqual(t, time.Since(start), launch, "coordinator launch must outlast WriteTimeout")

			var got welcomeStateResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&got), "response body must arrive in full")
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, welcomeStateStarted, got.State)
			require.NotEmpty(t, got.AgentID)

			_, err = f.store.GetAgent(context.Background(), got.AgentID)
			assert.NoError(t, err, "coordinator agent row must exist")
		})
	}
}

// --- ptone/scion#7580: stale welcome-claim takeover --------------------------

func TestWelcome_StaleClaimTakeover_PreviewBoundaryAndAudit(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx := context.Background()
	pvA := f.preview()
	origProjectID := f.ledger().ProjectID
	require.NotEmpty(t, origProjectID)

	adminBID := hubConfigTokenUser(t, f.store, "welcome-takeover-b", store.SystemRoleSuperAdmin)
	adminB, err := f.store.GetUser(ctx, adminBID)
	require.NoError(t, err)

	// 1 second before expiry: takeover is refused with 409 and discloses no owner details.
	f.now = f.now.Add(welcomeClaimIdleExpiry - time.Second)
	rec := doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomePreviewPath, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), DevUserID, "refusal must not disclose current holder user ID")
	assert.Empty(t, f.ledger().Takeovers, "refused takeover must not write a takeover record")
	assert.Equal(t, DevUserID, f.ledger().OwnerUserID)

	// At exact expiry (+1s from previous): takeover succeeds and records who/from/when.
	f.now = f.now.Add(time.Second)
	takeoverAt := f.now
	rec = doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomePreviewPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var pvB welcomePreviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pvB))
	require.NotEmpty(t, pvB.PreviewID)

	led := f.ledger()
	assert.Equal(t, welcomeStatePreviewed, led.State)
	assert.Equal(t, adminBID, led.OwnerUserID)
	assert.Equal(t, origProjectID, led.ProjectID, "takeover must preserve the claimed project ID")
	require.Len(t, led.Takeovers, 1)
	assert.Equal(t, DevUserID, led.Takeovers[0].FromUserID)
	assert.Equal(t, adminBID, led.Takeovers[0].ToUserID)
	assert.True(t, led.Takeovers[0].At.Equal(takeoverAt), "takeover timestamp %v != %v", led.Takeovers[0].At, takeoverAt)

	// Previous holder cannot install with their old preview_id and cannot reclaim before expiry.
	rec = f.install(pvA.PreviewID)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	rec = f.post(welcomePreviewPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// Chained takeover: after admin B also goes stale, admin C takes over and both entries are kept.
	adminCID := hubConfigTokenUser(t, f.store, "welcome-takeover-c", store.SystemRoleHubAdmin)
	adminC, err := f.store.GetUser(ctx, adminCID)
	require.NoError(t, err)
	f.now = f.now.Add(welcomeClaimIdleExpiry + time.Second)
	takeover2At := f.now
	rec = doRequestAsUserLoopback(t, f.srv, adminC, http.MethodPost, welcomePreviewPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var pvC welcomePreviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pvC))

	led = f.ledger()
	assert.Equal(t, adminCID, led.OwnerUserID)
	require.Len(t, led.Takeovers, 2)
	assert.Equal(t, welcomeTakeover{FromUserID: DevUserID, ToUserID: adminBID, At: takeoverAt}, led.Takeovers[0])
	assert.Equal(t, welcomeTakeover{FromUserID: adminBID, ToUserID: adminCID, At: takeover2At}, led.Takeovers[1])

	// Admin C completes install; the final ledger preserves the full takeover history.
	rec = doRequestAsUserLoopback(t, f.srv, adminC, http.MethodPost, welcomeInstallPath, welcomeInstallRequest{PreviewID: pvC.PreviewID})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	finalLed := f.ledger()
	assert.True(t, welcomeStateFinal(finalLed.State), "expected final state, got %s", finalLed.State)
	assert.Equal(t, origProjectID, finalLed.ProjectID)
	require.Len(t, finalLed.Takeovers, 2, "takeover history must survive install transitions")
	assert.Equal(t, adminCID, finalLed.Takeovers[1].ToUserID)

	// Final state can never be taken over, even long after expiry.
	f.now = f.now.Add(2 * welcomeClaimIdleExpiry)
	rec = doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomePreviewPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
}

func TestWelcome_StaleClaimTakeover_CancelledClaimedState(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx := context.Background()

	// Admin A cancels mid-preview, leaving the ledger in state "claimed".
	reqCtx, cancel := context.WithCancel(context.Background())
	baseResolve := f.srv.welcome.resolveRef
	f.srv.welcome.resolveRef = func(rctx context.Context, owner, repo, ref string) (string, error) {
		cancel()
		return "", rctx.Err()
	}
	rec := wpServeWithContext(f, reqCtx, welcomePreviewPath, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	f.srv.welcome.resolveRef = baseResolve

	led := f.ledger()
	require.Equal(t, welcomeStateClaimed, led.State)
	origProjectID := led.ProjectID

	adminBID := hubConfigTokenUser(t, f.store, "welcome-claimed-takeover", store.SystemRoleSuperAdmin)
	adminB, err := f.store.GetUser(ctx, adminBID)
	require.NoError(t, err)

	// 1 second before expiry: conflict.
	f.now = f.now.Add(welcomeClaimIdleExpiry - time.Second)
	rec = doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomePreviewPath, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateClaimed, f.ledger().State)
	assert.Equal(t, DevUserID, f.ledger().OwnerUserID)

	// 1 second after expiry: takeover succeeds.
	f.now = f.now.Add(2 * time.Second)
	takeoverAt := f.now
	rec = doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomePreviewPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	led = f.ledger()
	assert.Equal(t, welcomeStatePreviewed, led.State)
	assert.Equal(t, adminBID, led.OwnerUserID)
	assert.Equal(t, origProjectID, led.ProjectID)
	require.Len(t, led.Takeovers, 1)
	assert.Equal(t, welcomeTakeover{FromUserID: DevUserID, ToUserID: adminBID, At: takeoverAt}, led.Takeovers[0])

	// Taking over a stale previewed claim drops the prior owner's preview and
	// staging directory immediately on takeover commit, even if the taking-over
	// admin's own fetch is cancelled mid-flight.
	require.Len(t, f.srv.welcome.previews, 1)
	var oldPreviewDir string
	for _, p := range f.srv.welcome.previews {
		oldPreviewDir = p.staged.dir
	}
	require.NotEmpty(t, oldPreviewDir)

	f.now = f.now.Add(welcomeClaimIdleExpiry + time.Second)
	cancelCtx, cancelTakeover := context.WithCancel(context.Background())
	f.srv.welcome.resolveRef = func(rctx context.Context, owner, repo, ref string) (string, error) {
		cancelTakeover()
		return "", rctx.Err()
	}
	rec = wpServeWithContext(f, cancelCtx, welcomePreviewPath, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	f.srv.welcome.resolveRef = baseResolve

	assert.Empty(t, f.srv.welcome.previews, "takeover must drop prior previews before staging")
	_, statErr := os.Stat(oldPreviewDir)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "prior preview staging dir must be removed on takeover")
	led = f.ledger()
	assert.Equal(t, welcomeStateClaimed, led.State)
	assert.Equal(t, DevUserID, led.OwnerUserID)
	require.Len(t, led.Takeovers, 2)
	assert.Equal(t, adminBID, led.Takeovers[1].FromUserID)
	assert.Equal(t, DevUserID, led.Takeovers[1].ToUserID)
}

func TestWelcome_StaleClaimTakeover_SkipBoundaryAndAudit(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx := context.Background()
	f.preview()

	adminBID := hubConfigTokenUser(t, f.store, "welcome-skip-takeover", store.SystemRoleSuperAdmin)
	adminB, err := f.store.GetUser(ctx, adminBID)
	require.NoError(t, err)

	// 1 second before expiry: another admin cannot skip.
	f.now = f.now.Add(welcomeClaimIdleExpiry - time.Second)
	rec := doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomeSkipPath, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStatePreviewed, f.ledger().State)
	assert.Empty(t, f.ledger().Takeovers)

	// After expiry: another admin can take over and skip; previews are dropped and takeover is recorded.
	f.now = f.now.Add(2 * time.Second)
	takeoverAt := f.now
	rec = doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomeSkipPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, welcomeStateSkipped, decodeWelcomeState(t, rec).State)
	assert.Empty(t, f.srv.welcome.previews, "skip takeover must drop stale previews")

	led := f.ledger()
	assert.Equal(t, welcomeStateSkipped, led.State)
	assert.Equal(t, adminBID, led.OwnerUserID)
	require.Len(t, led.Takeovers, 1)
	assert.Equal(t, welcomeTakeover{FromUserID: DevUserID, ToUserID: adminBID, At: takeoverAt}, led.Takeovers[0])

	// After skipped (final), preview is refused even far past expiry.
	f.now = f.now.Add(2 * welcomeClaimIdleExpiry)
	rec = f.post(welcomePreviewPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
}

func TestWelcome_StaleClaimTakeover_AuthorizationMatrix(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx := context.Background()
	f.preview()

	// Advance well past idle expiry.
	f.now = f.now.Add(welcomeClaimIdleExpiry + time.Minute)

	// 1. Unauthenticated caller -> 401.
	for _, path := range []string{welcomePreviewPath, welcomeSkipPath} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.RemoteAddr = "127.0.0.1:41000"
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "unauthenticated %s", path)
	}

	// 2. Non-admin roles (hub-viewer, hub-member) -> 403.
	for _, tc := range []struct {
		name string
		role string
	}{
		{"viewer", store.SystemRoleHubViewer},
		{"member", store.SystemRoleHubMember},
	} {
		uid := tid("welcome-noauth-" + tc.name)
		createTestUserWithRole(t, f.store, uid, uid+"@test.com", "member", tc.role)
		u, err := f.store.GetUser(ctx, uid)
		require.NoError(t, err)
		for _, path := range []string{welcomePreviewPath, welcomeSkipPath} {
			rec := doRequestAsUserLoopback(t, f.srv, u, http.MethodPost, path, nil)
			assert.Equal(t, http.StatusForbidden, rec.Code, "%s on %s: %s", tc.name, path, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), DevUserID)
		}
	}

	// 3. System role with hub.config.read ONLY (missing hub.config.update) -> 403.
	readOnlyRoleID := tid("welcome-readonly-role")
	_, err := f.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          readOnlyRoleID,
		Name:        "welcome-config-reader",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"hub.config.read"},
	})
	require.NoError(t, err)
	readerUID := tid("welcome-config-reader-user")
	createTestUserWithRole(t, f.store, readerUID, readerUID+"@test.com", "member", store.SystemRoleHubViewer)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("welcome-readonly-rb"),
		RoleDefinitionID: readOnlyRoleID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      readerUID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	readerUser, err := f.store.GetUser(ctx, readerUID)
	require.NoError(t, err)
	for _, path := range []string{welcomePreviewPath, welcomeSkipPath} {
		rec := doRequestAsUserLoopback(t, f.srv, readerUser, http.MethodPost, path, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, "config-reader on %s: %s", path, rec.Body.String())
	}

	// Ledger must be completely untouched after all unauthorized attempts.
	assert.Equal(t, DevUserID, f.ledger().OwnerUserID)
	assert.Empty(t, f.ledger().Takeovers)

	// 4. Hosted mode (non-workstation): RouteWorkstation returns 404 even for
	// an authorized hub-admin on both /preview and /skip, leaving the ledger untouched.
	hubAdminID := hubConfigTokenUser(t, f.store, "welcome-auth-hub-admin", store.SystemRoleHubAdmin)
	hubAdmin, err := f.store.GetUser(ctx, hubAdminID)
	require.NoError(t, err)
	f.srv.workstation = false
	for _, path := range []string{welcomePreviewPath, welcomeSkipPath} {
		rec := doRequestAsUserLoopback(t, f.srv, hubAdmin, http.MethodPost, path, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "hosted mode on %s: %s", path, rec.Body.String())
	}
	f.srv.workstation = true
	assert.Equal(t, DevUserID, f.ledger().OwnerUserID)
	assert.Empty(t, f.ledger().Takeovers)

	// 5. Authorized hub-admin (holds hub.config.update) in workstation mode -> 200 takeover succeeds.
	rec := doRequestAsUserLoopback(t, f.srv, hubAdmin, http.MethodPost, welcomePreviewPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, hubAdminID, f.ledger().OwnerUserID)
	require.Len(t, f.ledger().Takeovers, 1)
	assert.Equal(t, DevUserID, f.ledger().Takeovers[0].FromUserID)
	assert.Equal(t, hubAdminID, f.ledger().Takeovers[0].ToUserID)
}

func TestWelcome_StaleClaimTakeover_SelfRefreshIsNotATakeover(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx := context.Background()
	f.preview()

	// Owner returns after idle expiry and previews again: refreshes timer, no takeover recorded.
	f.now = f.now.Add(welcomeClaimIdleExpiry + time.Minute)
	refreshedAt := f.now
	f.preview()

	led := f.ledger()
	assert.Equal(t, DevUserID, led.OwnerUserID)
	assert.True(t, led.UpdatedAt.Equal(refreshedAt))
	assert.Empty(t, led.Takeovers, "self-refresh must not record a takeover")

	// Another admin 1 second later is blocked because the owner's refresh reset the idle timer.
	adminBID := hubConfigTokenUser(t, f.store, "welcome-after-refresh", store.SystemRoleSuperAdmin)
	adminB, err := f.store.GetUser(ctx, adminBID)
	require.NoError(t, err)
	f.now = f.now.Add(time.Second)
	rec := doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomePreviewPath, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, DevUserID, f.ledger().OwnerUserID)
}

func TestWelcome_StaleClaimTakeover_ClockAndFailClosed(t *testing.T) {
	t.Run("zero UpdatedAt fails closed", func(t *testing.T) {
		f := newWelcomeFixture(t)
		ctx := context.Background()
		raw, err := json.Marshal(welcomeLedgerDoc{
			SchemaVersion: welcomeLedgerSchemaVersion,
			State:         welcomeStateClaimed,
			OwnerUserID:   DevUserID,
			ProjectID:     api.NewUUID(),
		})
		require.NoError(t, err)
		_, err = f.store.UpsertHubSetting(ctx, welcomeLedgerSection, raw, welcomeLedgerUpdatedBy, 0, "seeded")
		require.NoError(t, err)

		adminBID := hubConfigTokenUser(t, f.store, "welcome-zero-ts", store.SystemRoleSuperAdmin)
		adminB, err := f.store.GetUser(ctx, adminBID)
		require.NoError(t, err)
		for _, path := range []string{welcomePreviewPath, welcomeSkipPath} {
			rec := doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, path, nil)
			assert.Equal(t, http.StatusConflict, rec.Code, "zero UpdatedAt on %s must fail closed: %s", path, rec.Body.String())
			assert.Equal(t, DevUserID, f.ledger().OwnerUserID)
			assert.Equal(t, welcomeStateClaimed, f.ledger().State)
			assert.Empty(t, f.ledger().Takeovers)
		}
	})

	t.Run("only claimed and previewed states can be stale", func(t *testing.T) {
		updatedAt := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
		staleNow := updatedAt.Add(welcomeClaimIdleExpiry + time.Minute)
		for _, tc := range []struct {
			state string
			want  bool
		}{
			{"", false},
			{welcomeStateClaimed, true},
			{welcomeStatePreviewed, true},
			{welcomeStateCreated, false},
			{welcomeStatePendingCredentials, false},
			{welcomeStatePendingBroker, false},
			{welcomeStateStarted, false},
			{welcomeStateSkipped, false},
			{welcomeStateFailed, false},
			{"unknown", false},
		} {
			doc := welcomeLedgerDoc{State: tc.state, UpdatedAt: updatedAt}
			assert.Equal(t, tc.want, welcomeClaimStale(doc, staleNow), "state=%q", tc.state)
		}
		assert.False(t, welcomeClaimStale(welcomeLedgerDoc{State: welcomeStateClaimed, UpdatedAt: updatedAt}, time.Time{}))
	})

	t.Run("StoreClock error fails closed and skewed StoreClock governs expiry", func(t *testing.T) {
		var clockMu sync.Mutex
		clockNow := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
		var clockErr error

		var fault *storeFaultSwitch
		f := newWelcomeFixture(t, func(srv *Server) {
			_, fault = installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: sw,
					OnStoreClock: func(ctx context.Context) (time.Time, error) {
						clockMu.Lock()
						defer clockMu.Unlock()
						if clockErr != nil {
							return time.Time{}, clockErr
						}
						return clockNow, nil
					},
				}
			})
		})
		f.srv.welcome.now = nil // exercise production StoreClock path
		fault.Arm()

		f.preview()
		adminBID := hubConfigTokenUser(t, f.store, "welcome-storeclock", store.SystemRoleSuperAdmin)
		adminB, err := f.store.GetUser(context.Background(), adminBID)
		require.NoError(t, err)

		// StoreClock error -> 500 fail closed on both /preview and /skip, no takeover.
		clockMu.Lock()
		clockErr = errors.New("db clock unavailable")
		clockMu.Unlock()
		for _, path := range []string{welcomePreviewPath, welcomeSkipPath} {
			rec := doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, path, nil)
			assert.Equal(t, http.StatusInternalServerError, rec.Code, "StoreClock error on %s: %s", path, rec.Body.String())
			assert.Equal(t, DevUserID, f.ledger().OwnerUserID)
			assert.Equal(t, welcomeStatePreviewed, f.ledger().State)
			assert.Empty(t, f.ledger().Takeovers)
		}

		// Advance skewed StoreClock past expiry -> takeover succeeds and records StoreClock time.
		clockMu.Lock()
		clockErr = nil
		clockNow = clockNow.Add(welcomeClaimIdleExpiry + 5*time.Second)
		expectedAt := clockNow
		clockMu.Unlock()

		rec := doRequestAsUserLoopback(t, f.srv, adminB, http.MethodPost, welcomePreviewPath, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		led := f.ledger()
		assert.Equal(t, adminBID, led.OwnerUserID)
		require.Len(t, led.Takeovers, 1)
		assert.True(t, led.Takeovers[0].At.Equal(expectedAt), "got %v want %v", led.Takeovers[0].At, expectedAt)
	})
}

// TestWelcome_StaleClaimTakeover_ConcurrentRace_Postgres exercises locked-row
// CAS takeover races against an enttest-backed store (SQLite by default; real
// Postgres READ COMMITTED under -tags integration with SCION_TEST_POSTGRES_URL).
func TestWelcome_StaleClaimTakeover_ConcurrentRace_Postgres(t *testing.T) {
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	ctx := context.Background()
	resetLedger := func(t *testing.T) {
		t.Helper()
		err := cs.DeleteHubSetting(ctx, welcomeLedgerSection)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			require.NoError(t, err)
		}
	}

	t.Run("original holder refresh racing stale takeover loses to CAS", func(t *testing.T) {
		resetLedger(t)
		t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
		srvA := &Server{store: cs}
		srvA.welcome.now = func() time.Time { return t0 }
		srvB := &Server{store: cs}
		srvB.welcome.now = func() time.Time { return t0.Add(welcomeClaimIdleExpiry + time.Second) }

		// Admin A claims at t0.
		lA, err := srvA.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		_, err = srvA.transitionWelcomeLedger(ctx, lA, welcomeLedgerDoc{
			State: welcomeStateClaimed, OwnerUserID: "admin-a", ProjectID: "proj-1",
		}, "")
		require.NoError(t, err)

		// Admin B loads the stale ledger at rev=1, then Admin A refreshes (rev=1->2)
		// before Admin B's takeover CAS write executes.
		lB, err := srvB.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		require.True(t, welcomeClaimStale(lB.doc, srvB.welcomeNow()))

		srvA.welcome.now = func() time.Time { return t0.Add(welcomeClaimIdleExpiry + time.Second) }
		_, err = srvA.transitionWelcomeLedger(ctx, lA, welcomeLedgerDoc{
			State: welcomeStatePreviewed, OwnerUserID: "admin-a", ProjectID: "proj-1",
		}, welcomeStateClaimed)
		require.NoError(t, err)

		// Admin B's CAS takeover at stale rev=1 MUST fail with errWelcomeLedgerConflict.
		nowB := srvB.welcomeNow()
		err = srvB.saveWelcomeLedgerAt(ctx, lB, welcomeLedgerDoc{
			State:       welcomeStateClaimed,
			OwnerUserID: "admin-b",
			ProjectID:   "proj-1",
			Takeovers:   []welcomeTakeover{{FromUserID: "admin-a", ToUserID: "admin-b", At: nowB}},
		}, nowB)
		require.ErrorIs(t, err, errWelcomeLedgerConflict)

		final, err := srvA.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		assert.Equal(t, "admin-a", final.doc.OwnerUserID)
		assert.Equal(t, welcomeStatePreviewed, final.doc.State)
		assert.Empty(t, final.doc.Takeovers)
	})

	t.Run("two admins racing stale takeover yield exactly one winner", func(t *testing.T) {
		resetLedger(t)
		t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
		t1 := t0.Add(welcomeClaimIdleExpiry + time.Second)

		seedSrv := &Server{store: cs}
		seedSrv.welcome.now = func() time.Time { return t0 }
		l0, err := seedSrv.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		_, err = seedSrv.transitionWelcomeLedger(ctx, l0, welcomeLedgerDoc{
			State: welcomeStateClaimed, OwnerUserID: "admin-a", ProjectID: "proj-2",
		}, "")
		require.NoError(t, err)

		// Both B and C load the stale rev=1 row concurrently before racing CAS.
		lB, err := seedSrv.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		lC, err := seedSrv.loadWelcomeLedger(ctx)
		require.NoError(t, err)

		var wins, conflicts atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		race := func(uid string, l *welcomeLedger) {
			defer wg.Done()
			srv := &Server{store: cs}
			srv.welcome.now = func() time.Time { return t1 }
			<-start
			err := srv.saveWelcomeLedgerAt(ctx, l, welcomeLedgerDoc{
				State:       welcomeStateClaimed,
				OwnerUserID: uid,
				ProjectID:   "proj-2",
				Takeovers:   []welcomeTakeover{{FromUserID: "admin-a", ToUserID: uid, At: t1}},
			}, t1)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, errWelcomeLedgerConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected error for %s: %v", uid, err)
			}
		}
		wg.Add(2)
		go race("admin-b", lB)
		go race("admin-c", lC)
		close(start)
		wg.Wait()

		assert.Equal(t, int32(1), wins.Load(), "exactly one racing admin must win")
		assert.Equal(t, int32(1), conflicts.Load(), "the losing admin must get conflict")

		final, err := seedSrv.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		assert.Contains(t, []string{"admin-b", "admin-c"}, final.doc.OwnerUserID)
		require.Len(t, final.doc.Takeovers, 1)
		assert.Equal(t, "admin-a", final.doc.Takeovers[0].FromUserID)
		assert.Equal(t, final.doc.OwnerUserID, final.doc.Takeovers[0].ToUserID)
	})

	t.Run("displaced owner failing preview cannot clobber new owner", func(t *testing.T) {
		resetLedger(t)
		t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
		t1 := t0.Add(welcomeClaimIdleExpiry + time.Second)

		srvA := &Server{store: cs}
		srvA.welcome.now = func() time.Time { return t0 }
		lA, err := srvA.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		_, err = srvA.transitionWelcomeLedger(ctx, lA, welcomeLedgerDoc{
			State: welcomeStateClaimed, OwnerUserID: "admin-a", ProjectID: "proj-3",
		}, "")
		require.NoError(t, err)

		// Admin B takes over after expiry (rev=1->2).
		srvB := &Server{store: cs}
		srvB.welcome.now = func() time.Time { return t1 }
		lB, err := srvB.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		require.NoError(t, srvB.saveWelcomeLedgerAt(ctx, lB, welcomeLedgerDoc{
			State:       welcomeStateClaimed,
			OwnerUserID: "admin-b",
			ProjectID:   "proj-3",
			Takeovers:   []welcomeTakeover{{FromUserID: "admin-a", ToUserID: "admin-b", At: t1}},
		}, t1))

		// Displaced Admin A's failWelcome using stale lA (rev=1) must NOT overwrite Admin B's claim.
		srvA.failWelcome(ctx, lA, "admin-a", "proj-3", "fetch failed", welcomeStateClaimed, welcomeStatePreviewed)

		final, err := srvB.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		assert.Equal(t, welcomeStateClaimed, final.doc.State, "displaced owner must not mark new owner's claim failed")
		assert.Equal(t, "admin-b", final.doc.OwnerUserID)
		require.Len(t, final.doc.Takeovers, 1)
	})

	t.Run("truncation at cap under concurrent takeover race preserves CAS and newest entry", func(t *testing.T) {
		resetLedger(t)
		t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
		t1 := t0.Add(welcomeClaimIdleExpiry + time.Second)

		seeded := make([]welcomeTakeover, welcomeMaxTakeovers)
		for i := range seeded {
			seeded[i] = welcomeTakeover{
				FromUserID: fmt.Sprintf("prev-%d", i),
				ToUserID:   fmt.Sprintf("prev-%d", i+1),
				At:         t0.Add(-time.Duration(welcomeMaxTakeovers-i) * (welcomeClaimIdleExpiry + time.Minute)),
			}
		}

		seedSrv := &Server{store: cs}
		seedSrv.welcome.now = func() time.Time { return t0 }
		l0, err := seedSrv.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		require.NoError(t, seedSrv.saveWelcomeLedgerAt(ctx, l0, welcomeLedgerDoc{
			State:       welcomeStateClaimed,
			OwnerUserID: "admin-a",
			ProjectID:   "proj-4",
			Takeovers:   seeded,
		}, t0))

		lB, err := seedSrv.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		lC, err := seedSrv.loadWelcomeLedger(ctx)
		require.NoError(t, err)

		var wins, conflicts atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		race := func(uid string, l *welcomeLedger) {
			defer wg.Done()
			srv := &Server{store: cs}
			srv.welcome.now = func() time.Time { return t1 }
			<-start
			err := srv.saveWelcomeLedgerAt(ctx, l, welcomeLedgerDoc{
				State:       welcomeStateClaimed,
				OwnerUserID: uid,
				ProjectID:   "proj-4",
				Takeovers: appendWelcomeTakeover(l.doc.Takeovers, welcomeTakeover{
					FromUserID: "admin-a",
					ToUserID:   uid,
					At:         t1,
				}),
			}, t1)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, errWelcomeLedgerConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected error for %s: %v", uid, err)
			}
		}
		wg.Add(2)
		go race("admin-b", lB)
		go race("admin-c", lC)
		close(start)
		wg.Wait()

		assert.Equal(t, int32(1), wins.Load(), "exactly one racing admin must win")
		assert.Equal(t, int32(1), conflicts.Load(), "the losing admin must get conflict")

		final, err := seedSrv.loadWelcomeLedger(ctx)
		require.NoError(t, err)
		assert.Contains(t, []string{"admin-b", "admin-c"}, final.doc.OwnerUserID)
		require.Len(t, final.doc.Takeovers, welcomeMaxTakeovers, "takeover history must stay bounded at welcomeMaxTakeovers")
		assert.Equal(t, seeded[1], final.doc.Takeovers[0], "oldest entry must be dropped, keeping the second-oldest first")
		assert.Equal(t, welcomeTakeover{
			FromUserID: "admin-a",
			ToUserID:   final.doc.OwnerUserID,
			At:         t1,
		}, final.doc.Takeovers[welcomeMaxTakeovers-1], "latest takeover must be retained at the tail")
		for i := 1; i < len(final.doc.Takeovers); i++ {
			assert.True(t, final.doc.Takeovers[i-1].At.Before(final.doc.Takeovers[i].At),
				"takeover timestamps must remain strictly ordered at index %d", i)
		}
	})
}

func TestWelcome_StaleClaimTakeover_TakeoversBounded(t *testing.T) {
	f := newWelcomeFixture(t)
	ctx := context.Background()
	f.preview()
	origProjectID := f.ledger().ProjectID
	require.NotEmpty(t, origProjectID)

	adminA, err := f.store.GetUser(ctx, DevUserID)
	require.NoError(t, err)
	adminBID := hubConfigTokenUser(t, f.store, "welcome-bound-b", store.SystemRoleSuperAdmin)
	adminB, err := f.store.GetUser(ctx, adminBID)
	require.NoError(t, err)

	// Perform welcomeMaxTakeovers+1 stale preview takeovers alternating between
	// adminB and adminA so the cap is exceeded by 1.
	expected := make([]welcomeTakeover, 0, welcomeMaxTakeovers+2)
	prevID := DevUserID
	for i := 0; i < welcomeMaxTakeovers+1; i++ {
		f.now = f.now.Add(welcomeClaimIdleExpiry + time.Second)
		nextUser := adminB
		if prevID == adminBID {
			nextUser = adminA
		}
		rec := doRequestAsUserLoopback(t, f.srv, nextUser, http.MethodPost, welcomePreviewPath, nil)
		require.Equal(t, http.StatusOK, rec.Code, "takeover %d: %s", i+1, rec.Body.String())
		expected = append(expected, welcomeTakeover{
			FromUserID: prevID,
			ToUserID:   nextUser.ID,
			At:         f.now,
		})
		prevID = nextUser.ID
	}

	led := f.ledger()
	assert.Equal(t, prevID, led.OwnerUserID, "current holder must be preserved")
	assert.Equal(t, origProjectID, led.ProjectID, "project ID must be preserved")
	require.Len(t, led.Takeovers, welcomeMaxTakeovers, "takeovers must be capped at welcomeMaxTakeovers")
	assert.Equal(t, expected[1:], led.Takeovers, "oldest takeover must be dropped while keeping the most recent N in order")
	for i := 1; i < len(led.Takeovers); i++ {
		assert.True(t, led.Takeovers[i-1].At.Before(led.Takeovers[i].At),
			"takeover timestamps must stay strictly ordered at index %d", i)
	}

	// One more stale takeover via /skip at the cap also retains the most recent N
	// including the final skip takeover.
	f.now = f.now.Add(welcomeClaimIdleExpiry + time.Second)
	skipUser := adminB
	if prevID == adminBID {
		skipUser = adminA
	}
	rec := doRequestAsUserLoopback(t, f.srv, skipUser, http.MethodPost, welcomeSkipPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	expected = append(expected, welcomeTakeover{
		FromUserID: prevID,
		ToUserID:   skipUser.ID,
		At:         f.now,
	})

	finalLed := f.ledger()
	assert.Equal(t, welcomeStateSkipped, finalLed.State)
	assert.Equal(t, skipUser.ID, finalLed.OwnerUserID)
	require.Len(t, finalLed.Takeovers, welcomeMaxTakeovers)
	assert.Equal(t, expected[2:], finalLed.Takeovers, "skip takeover at cap must drop the next oldest and keep newest")
}
