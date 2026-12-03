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
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseProjectNotifyFilter(t *testing.T) {
	cases := map[string]struct {
		raw     string
		want    projectNotifyFilter
		wantErr bool
	}{
		"empty":      {raw: "", want: nil},
		"whitespace": {raw: "  ", want: nil},
		"normalised": {
			raw: `{"Alpha": ["completed", " WAITING_FOR_INPUT ", ""], "proj-9": ["STALLED"]}`,
			want: projectNotifyFilter{
				"alpha":  {"COMPLETED": true, "WAITING_FOR_INPUT": true},
				"proj-9": {"STALLED": true},
			},
		},
		"empty list mutes the project": {
			raw:  `{"alpha": []}`,
			want: projectNotifyFilter{"alpha": {}},
		},
		"blank project is ignored": {
			raw:  `{" ": ["COMPLETED"]}`,
			want: projectNotifyFilter{},
		},
		"not json":        {raw: "alpha=COMPLETED", wantErr: true},
		"wrong json type": {raw: `{"alpha": "COMPLETED"}`, wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := parseProjectNotifyFilter(tc.raw)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), configKeyProjectNotifyStatuses)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestProjectNotifyFilter_StatusesFor(t *testing.T) {
	f, err := parseProjectNotifyFilter(`{"alpha": ["COMPLETED"], "proj-9": ["STALLED"]}`)
	require.NoError(t, err)

	got, ok := f.statusesFor("Alpha", "proj-1")
	require.True(t, ok, "the slug matches case-insensitively")
	assert.Equal(t, map[string]bool{"COMPLETED": true}, got)

	got, ok = f.statusesFor("", "proj-9")
	require.True(t, ok, "the project ID is used when the slug is unknown")
	assert.Equal(t, map[string]bool{"STALLED": true}, got)

	_, ok = f.statusesFor("beta", "proj-2")
	assert.False(t, ok, "an unlisted project is not filtered")
}

func TestV2_Configure_ProjectNotifyStatuses(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := NewV2(slog.Default())
	defer b.Close()
	cfg := map[string]string{
		"bot_token":                    "test-token",
		"api_base_url":                 tgSrv.srv.URL,
		"db_path":                      filepath.Join(t.TempDir(), "test.db"),
		configKeyProjectNotifyStatuses: `{"alpha": ["COMPLETED"]}`,
	}
	require.NoError(t, b.Configure(cfg))
	assert.Equal(t, projectNotifyFilter{"alpha": {"COMPLETED": true}}, b.notifyFilter)

	delete(cfg, configKeyProjectNotifyStatuses)
	require.NoError(t, b.Configure(cfg))
	assert.Nil(t, b.notifyFilter, "removing the key on reconfigure sends every status again")
}

func TestV2_Configure_InvalidProjectNotifyStatuses(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := NewV2(slog.Default())
	defer b.Close()
	err := b.Configure(map[string]string{
		"bot_token":                    "test-token",
		"api_base_url":                 tgSrv.srv.URL,
		"db_path":                      filepath.Join(t.TempDir(), "test.db"),
		configKeyProjectNotifyStatuses: "alpha=COMPLETED",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid "+configKeyProjectNotifyStatuses)
}

func TestV2_Publish_ProjectNotifyFilter(t *testing.T) {
	b, tgSrv, hub, principal := newDMScopeBroker(t)
	var logBuf bytes.Buffer
	b.log = slog.New(slog.NewTextHandler(&logBuf, nil))
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}, {ID: "proj-2", Slug: "beta"}}}
	b.projectSlugMap = map[string]string{"proj-1": "alpha", "proj-2": "beta"}
	var err error
	b.notifyFilter, err = parseProjectNotifyFilter(`{"alpha": ["COMPLETED", "WAITING_FOR_INPUT"]}`)
	require.NoError(t, err)
	ctx := context.Background()
	to := "user:alice@example.com"

	stalled := stateChangeFor(to)
	stalled.Status = "STALLED"
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.coder.messages", stalled))
	assert.Empty(t, tgSrv.getSentMessages(), "a status the project did not enable is not sent")
	assert.Contains(t, logBuf.String(), "Notification not sent to Telegram")
	assert.Contains(t, logBuf.String(), "status=STALLED")

	completed := stateChangeFor(to)
	completed.Status = "COMPLETED"
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.coder.messages", completed))
	require.Len(t, tgSrv.getSentMessages(), 1)

	question := inputNeededFor(to)
	question.Status = "WAITING_FOR_INPUT"
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.coder.messages", question))
	require.Len(t, tgSrv.getSentMessages(), 2)

	other := stateChangeFor(to)
	other.Status = "STALLED"
	require.NoError(t, b.Publish(ctx, "scion.project.proj-2.agent.coder.messages", other))
	assert.Len(t, tgSrv.getSentMessages(), 3, "a project that is not listed keeps every status")
}

func TestV2_Publish_ProjectNotifyFilter_ByProjectID(t *testing.T) {
	b, tgSrv, hub, principal := newDMScopeBroker(t)
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	b.notifyFilter = projectNotifyFilter{"proj-1": {"COMPLETED": true}}
	ctx := context.Background()

	stalled := stateChangeFor("user:alice@example.com")
	stalled.Status = "STALLED"
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.coder.messages", stalled))
	assert.Empty(t, tgSrv.getSentMessages(), "the filter matches the project ID when no slug is known")

	completed := stateChangeFor("user:alice@example.com")
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.coder.messages", completed))
	assert.Len(t, tgSrv.getSentMessages(), 1, "status matching is case-insensitive")
}
