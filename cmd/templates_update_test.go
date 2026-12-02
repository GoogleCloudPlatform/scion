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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeTemplateUpdateService implements the TemplateService calls used by
// templates update and records reimport requests.
type fakeTemplateUpdateService struct {
	hubclient.TemplateService
	templates   []hubclient.Template
	listOpts    []hubclient.ListTemplatesOptions
	reimported  []string
	overrides   []string
	reimportErr map[string]error
	reimportRes map[string]*hubclient.ReimportTemplateResponse
	// deadlines records, per reimport, the time left until its deadline.
	deadlines []time.Duration
	// delay is how long each reimport takes.
	delay time.Duration
	// pageSize, when set, makes List return results in pages of this size.
	pageSize int
}

// listPage serves List results in pages, using the cursor as a start index.
func (f *fakeTemplateUpdateService) listPage(opts *hubclient.ListTemplatesOptions) (*hubclient.ListTemplatesResponse, error) {
	var all []hubclient.Template
	for _, t := range f.templates {
		if opts.Name != "" && t.Name != opts.Name && t.Slug != opts.Name {
			continue
		}
		if opts.Scope != "" && t.Scope != opts.Scope {
			continue
		}
		all = append(all, t)
	}
	start := 0
	if opts.Page.Cursor != "" {
		_, _ = fmt.Sscanf(opts.Page.Cursor, "%d", &start)
	}
	end := start + f.pageSize
	if end > len(all) {
		end = len(all)
	}
	resp := &hubclient.ListTemplatesResponse{Templates: all[start:end]}
	if end < len(all) {
		resp.Page.NextCursor = fmt.Sprintf("%d", end)
	}
	return resp, nil
}

func (f *fakeTemplateUpdateService) List(_ context.Context, opts *hubclient.ListTemplatesOptions) (*hubclient.ListTemplatesResponse, error) {
	f.listOpts = append(f.listOpts, *opts)
	if f.pageSize > 0 {
		return f.listPage(opts)
	}
	var out []hubclient.Template
	for _, t := range f.templates {
		if opts.Name != "" && t.Name != opts.Name && t.Slug != opts.Name {
			continue
		}
		if opts.Scope != "" && t.Scope != opts.Scope {
			continue
		}
		out = append(out, t)
	}
	return &hubclient.ListTemplatesResponse{Templates: out}, nil
}

func (f *fakeTemplateUpdateService) Reimport(ctx context.Context, id, sourceURL string) (*hubclient.ReimportTemplateResponse, error) {
	f.reimported = append(f.reimported, id)
	if dl, ok := ctx.Deadline(); ok {
		f.deadlines = append(f.deadlines, time.Until(dl))
	} else {
		f.deadlines = append(f.deadlines, -1)
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.overrides = append(f.overrides, sourceURL)
	if err := f.reimportErr[id]; err != nil {
		return nil, err
	}
	if res := f.reimportRes[id]; res != nil {
		return res, nil
	}
	return &hubclient.ReimportTemplateResponse{Templates: []string{id}, Count: 1}, nil
}

const ghSource = "https://github.com/acme/repo/tree/main/.scion/templates/my-template"

func TestUpdateSingleTemplate(t *testing.T) {
	t.Run("reimports from stored source", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: []hubclient.Template{
			{ID: "t1", Name: "my-template", Slug: "my-template", Scope: "global", SourceURL: ghSource},
		}}
		require.NoError(t, updateSingleTemplate(context.Background(), svc, "my-template", "", "", ""))
		assert.Equal(t, []string{"t1"}, svc.reimported)
		assert.Equal(t, []string{""}, svc.overrides)
		assert.Equal(t, "active", svc.listOpts[0].Status)
	})

	t.Run("passes url override", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: []hubclient.Template{
			{ID: "t1", Name: "my-template", Scope: "global"},
		}}
		require.NoError(t, updateSingleTemplate(context.Background(), svc, "my-template", ghSource, "", ""))
		assert.Equal(t, []string{ghSource}, svc.overrides)
	})

	t.Run("not found", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{}
		err := updateSingleTemplate(context.Background(), svc, "missing", "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
		assert.Empty(t, svc.reimported)
	})

	t.Run("no stored source", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: []hubclient.Template{
			{ID: "t1", Name: "my-template", Scope: "global"},
		}}
		err := updateSingleTemplate(context.Background(), svc, "my-template", "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no stored source URL")
		assert.Empty(t, svc.reimported)
	})

	t.Run("built-in template is refused", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: []hubclient.Template{
			{ID: "t1", Name: "default", Scope: "global", SourceURL: "builtin://scion/1.0/template/default"},
		}}
		err := updateSingleTemplate(context.Background(), svc, "default", "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be refreshed")
		assert.Empty(t, svc.reimported)
	})

	t.Run("ambiguous across scopes needs --scope", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: []hubclient.Template{
			{ID: "g", Name: "my-template", Scope: "global", SourceURL: ghSource},
			{ID: "p", Name: "my-template", Scope: "project", SourceURL: ghSource},
		}}
		err := updateSingleTemplate(context.Background(), svc, "my-template", "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--scope")
		assert.Empty(t, svc.reimported)

		require.NoError(t, updateSingleTemplate(context.Background(), svc, "my-template", "", "project", ""))
		assert.Equal(t, []string{"p"}, svc.reimported)
	})

	t.Run("hub error is returned", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{
			templates:   []hubclient.Template{{ID: "t1", Name: "my-template", Scope: "global", SourceURL: ghSource}},
			reimportErr: map[string]error{"t1": errors.New("unsupported_source")},
		}
		err := updateSingleTemplate(context.Background(), svc, "my-template", "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reimport failed")
	})
}

func TestUpdateAllTemplates(t *testing.T) {
	svc := &fakeTemplateUpdateService{
		templates: []hubclient.Template{
			{ID: "a", Name: "a", Scope: "global", SourceURL: ghSource},
			{ID: "builtin", Name: "default", Scope: "global", SourceURL: "builtin://scion/1.0/template/default"},
			{ID: "none", Name: "local", Scope: "project"},
			{ID: "b", Name: "b", Scope: "project", SourceURL: ghSource},
			{ID: "bad", Name: "bad", Scope: "user", SourceURL: ghSource},
			{ID: "gitlab", Name: "gitlab", Scope: "global", SourceURL: "https://gitlab.com/acme/repo/-/tree/main/t"},
			{ID: "other-host", Name: "other-host", Scope: "global", SourceURL: "https://example.com/acme/repo/tree/main/t"},
			{ID: "creds", Name: "creds", Scope: "global", SourceURL: "https://user:secret@github.com/acme/repo/tree/main/t"},
		},
		reimportErr: map[string]error{"bad": errors.New("boom")},
	}
	err := updateAllTemplates(context.Background(), svc, "", "", time.Minute)
	require.Error(t, err, "a failed reimport makes the command fail")
	assert.Equal(t, []string{"a", "b", "bad", "gitlab"}, svc.reimported, "templates without a refreshable SCM source URL are skipped, not attempted")
	for _, o := range svc.overrides {
		assert.Empty(t, o)
	}
}

func TestDisplaySourceURL_DropsCredentials(t *testing.T) {
	assert.Equal(t, "https://github.com/acme/repo", displaySourceURL("https://user:secret@github.com/acme/repo"))
	assert.Equal(t, ghSource, displaySourceURL(ghSource))
	assert.Equal(t, "builtin://scion/1.0/template/default", displaySourceURL("builtin://scion/1.0/template/default"))
	for _, raw := range []string{
		":s3,access_key_id=AKIA,secret_access_key=secret:bucket/path",
		"s3://key:secret@bucket/path",
		"mailto:secret",
		"not a url secret",
		"https://github.com/acme/repo?token=secret",
		"https://github.com/acme/repo#secret",
	} {
		assert.NotContains(t, displaySourceURL(raw), "secret", raw)
	}
}

func TestTemplatesUpdate_Usage(t *testing.T) {
	for name, args := range map[string][]string{
		"no name":     {},
		"all and url": {"--all", "--url", ghSource},
		"bad scope":   {"x", "--scope", "galaxy"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := templatesUpdateCmd
			require.NoError(t, cmd.Flags().Parse(args))
			defer func() {
				_ = cmd.Flags().Set("all", "false")
				_ = cmd.Flags().Set("url", "")
				_ = cmd.Flags().Set("scope", "")
			}()
			err := runTemplatesUpdate(cmd, cmd.Flags().Args())
			require.Error(t, err)
		})
	}
}

// TestUpdateAllTemplates_PerTemplateDeadline: each template's refresh gets
// its own deadline, so a slow template does not shorten the next one's.
func TestUpdateAllTemplates_PerTemplateDeadline(t *testing.T) {
	svc := &fakeTemplateUpdateService{
		templates: []hubclient.Template{
			{ID: "a", Name: "a", Scope: "global", SourceURL: ghSource},
			{ID: "b", Name: "b", Scope: "global", SourceURL: ghSource},
			{ID: "c", Name: "c", Scope: "global", SourceURL: ghSource},
		},
		delay: 150 * time.Millisecond,
	}
	per := 200 * time.Millisecond
	require.NoError(t, updateAllTemplates(context.Background(), svc, "", "", per))
	require.Len(t, svc.deadlines, 3)
	for i, left := range svc.deadlines {
		// With one shared deadline the third call would start with almost
		// nothing left (3 x 150ms > 200ms) and fail.
		assert.Greater(t, left, per/2, "reimport %d started with only %s left", i, left)
		assert.LessOrEqual(t, left, per)
	}
}

func TestTemplateSourceRefreshable(t *testing.T) {
	for raw, want := range map[string]bool{
		ghSource:                       true,
		"https://GitHub.com/acme/repo": true,
		"https://gitlab.com/acme/repo": true,
		"https://GitLab.com/grp/sub/repo/-/tree/main/.scion/templates/t":            true,
		"https://dev.azure.com/org/proj/_git/repo?path=/templates/t&version=GBmain": true,
		"https://myorg.visualstudio.com/proj/_git/repo?path=/templates/t":           true,
		"https://bitbucket.org/ws/repo/src/main/.scion/templates/t":                 true,
		"https://gitlab.com/acme/repo/-/archive/main/repo-main.tar.gz":              false,
		"https://github.com/acme/repo/archive/main.tar.gz":                          false,
		"https://bitbucket.org/ws/repo/get/main.tar.gz":                             false,
		"https://user:secret@dev.azure.com/org/proj/_git/repo?path=/templates/t":    false,
		"https://user:secret@bitbucket.org/ws/repo/src/main/templates/t":            false,
		"":                                        false,
		"builtin://scion/1.0/template/default":    false,
		"http://github.com/acme/repo":             false,
		"http://gitlab.com/acme/repo":             false,
		"https://other.github.com/acme/repo":      false,
		"https://other.gitlab.com/acme/repo":      false,
		"https://user:secret@github.com/acme/rep": false,
		"https://user:secret@gitlab.com/acme/rep": false,
		":gcs:bucket/path":                        false,
	} {
		assert.Equal(t, want, templateSourceRefreshable(raw), raw)
	}
}

func TestUpdateTemplates_CurrentProject(t *testing.T) {
	templates := []hubclient.Template{
		{ID: "g", Name: "shared", Scope: "global", SourceURL: ghSource},
		{ID: "u", Name: "mine", Scope: "user", ScopeID: "user-1", SourceURL: ghSource},
		{ID: "p1", Name: "proj", Scope: "project", ScopeID: "project-1", SourceURL: ghSource},
		{ID: "p2", Name: "proj", Scope: "project", ScopeID: "project-2", SourceURL: ghSource},
	}

	t.Run("single name resolves within the current project", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: templates}
		require.NoError(t, updateSingleTemplate(context.Background(), svc, "proj", "", "", "project-2"))
		assert.Equal(t, []string{"p2"}, svc.reimported)
	})

	t.Run("global and user templates stay visible inside a project", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: templates}
		require.NoError(t, updateSingleTemplate(context.Background(), svc, "shared", "", "", "project-1"))
		require.NoError(t, updateSingleTemplate(context.Background(), svc, "mine", "", "", "project-1"))
		assert.Equal(t, []string{"g", "u"}, svc.reimported)
	})

	t.Run("another project's template is not found", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: templates[:3]}
		err := updateSingleTemplate(context.Background(), svc, "proj", "", "", "project-2")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
		assert.Empty(t, svc.reimported)
	})

	t.Run("without a project the same name in two projects is ambiguous", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: templates}
		err := updateSingleTemplate(context.Background(), svc, "proj", "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "several projects, use --project")
		assert.Empty(t, svc.reimported)
	})

	t.Run("--all covers global, user and the current project only", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: templates}
		require.NoError(t, updateAllTemplates(context.Background(), svc, "", "project-1", time.Minute))
		assert.Equal(t, []string{"g", "u", "p1"}, svc.reimported)
	})

	t.Run("--all without a project covers every visible template", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{templates: templates}
		require.NoError(t, updateAllTemplates(context.Background(), svc, "", "", time.Minute))
		assert.Equal(t, []string{"g", "u", "p1", "p2"}, svc.reimported)
	})
}

func TestUpdateAllTemplates_JSONFailureExitsNonZero(t *testing.T) {
	prev := outputFormat
	outputFormat = "json"
	defer func() { outputFormat = prev }()

	svc := &fakeTemplateUpdateService{
		templates:   []hubclient.Template{{ID: "a", Name: "a", Scope: "global", SourceURL: ghSource}},
		reimportErr: map[string]error{"a": errors.New("boom")},
	}
	out := captureStdout(t, func() {
		err := updateAllTemplates(context.Background(), svc, "", "", time.Minute)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1 template(s) failed")
	})
	var res ActionResult
	require.NoError(t, json.Unmarshal([]byte(out), &res), out)
	assert.Equal(t, float64(1), res.Details["failed"])
	failures, isList := res.Details["failures"].([]interface{})
	require.True(t, isList, "failures detail: %v", res.Details["failures"])
	require.Len(t, failures, 1)
	f := failures[0].(map[string]interface{})
	assert.Equal(t, "a", f["id"])
	assert.Equal(t, "a", f["name"])
	assert.Equal(t, "global", f["scope"])
	assert.Equal(t, "boom", f["reason"])

	ok := &fakeTemplateUpdateService{
		templates: []hubclient.Template{{ID: "a", Name: "a", Scope: "global", SourceURL: ghSource}},
	}
	require.NoError(t, updateAllTemplates(context.Background(), ok, "", "", time.Minute))
}

func TestUpdateSingleTemplate_ReadsAllPages(t *testing.T) {
	templates := []hubclient.Template{
		{ID: "p1", Name: "proj", Scope: "project", ScopeID: "project-1", SourceURL: ghSource},
		{ID: "p2", Name: "proj", Scope: "project", ScopeID: "project-2", SourceURL: ghSource},
		{ID: "p3", Name: "proj", Scope: "project", ScopeID: "project-3", SourceURL: ghSource},
	}
	svc := &fakeTemplateUpdateService{templates: templates, pageSize: 1}
	require.NoError(t, updateSingleTemplate(context.Background(), svc, "proj", "", "", "project-3"))
	assert.Equal(t, []string{"p3"}, svc.reimported, "a match on a later page is found")

	svc = &fakeTemplateUpdateService{templates: templates, pageSize: 1}
	err := updateSingleTemplate(context.Background(), svc, "proj", "", "", "")
	require.Error(t, err, "matches spread over several pages are still seen as ambiguous")
	assert.Contains(t, err.Error(), "several projects")
}

func TestUpdateSingleTemplate_AmbiguityMessageIsScopeCorrect(t *testing.T) {
	svc := &fakeTemplateUpdateService{templates: []hubclient.Template{
		{ID: "u1", Name: "mine", Scope: "user", ScopeID: "user-1", SourceURL: ghSource},
		{ID: "u2", Name: "mine", Scope: "user", ScopeID: "user-2", SourceURL: ghSource},
	}}
	err := updateSingleTemplate(context.Background(), svc, "mine", "", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "several user templates")
	assert.NotContains(t, err.Error(), "--project")
	assert.Empty(t, svc.reimported)
}

func TestUpdateSingleTemplate_DisplaysSchemelessOverride(t *testing.T) {
	newSvc := func() *fakeTemplateUpdateService {
		return &fakeTemplateUpdateService{templates: []hubclient.Template{
			{ID: "t1", Name: "my-template", Scope: "global", SourceURL: ghSource},
		}}
	}

	svc := newSvc()
	out := captureStdout(t, func() {
		require.NoError(t, updateSingleTemplate(context.Background(), svc, "my-template", "github.com/acme/repo/tree/main/t", "", ""))
	})
	assert.Contains(t, out, "from https://github.com/acme/repo/tree/main/t...")
	assert.NotContains(t, out, "non-web source")
	assert.Equal(t, []string{"github.com/acme/repo/tree/main/t"}, svc.overrides, "the override is sent as given")

	svc = newSvc()
	out = captureStdout(t, func() {
		require.NoError(t, updateSingleTemplate(context.Background(), svc, "my-template", "user:secret@github.com/acme/repo/tree/main/t", "", ""))
	})
	assert.Contains(t, out, "from https://github.com/acme/repo/tree/main/t...")
	assert.NotContains(t, out, "secret")
}

func TestUpdateSingleTemplate_NotRefreshed(t *testing.T) {
	const sha = "abcdef0123456789abcdef0123456789abcdef01"
	keptResp := &hubclient.ReimportTemplateResponse{
		Templates:         []string{},
		Count:             0,
		Status:            hubclient.ReimportStatusNotRefreshed,
		Reason:            "not refreshed, keeping abcdef0 (GitHub rate limit exceeded; retry later)",
		KeptCommit:        sha,
		RetryAfterSeconds: 45,
	}

	t.Run("human output exits zero and prints kept commit", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{
			templates:   []hubclient.Template{{ID: "t1", Name: "my-template", Scope: "global", SourceURL: ghSource}},
			reimportRes: map[string]*hubclient.ReimportTemplateResponse{"t1": keptResp},
		}
		out := captureStdout(t, func() {
			require.NoError(t, updateSingleTemplate(context.Background(), svc, "my-template", "", "", ""))
		})
		assert.Contains(t, out, "not refreshed, keeping abcdef0")
		assert.NotContains(t, out, "Updated 0 template(s)")
	})

	t.Run("json output exits zero with warn status and details", func(t *testing.T) {
		prev := outputFormat
		outputFormat = "json"
		defer func() { outputFormat = prev }()

		svc := &fakeTemplateUpdateService{
			templates:   []hubclient.Template{{ID: "t1", Name: "my-template", Scope: "global", SourceURL: ghSource}},
			reimportRes: map[string]*hubclient.ReimportTemplateResponse{"t1": keptResp},
		}
		out := captureStdout(t, func() {
			require.NoError(t, updateSingleTemplate(context.Background(), svc, "my-template", "", "", ""))
		})
		var res ActionResult
		require.NoError(t, json.Unmarshal([]byte(out), &res), out)
		assert.Equal(t, "warn", res.Status)
		assert.Contains(t, res.Message, "not refreshed, keeping abcdef0")
		assert.Equal(t, hubclient.ReimportStatusNotRefreshed, res.Details["status"])
		assert.Equal(t, sha, res.Details["keptCommit"])
		assert.Equal(t, float64(45), res.Details["retryAfterSeconds"])
		assert.Equal(t, float64(0), res.Details["count"])
	})
}

func TestUpdateAllTemplates_NotRefreshed(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	keptResp := &hubclient.ReimportTemplateResponse{
		Templates:         []string{},
		Count:             0,
		Status:            hubclient.ReimportStatusNotRefreshed,
		Reason:            "not refreshed, keeping 1111111 (GitHub rate limit exceeded; retry later)",
		KeptCommit:        sha,
		RetryAfterSeconds: 30,
	}

	t.Run("human output exits zero and reports kept separately from failed", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{
			templates: []hubclient.Template{
				{ID: "a", Name: "a", Scope: "global", SourceURL: ghSource},
				{ID: "b", Name: "b", Scope: "project", SourceURL: ghSource},
			},
			reimportRes: map[string]*hubclient.ReimportTemplateResponse{"b": keptResp},
		}
		out := captureStdout(t, func() {
			require.NoError(t, updateAllTemplates(context.Background(), svc, "", "", time.Minute))
		})
		assert.Contains(t, out, "not refreshed, keeping 1111111")
		assert.Contains(t, out, "Updated 1, not refreshed 1 (rate limited), skipped 0 (no refreshable source URL), failed 0")
	})

	t.Run("json output exits zero with distinct notRefreshed count", func(t *testing.T) {
		prev := outputFormat
		outputFormat = "json"
		defer func() { outputFormat = prev }()

		svc := &fakeTemplateUpdateService{
			templates: []hubclient.Template{
				{ID: "a", Name: "a", Scope: "global", SourceURL: ghSource},
				{ID: "b", Name: "b", Scope: "project", SourceURL: ghSource},
			},
			reimportRes: map[string]*hubclient.ReimportTemplateResponse{"b": keptResp},
		}
		out := captureStdout(t, func() {
			require.NoError(t, updateAllTemplates(context.Background(), svc, "", "", time.Minute))
		})
		var res ActionResult
		require.NoError(t, json.Unmarshal([]byte(out), &res), out)
		assert.Equal(t, "warn", res.Status)
		assert.Equal(t, float64(1), res.Details["updated"])
		assert.Equal(t, float64(1), res.Details["notRefreshed"])
		assert.Equal(t, float64(0), res.Details["failed"])
		items, ok := res.Details["notRefreshedItems"].([]interface{})
		require.True(t, ok, "notRefreshedItems: %v", res.Details["notRefreshedItems"])
		require.Len(t, items, 1)
		item := items[0].(map[string]interface{})
		assert.Equal(t, "b", item["id"])
		assert.Equal(t, sha, item["keptCommit"])
		assert.Equal(t, float64(30), item["retryAfterSeconds"])
	})

	t.Run("hard failure alongside kept still exits non-zero", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{
			templates: []hubclient.Template{
				{ID: "b", Name: "b", Scope: "project", SourceURL: ghSource},
				{ID: "bad", Name: "bad", Scope: "global", SourceURL: ghSource},
			},
			reimportRes: map[string]*hubclient.ReimportTemplateResponse{"b": keptResp},
			reimportErr: map[string]error{"bad": errors.New("boom")},
		}
		err := updateAllTemplates(context.Background(), svc, "", "", time.Minute)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1 template(s) failed")
	})
}

func TestUpdateAllTemplates_UnsupportedSourceCountedAsSkipped(t *testing.T) {
	const (
		ghSource    = "https://github.com/acme/repo/tree/main/templates/a"
		ghBadSource = "https://github.com/acme/repo/tree/main/templates/bad?x=1"
		glSource    = "https://gitlab.com/grp/proj/-/tree/main/templates/b"
	)

	t.Run("non-GitHub unsupported_source is skipped", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{
			templates: []hubclient.Template{
				{ID: "a", Name: "a", Scope: "project", SourceURL: ghSource},
				{ID: "b", Name: "b", Scope: "project", SourceURL: glSource},
			},
			reimportErr: map[string]error{
				"b": &apiclient.APIError{
					StatusCode: 400,
					Code:       "unsupported_source",
					Message:    "refreshing from source is only supported for templates imported from a GitHub folder URL",
				},
			},
		}

		origJSON := outputFormat
		outputFormat = "json"
		t.Cleanup(func() { outputFormat = origJSON })

		out := captureStdout(t, func() {
			err := updateAllTemplates(context.Background(), svc, "", "", time.Minute)
			require.NoError(t, err)
		})

		var res ActionResult
		require.NoError(t, json.Unmarshal([]byte(out), &res))
		assert.Equal(t, "success", res.Status)
		assert.Equal(t, float64(1), res.Details["updated"])
		assert.Equal(t, float64(1), res.Details["skipped"])
		assert.Equal(t, float64(0), res.Details["failed"])
		assert.Contains(t, res.Message, "Updated 1, skipped 1 (no refreshable source URL), failed 0")
	})

	t.Run("GitHub unsupported_source remains a failure", func(t *testing.T) {
		svc := &fakeTemplateUpdateService{
			templates: []hubclient.Template{
				{ID: "a", Name: "a", Scope: "project", SourceURL: ghSource},
				{ID: "bad", Name: "bad", Scope: "project", SourceURL: ghBadSource},
			},
			reimportErr: map[string]error{
				"bad": &apiclient.APIError{
					StatusCode: 400,
					Code:       "unsupported_source",
					Message:    "refreshing from source is only supported for templates imported from a GitHub folder URL",
				},
			},
		}

		origJSON := outputFormat
		outputFormat = "json"
		t.Cleanup(func() { outputFormat = origJSON })

		var runErr error
		out := captureStdout(t, func() {
			runErr = updateAllTemplates(context.Background(), svc, "", "", time.Minute)
		})
		require.Error(t, runErr)
		assert.Contains(t, runErr.Error(), "1 template(s) failed")

		var res ActionResult
		require.NoError(t, json.Unmarshal([]byte(out), &res))
		assert.Equal(t, "warn", res.Status)
		assert.Equal(t, float64(1), res.Details["updated"])
		assert.Equal(t, float64(0), res.Details["skipped"])
		assert.Equal(t, float64(1), res.Details["failed"])
	})
}
