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
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// projectListGoldenEnv names the variable that makes golden tests update their
// golden files instead of comparing against them. It is a SCION_TEST_* variable
// because the cmd tests' TestMain clears every other SCION_* variable.
const projectListGoldenEnv = "SCION_TEST_UPDATE_GOLDEN"

// collapseColumns turns the columns of a table line into "|"-separated
// fields: a run of two or more spaces is one separator.
func collapseColumns(line string) string {
	return regexp.MustCompile(` {2,}`).ReplaceAllString(line, "|")
}

// setupProjectListTest prepares a known-project list on hub prod (the
// selected project foo, used two minutes ago, with a recorded local path,
// and web from a listing).
func setupProjectListTest(t *testing.T) (now time.Time) {
	t.Helper()
	setupRegistryTest(t)
	writeHomeGlobalSettings(t, "")
	now = time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	t.Cleanup(clitime.SetNow(func() time.Time { return now }))
	home := os.Getenv("HOME")
	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		if err := c.AddHub("prod", ctxTestHub); err != nil {
			return err
		}
		if err := c.SelectProject("prod", config.KnownProject{
			ID: "p-foo", Slug: "foo", Name: "Foo",
			LocalPath: filepath.Join(home, "src", "foo"),
		}, now.Add(-2*time.Minute)); err != nil {
			return err
		}
		c.ReplaceRefreshed("prod", []config.KnownProject{{ID: "p-web", Slug: "web", Name: "Web frontend"}}, now)
		return nil
	}))
	return now
}

// The default list renders the known projects from ~/.scion/context.yaml.
func TestProjectList_KnownProjects(t *testing.T) {
	now := setupProjectListTest(t)

	for _, args := range [][]string{{"project", "list"}, {"projects", "list"}} {
		stdout, _, err := runScion(t, args...)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
		require.Len(t, lines, 3, stdout)
		assert.Equal(t, "CURRENT  HUB   PROJECT  NAME          LOCAL PATH  LAST USED", lines[0])
		var rows []string
		for _, l := range lines[1:] {
			rows = append(rows, collapseColumns(l))
		}
		assert.Equal(t, []string{
			"*|prod|foo|Foo|~/src/foo|2m ago",
			"|prod|web|Web frontend|-|-",
		}, rows)
	}

	stdout, _, err := runScion(t, "project", "list", "--format", "json")
	require.NoError(t, err)
	var got []map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
	home := os.Getenv("HOME")
	prod := map[string]interface{}{"name": "prod", "endpoint": ctxTestHub}
	assert.Equal(t, []map[string]interface{}{
		{"current": true, "hub": prod, "id": "p-foo", "slug": "foo", "name": "Foo",
			"local_path": filepath.Join(home, "src", "foo"), "last_used": now.Add(-2 * time.Minute).Format(time.RFC3339), "source": "use"},
		{"current": false, "hub": prod, "id": "p-web", "slug": "web", "name": "Web frontend",
			"local_path": "", "last_used": nil, "source": "refresh"},
	}, got)
}

// --hub shows only that hub's projects, by nickname or URL.
func TestProjectList_HubFilter(t *testing.T) {
	setupProjectListTest(t)
	for _, hub := range []string{"prod", ctxTestHub + "/"} {
		stdout, _, err := runScion(t, "project", "list", "--hub", hub, "--format", "json")
		require.NoError(t, err)
		var got []map[string]interface{}
		require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
		var slugs []string
		for _, r := range got {
			slugs = append(slugs, r["slug"].(string))
		}
		assert.Equal(t, []string{"foo", "web"}, slugs, "--hub %s", hub)
	}

	stdout, _, err := runScion(t, "project", "list", "--hub", "https://other.example.com")
	require.NoError(t, err)
	assert.Equal(t, "No projects known on hub 'https://other.example.com'. Run 'scion project list --refresh --hub https://other.example.com' to fetch its projects.\n", stdout)
}

// --refresh replaces each listed hub's refresh entries and keeps the
// selected and linked ones; a hub that does not answer keeps its cached
// entries and is named in a warning.
func TestProjectList_RefreshReplacesOnlyRefreshEntries(t *testing.T) {
	setupRegistryTest(t)
	writeHomeGlobalSettings(t, "")
	prod := newFakeProjectHub(t,
		hubclient.Project{ID: "p-web", Slug: "web", Name: "Web v2"},
		hubclient.Project{ID: "p-api", Slug: "api", Name: "API"},
		hubclient.Project{ID: "p-lnk", Slug: "lnk", Name: "Linked"},
	)
	staging := newFakeProjectHub(t)
	before := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		if err := c.AddHub("prod", prod.URL()); err != nil {
			return err
		}
		if err := c.AddHub("staging", staging.URL()); err != nil {
			return err
		}
		c.Projects = []config.KnownProject{
			{Hub: "prod", ID: "p-foo", Slug: "foo", Source: config.KnownProjectSourceUse},
			{Hub: "prod", ID: "p-old", Slug: "old", Source: config.KnownProjectSourceRefresh},
			{Hub: "prod", ID: "p-web", Slug: "web", Name: "Web", Source: config.KnownProjectSourceRefresh},
			{Hub: "prod", ID: "p-lnk", Slug: "lnk", Source: config.KnownProjectSourceLink, LocalPath: "/src/lnk"},
			{Hub: "staging", ID: "s-x", Slug: "x", Source: config.KnownProjectSourceRefresh},
		}
		c.Refreshed = map[string]time.Time{"staging": before}
		return nil
	}))
	storeTestLogin(t, prod.URL())
	storeTestLogin(t, staging.URL())
	staging.srv.Close()

	_, stderr, err := runScion(t, "project", "list", "--refresh")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Warning: not refreshed: staging: unreachable: ")
	assert.Equal(t, int32(3), prod.lists.Load(), "three pages")

	c := readTestContext(t)
	assert.Equal(t, []config.KnownProject{
		{Hub: "prod", ID: "p-foo", Slug: "foo", Source: config.KnownProjectSourceUse},
		{Hub: "prod", ID: "p-lnk", Slug: "lnk", Name: "Linked", Source: config.KnownProjectSourceLink, LocalPath: "/src/lnk"},
		{Hub: "staging", ID: "s-x", Slug: "x", Source: config.KnownProjectSourceRefresh},
		{Hub: "prod", ID: "p-web", Slug: "web", Name: "Web v2", Source: config.KnownProjectSourceRefresh},
		{Hub: "prod", ID: "p-api", Slug: "api", Name: "API", Source: config.KnownProjectSourceRefresh},
	}, c.Projects)
	assert.False(t, c.Refreshed["prod"].IsZero())
	assert.True(t, c.Refreshed["staging"].Equal(before), "the unreachable hub keeps its refresh time")
}

// --refresh --hub lists only that hub; a hub without a login is skipped
// with a warning.
func TestProjectList_RefreshOneHubAndNotLoggedIn(t *testing.T) {
	prod, staging := setupTwoHubs(t)
	_, _, err := runScion(t, "project", "list", "--refresh", "--hub", "prod")
	require.NoError(t, err)
	assert.Positive(t, prod.lists.Load())
	assert.Zero(t, staging.calls())

	other := newFakeProjectHub(t)
	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		return c.AddHub("other", other.URL())
	}))
	_, stderr, err := runScion(t, "project", "list", "--refresh")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Warning: not refreshed: other: not logged in")
	assert.Zero(t, other.calls())

	_, _, err = runScion(t, "project", "list", "--refresh", "--hub", "https://unknown.example.com")
	require.EqualError(t, err, "hub https://unknown.example.com is not in the hub list; add it with 'scion hub add <name> https://unknown.example.com' to refresh its projects")
}

// --refresh leaves the hubs' global projects out of the known-project
// list and of the list across hubs.
func TestProjectList_RefreshLeavesOutHubGlobalProject(t *testing.T) {
	prod, staging := setupTwoHubs(t)
	prod.setProjects(prodFoo, hubGlobalProject("p-global"))
	staging.setProjects(hubGlobalProject("s-global"), stagingFoo)

	stdout, _, err := runScion(t, "project", "list", "--refresh", "--format", "json")
	require.NoError(t, err)
	var got []map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
	var ids []string
	for _, r := range got {
		if r["hub"] != nil { // rows of directories on this machine have no hub
			ids = append(ids, r["id"].(string))
		}
	}
	assert.ElementsMatch(t, []string{"p-foo", "s-foo"}, ids, stdout)
	var known []string
	for _, p := range readTestContext(t).Projects {
		known = append(known, p.ID)
	}
	assert.ElementsMatch(t, []string{"p-foo", "s-foo"}, known)
}

// A hub that refuses the credential during --refresh is named as such.
func TestProjectList_RefreshNamesRefusedHub(t *testing.T) {
	prod, staging := setupTwoHubs(t)
	prod.refuse.Store(true)
	_, stderr, err := runScion(t, "project", "list", "--refresh")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Warning: not refreshed: prod: login refused")
	assert.NotEmpty(t, prod.authHeaders(), "the refusing hub was asked")
	assert.Positive(t, staging.lists.Load())
}
