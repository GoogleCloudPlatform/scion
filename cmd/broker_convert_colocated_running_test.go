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

//go:build !windows

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/brokerconvert"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/daemon"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func newColocatedRunningTestHub(t *testing.T, agentsJSON string) *httptest.Server {
	t.Helper()
	base := "/api/v1/runtime-brokers/" + convertTestBrokerID
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case base:
			_, _ = fmt.Fprintf(w, `{"id":"%s","name":"coloc-host","profiles":[{"name":"build"}]}`, convertTestBrokerID)
		case base + "/settings":
			_, _ = fmt.Fprintf(w, `{"brokerId":"%s","settings":{"maxAgents":10},"effective":{"maxAgents":{"value":10,"source":"broker","count":1,"inherited":{"value":0,"source":"unlimited"}}}}`, convertTestBrokerID)
		case base + "/projects":
			_, _ = fmt.Fprint(w, `{"projects":[{"projectId":"p-1","projectName":"ops"}]}`)
		case "/api/v1/agents":
			_, _ = fmt.Fprintf(w, `{"agents":%s}`, agentsJSON)
		case "/api/v1/projects/p-1/settings":
			_, _ = fmt.Fprint(w, `{"activeProfile":"build"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBrokerConvertPlan_ColocatedRunningAgentRefused(t *testing.T) {
	t.Run("refuses running agent in human and JSON plan", func(t *testing.T) {
		home, _ := convertTestHome(t, convertTestSettings)
		t.Setenv("USERPROFILE", home)
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, daemon.SaveArgs(serverDaemonComponent, globalDir, []string{"--enable-hub", "--enable-runtime-broker"}))
		hub := newColocatedRunningTestHub(t, `[{"id":"a-exec","name":"instance-investigator","projectId":"p-1","project":"ops","phase":"running","appliedConfig":{"profile":"build"}}]`)
		setConvertHubClient(t, func(*config.Settings) (hubclient.Client, error) {
			return hubclient.New(hub.URL)
		})
		before := convertTreeSnapshot(t, home)

		setConvertFlags(t, true, false, "", "build")
		out, err := runConvertForTest(t)
		require.Error(t, err)
		assert.Equal(t, brokerconvert.ExitBlocked, exitCodeFor(err))
		assert.Contains(t, err.Error(), "instance-investigator")
		assert.Contains(t, err.Error(), "outside this Hub's agents")
		assert.Contains(t, out, "Refused:")
		assert.Contains(t, out, "instance-investigator")

		setConvertFlags(t, true, false, "json", "build")
		jsonOut, err := runConvertForTest(t)
		require.Error(t, err)
		assert.Equal(t, brokerconvert.ExitBlocked, exitCodeFor(err))
		var doc struct {
			HostMode string                 `json:"hostMode"`
			Refusal  *brokerconvert.Refusal `json:"refusal"`
		}
		require.NoError(t, json.Unmarshal([]byte(jsonOut), &doc), jsonOut)
		assert.Equal(t, brokerconvert.HostModeColocated, doc.HostMode)
		require.NotNil(t, doc.Refusal)
		assert.Equal(t, brokerconvert.RefuseColocatedRunningAgents, doc.Refusal.Code)
		require.Len(t, doc.Refusal.Agents, 1)
		assert.Equal(t, "instance-investigator", doc.Refusal.Agents[0].Name)
		assert.Equal(t, before, convertTreeSnapshot(t, home), "--plan writes nothing")
	})

	t.Run("no refusal when no agents are running", func(t *testing.T) {
		home, _ := convertTestHome(t, convertTestSettings)
		t.Setenv("USERPROFILE", home)
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, daemon.SaveArgs(serverDaemonComponent, globalDir, []string{"--enable-hub", "--enable-runtime-broker"}))
		hub := newColocatedRunningTestHub(t, `[{"id":"a-done","name":"old-agent","projectId":"p-1","project":"ops","phase":"stopped","appliedConfig":{"profile":"build"}}]`)
		setConvertHubClient(t, func(*config.Settings) (hubclient.Client, error) {
			return hubclient.New(hub.URL)
		})

		setConvertFlags(t, true, false, "", "build")
		out, err := runConvertForTest(t)
		require.NoError(t, err)
		assert.NotContains(t, out, "Refused:")
	})
}

func TestBrokerConvertApply_ColocatedRunningAgentRefused(t *testing.T) {
	home, _ := convertTestHome(t, convertTestSettings)
	t.Setenv("USERPROFILE", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, daemon.SaveArgs(serverDaemonComponent, globalDir, []string{"--enable-hub", "--enable-runtime-broker"}))
	hub := newColocatedRunningTestHub(t, `[{"id":"a-exec","name":"instance-investigator","projectId":"p-1","project":"ops","phase":"running","appliedConfig":{"profile":"build"}}]`)
	setConvertHubClient(t, func(*config.Settings) (hubclient.Client, error) {
		return hubclient.New(hub.URL)
	})
	origConfirm := convertConfirm
	convertConfirm = func(string) bool { return true }
	t.Cleanup(func() { convertConfirm = origConfirm })
	origColocHook := convertColocatedEnvHook
	convertColocatedEnvHook = func(ce *brokerconvert.ColocatedEnv) {
		ce.ServerUp = func(context.Context) bool { return true }
		ce.RunningLegacyContainers = nil
	}
	t.Cleanup(func() { convertColocatedEnvHook = origColocHook })

	setConvertFlags(t, false, false, "", "build")
	brokerConvertApply = true
	out, err := runConvertForTest(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "instance-investigator")
	assert.Contains(t, err.Error(), "outside this Hub's agents")
	assert.Contains(t, out, "instance-investigator")

	j, lerr := brokerconvert.LoadJournal(globalDir)
	require.NoError(t, lerr)
	assert.Nil(t, j, "must not create journal when colocated apply refuses running agent")
}
