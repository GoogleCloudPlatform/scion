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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestFormatBrokerTargetCell(t *testing.T) {
	cases := []struct {
		name   string
		broker hubclient.RuntimeBroker
		want   string
	}{
		{
			name: "flat docker without display name",
			broker: hubclient.RuntimeBroker{
				RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-1", Type: "docker"},
			},
			want: "docker",
		},
		{
			name: "flat docker with display name",
			broker: hubclient.RuntimeBroker{
				RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-1", Type: "docker", DisplayName: "Workstation"},
			},
			want: "docker / Workstation",
		},
		{
			name: "flat kubernetes with display name and reported namespace",
			broker: hubclient.RuntimeBroker{
				RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-2", Type: "kubernetes", DisplayName: "Cluster A"},
				RuntimeTargetPresentation: &api.RuntimeTargetPresentation{
					SchemaVersion: 1,
					Target:        &api.PresentedTarget{Type: "kubernetes", DisplayName: "Cluster A", Namespace: "agents"},
				},
			},
			want: "kubernetes / Cluster A / ns agents",
		},
		{
			name: "flat kubernetes without presentation",
			broker: hubclient.RuntimeBroker{
				RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-2", Type: "kubernetes", DisplayName: "Cluster A"},
			},
			want: "kubernetes / Cluster A",
		},
		{
			name: "flat kubernetes with namespace and no display name",
			broker: hubclient.RuntimeBroker{
				RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-2", Type: "kubernetes"},
				RuntimeTargetPresentation: &api.RuntimeTargetPresentation{
					SchemaVersion: 1,
					Target:        &api.PresentedTarget{Type: "kubernetes", Namespace: "agents"},
				},
			},
			want: "kubernetes / ns agents",
		},
		{
			name:   "no runtime target",
			broker: hubclient.RuntimeBroker{},
			want:   "—",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatBrokerTargetCell(tc.broker))
		})
	}
}

func TestRunHubBrokers_TableAndJSON(t *testing.T) {
	now := time.Now().UTC().Add(-2 * time.Minute)
	brokers := []hubclient.RuntimeBroker{
		{
			ID:            "b-flat-docker",
			Name:          "local-docker",
			Status:        "online",
			AutoProvide:   true,
			LastHeartbeat: now,
			RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-docker", Type: "docker", DisplayName: "Workstation"},
		},
		{
			ID:            "b-flat-k8s",
			Name:          "cluster-a-agents",
			Status:        "online",
			AutoProvide:   false,
			LastHeartbeat: now,
			RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-k8s", Type: "kubernetes", DisplayName: "Cluster A"},
			RuntimeTargetPresentation: &api.RuntimeTargetPresentation{
				SchemaVersion: 1,
				Key:           "cluster-a",
				Name:          "cluster-a-agents",
				Target:        &api.PresentedTarget{Type: "kubernetes", DisplayName: "Cluster A", Namespace: "agents"},
			},
		},
		{
			ID:          "b-untyped",
			Name:        "untyped-node",
			Status:      "online",
			AutoProvide: true,
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runtime-brokers" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"brokers": brokers})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
	t.Setenv("SCION_DEV_TOKEN", "scion_dev_test")
	t.Chdir(home)

	origProjectPath, origFormat, origHubJSON, origGlobal := projectPath, outputFormat, outputJSONFlag, globalMode
	t.Cleanup(func() {
		projectPath = origProjectPath
		outputFormat = origFormat
		outputJSONFlag = origHubJSON
		globalMode = origGlobal
	})
	projectPath = ""
	globalMode = true

	t.Run("human table includes TARGET column", func(t *testing.T) {
		outputFormat = ""
		outputJSONFlag = false
		var err error
		stdout, _ := captureStdIO(t, func() {
			err = runHubBrokers(hubBrokersCmd, nil)
		})
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		require.GreaterOrEqual(t, len(lines), 5)
		assert.Contains(t, lines[0], "TARGET")
		assert.Contains(t, stdout, "docker / Workstation")
		assert.Contains(t, stdout, "kubernetes / Cluster A / ns agents")
		assert.Contains(t, stdout, "untyped-node")
	})

	t.Run("json format wraps broker records with pagination metadata", func(t *testing.T) {
		outputFormat = "json"
		outputJSONFlag = false
		var err error
		stdout, stderr := captureStdIO(t, func() {
			err = runHubBrokers(hubBrokersCmd, nil)
		})
		require.NoError(t, err)
		var decoded struct {
			Brokers   []hubclient.RuntimeBroker `json:"brokers"`
			Total     int                       `json:"total"`
			Truncated bool                      `json:"truncated"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &decoded))
		require.Len(t, decoded.Brokers, 3)
		assert.Equal(t, 3, decoded.Total)
		assert.False(t, decoded.Truncated)
		assert.Empty(t, stderr)
		require.NotNil(t, decoded.Brokers[0].RuntimeTarget)
		assert.Equal(t, "docker", decoded.Brokers[0].RuntimeTarget.Type)
		require.NotNil(t, decoded.Brokers[1].RuntimeTargetPresentation)
		assert.Equal(t, "agents", decoded.Brokers[1].RuntimeTargetPresentation.Target.Namespace)
		assert.Nil(t, decoded.Brokers[2].RuntimeTarget)
	})
}

func TestProfileFlagRetiredAndManagedAgentWired(t *testing.T) {
	assert.Nil(t, rootCmd.PersistentFlags().Lookup("profile"), "root --profile flag must be retired")
	assert.Nil(t, startCmd.Flags().Lookup("profile"), "start --profile flag must be retired")
	assert.Nil(t, createCmd.Flags().Lookup("profile"), "create --profile flag must be retired")
	assert.NotNil(t, startCmd.Flags().Lookup("managed-agent"), "start --managed-agent flag must be wired")
	assert.NotNil(t, createCmd.Flags().Lookup("managed-agent"), "create --managed-agent flag must be wired")
}
