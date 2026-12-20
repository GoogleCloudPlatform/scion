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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeHubSkillsServer struct {
	system      []api.SkillReference
	userDefined []api.SkillReference
	status      int
	errBody     string
	methods     []string
}

func newFakeHubSkillsServer(t *testing.T, system, userDefined []api.SkillReference) (*fakeHubSkillsServer, hubclient.AdminSettingsService) {
	t.Helper()
	f := &fakeHubSkillsServer{
		system:      append([]api.SkillReference(nil), system...),
		userDefined: append([]api.SkillReference(nil), userDefined...),
	}
	if f.system == nil {
		f.system = []api.SkillReference{}
	}
	if f.userDefined == nil {
		f.userDefined = []api.SkillReference{}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.methods = append(f.methods, r.Method)
		w.Header().Set("Content-Type", "application/json")
		if f.status >= 400 {
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.errBody)
			return
		}
		assert.Equal(t, "/api/v1/hub/settings/injected-skills", r.URL.Path)
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(api.HubSkillInjectionSetting{
				System:      f.system,
				UserDefined: f.userDefined,
			})
		case http.MethodPut:
			var body struct {
				UserDefined []api.SkillReference `json:"user_defined"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if body.UserDefined == nil {
				body.UserDefined = []api.SkillReference{}
			}
			f.userDefined = body.UserDefined
			_ = json.NewEncoder(w).Encode(api.HubSkillInjectionSetting{
				System:      f.system,
				UserDefined: f.userDefined,
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	return f, c.AdminSettings()
}

func TestConfigHubSkills_List(t *testing.T) {
	t.Run("text table with system and user_defined", func(t *testing.T) {
		withOutputFormat(t, "")
		_, svc := newFakeHubSkillsServer(t,
			[]api.SkillReference{{URI: "skill://scion-core"}},
			[]api.SkillReference{{URI: "skill://org-rules", As: "rules", Optional: true}},
		)
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubSkillsList(context.Background(), svc, &out, &errw))
		assert.Contains(t, out.String(), "SOURCE")
		assert.Contains(t, out.String(), "system")
		assert.Contains(t, out.String(), "skill://scion-core")
		assert.Contains(t, out.String(), "user_defined")
		assert.Contains(t, out.String(), "skill://org-rules")
		assert.Contains(t, out.String(), "rules")
	})

	t.Run("text empty", func(t *testing.T) {
		withOutputFormat(t, "")
		_, svc := newFakeHubSkillsServer(t, nil, nil)
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubSkillsList(context.Background(), svc, &out, &errw))
		assert.Contains(t, out.String(), "No hub injected skills configured.")
	})

	t.Run("json", func(t *testing.T) {
		withOutputFormat(t, "json")
		_, svc := newFakeHubSkillsServer(t,
			[]api.SkillReference{{URI: "skill://scion-core"}},
			[]api.SkillReference{{URI: "skill://org-rules"}},
		)
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubSkillsList(context.Background(), svc, &out, &errw))
		var got api.HubSkillInjectionSetting
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		require.Len(t, got.System, 1)
		require.Len(t, got.UserDefined, 1)
	})
}

func TestConfigHubSkills_Add(t *testing.T) {
	t.Run("appends and preserves system and existing entries", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t,
			[]api.SkillReference{{URI: "skill://scion-core"}},
			[]api.SkillReference{{URI: "skill://existing"}},
		)
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubSkillsAdd(context.Background(), svc, &out, &errw, "skill://new-skill", "alias", true))
		assert.Equal(t, []string{http.MethodGet, http.MethodPut}, f.methods)
		require.Len(t, f.userDefined, 2)
		assert.Equal(t, api.SkillReference{URI: "skill://new-skill", As: "alias", Optional: true}, f.userDefined[1])
		assert.Contains(t, out.String(), "Added hub injected skill: skill://new-skill")
	})

	t.Run("rejects duplicate URI", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t, nil, []api.SkillReference{{URI: "skill://existing"}})
		var out, errw bytes.Buffer
		err := runConfigHubSkillsAdd(context.Background(), svc, &out, &errw, "skill://existing", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already in hub user_defined injected skills")
		assert.Equal(t, []string{http.MethodGet}, f.methods, "must not PUT on duplicate")
	})

	t.Run("rejects duplicate system skill", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t, []api.SkillReference{{URI: "skill://scion-core"}}, nil)
		var out, errw bytes.Buffer
		err := runConfigHubSkillsAdd(context.Background(), svc, &out, &errw, "skill://scion-core", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already present in hub system injected skills")
		assert.Equal(t, []string{http.MethodGet}, f.methods, "must not PUT when already a system skill")
	})

	t.Run("rejects invalid URI before calling Hub", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t, nil, nil)
		var out, errw bytes.Buffer
		err := runConfigHubSkillsAdd(context.Background(), svc, &out, &errw, "ftp://invalid/skill", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid skill URI")
		assert.Empty(t, f.methods)
	})
}

func TestConfigHubSkills_Remove(t *testing.T) {
	t.Run("removes matching user_defined entry", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t,
			[]api.SkillReference{{URI: "skill://scion-core"}},
			[]api.SkillReference{{URI: "skill://a"}, {URI: "skill://b"}},
		)
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubSkillsRemove(context.Background(), svc, &out, &errw, "skill://a"))
		assert.Equal(t, []string{http.MethodGet, http.MethodPut}, f.methods)
		require.Len(t, f.userDefined, 1)
		assert.Equal(t, "skill://b", f.userDefined[0].URI)
	})

	t.Run("refuses read-only system skill", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t,
			[]api.SkillReference{{URI: "skill://scion-core"}},
			nil,
		)
		var out, errw bytes.Buffer
		err := runConfigHubSkillsRemove(context.Background(), svc, &out, &errw, "skill://scion-core")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read-only system skill")
		assert.Equal(t, []string{http.MethodGet}, f.methods)
	})

	t.Run("returns not found for unknown URI", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t, nil, nil)
		var out, errw bytes.Buffer
		err := runConfigHubSkillsRemove(context.Background(), svc, &out, &errw, "skill://missing")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
		assert.Equal(t, []string{http.MethodGet}, f.methods)
	})
}

func TestConfigHubSkills_SetAndInputParsing(t *testing.T) {
	t.Run("positional args", func(t *testing.T) {
		var errw bytes.Buffer
		refs, err := parseHubSkillsSetInput([]string{"skill://a", "skill://b"}, "", false, strings.NewReader(""), &errw)
		require.NoError(t, err)
		assert.Equal(t, []api.SkillReference{{URI: "skill://a"}, {URI: "skill://b"}}, refs)
	})

	t.Run("clear returns empty slice", func(t *testing.T) {
		var errw bytes.Buffer
		refs, err := parseHubSkillsSetInput(nil, "", true, strings.NewReader(""), &errw)
		require.NoError(t, err)
		assert.NotNil(t, refs)
		assert.Empty(t, refs)
	})

	t.Run("yaml list from file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "skills.yaml")
		require.NoError(t, os.WriteFile(p, []byte("- uri: skill://a\n  as: alpha\n  optional: true\n"), 0o600))
		var errw bytes.Buffer
		refs, err := parseHubSkillsSetInput(nil, p, false, strings.NewReader(""), &errw)
		require.NoError(t, err)
		assert.Equal(t, []api.SkillReference{{URI: "skill://a", As: "alpha", Optional: true}}, refs)
	})

	t.Run("json object with user_defined from stdin", func(t *testing.T) {
		var errw bytes.Buffer
		in := strings.NewReader(`{"system":[{"uri":"skill://sys"}],"user_defined":[{"uri":"skill://u1","as":"u"}]}`)
		refs, err := parseHubSkillsSetInput(nil, "-", false, in, &errw)
		require.NoError(t, err)
		assert.Equal(t, []api.SkillReference{{URI: "skill://u1", As: "u"}}, refs)
	})

	t.Run("rejects mapping without user_defined key", func(t *testing.T) {
		var errw bytes.Buffer
		_, err := parseHubSkillsSetInput(nil, "-", false, strings.NewReader(`{"skills":[{"uri":"skill://u1"}]}`), &errw)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "user_defined")
	})

	t.Run("rejects no input or conflicting inputs", func(t *testing.T) {
		var errw bytes.Buffer
		_, err := parseHubSkillsSetInput(nil, "", false, strings.NewReader(""), &errw)
		require.Error(t, err)
		_, err = parseHubSkillsSetInput([]string{"skill://a"}, "", true, strings.NewReader(""), &errw)
		require.Error(t, err)
	})

	t.Run("rejects duplicate URIs", func(t *testing.T) {
		var errw bytes.Buffer
		_, err := parseHubSkillsSetInput([]string{"skill://a", "skill://a"}, "", false, strings.NewReader(""), &errw)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate")
	})

	t.Run("set replaces list via PUT", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t,
			[]api.SkillReference{{URI: "skill://scion-core"}},
			[]api.SkillReference{{URI: "skill://old"}},
		)
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubSkillsSet(context.Background(), svc, &out, &errw, []api.SkillReference{
			{URI: "skill://new1"},
			{URI: "skill://new2", Optional: true},
		}))
		assert.Equal(t, []string{http.MethodPut}, f.methods)
		require.Len(t, f.userDefined, 2)
		assert.Contains(t, out.String(), "2 entries")
	})

	t.Run("set clear prints cleared message", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeHubSkillsServer(t, nil, []api.SkillReference{{URI: "skill://old"}})
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubSkillsSet(context.Background(), svc, &out, &errw, []api.SkillReference{}))
		assert.Empty(t, f.userDefined)
		assert.Contains(t, out.String(), "Cleared hub user_defined injected skills.")
	})
}

type nilHubSkillsService struct {
	hubclient.AdminSettingsService
}

func (nilHubSkillsService) GetHubInjectedSkills(context.Context) (*api.HubSkillInjectionSetting, error) {
	return nil, nil
}

func (nilHubSkillsService) UpdateHubInjectedSkills(context.Context, []api.SkillReference) (*api.HubSkillInjectionSetting, error) {
	return nil, nil
}

func TestConfigHubSkills_NilResponses(t *testing.T) {
	withOutputFormat(t, "")
	svc := nilHubSkillsService{}
	var out, errw bytes.Buffer

	err := writeHubInjectedSkills(&out, "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty injected skills setting")

	err = runConfigHubSkillsAdd(context.Background(), svc, &out, &errw, "skill://a", "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty injected skills setting")

	err = runConfigHubSkillsRemove(context.Background(), svc, &out, &errw, "skill://a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty injected skills setting")

	err = runConfigHubSkillsSet(context.Background(), svc, &out, &errw, []api.SkillReference{{URI: "skill://a"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty injected skills setting")
}
