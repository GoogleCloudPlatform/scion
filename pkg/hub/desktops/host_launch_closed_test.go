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

package desktops

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// dispatchSpyAdapter counts every call that would reserve capacity or
// dispatch to a broker.
type dispatchSpyAdapter struct {
	BrokerAdapter
	creates atomic.Int64
}

func (s *dispatchSpyAdapter) CreateDesktop(ctx context.Context, brokerID, targetID, projectID, desktopID, name string, sessionGen, controlGen int64) (string, error) {
	s.creates.Add(1)
	return s.BrokerAdapter.CreateDesktop(ctx, brokerID, targetID, projectID, desktopID, name, sessionGen, controlGen)
}

func refusalCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return body.Error.Code
}

// seedAdvertisingBroker links an online broker that advertises and enables the
// desktops workload but has no isolated provider behind it.
func (e *testEnv) seedAdvertisingBroker(t *testing.T, projectID, name string) *store.RuntimeBroker {
	t.Helper()
	b := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   name,
		Slug:   name + "-" + uuid.NewString()[:8],
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{"desktops"},
			EnabledWorkloads:   []string{"desktops"},
		},
	}
	require.NoError(t, e.st.CreateRuntimeBroker(context.Background(), b))
	require.NoError(t, e.st.AddProjectProvider(context.Background(), &store.ProjectProvider{
		ProjectID: projectID, BrokerID: b.ID, BrokerName: b.Name, Status: store.BrokerStatusOnline,
	}))
	return b
}

// TestHostLaunchClosed_RefusesEarlyWithoutChargeOrDispatch covers explicit and
// automatic selection, for a remote broker with no dispatch path and for a
// co-located broker whose manager has no isolated provider (the production
// default), across a retried create.
func TestHostLaunchClosed_RefusesEarlyWithoutChargeOrDispatch(t *testing.T) {
	// No env var or setting re-enables host launch.
	t.Setenv("SCION_DESKTOP_ALLOW_HOST_LAUNCH", "1")
	t.Setenv("SCION_DESKTOPS_HOST_LAUNCH", "true")

	for _, kind := range []string{"remote_broker_no_dispatch_path", "colocated_no_isolated_provider"} {
		for _, selection := range []string{"explicit", "automatic"} {
			t.Run(kind+"/"+selection, func(t *testing.T) {
				env := newComponentEnv(t, true)
				proj := env.seedProject(t, "closed-"+uuid.NewString()[:8], map[string]string{ProjectExperimentOptInLabel: "true"})
				var brokerID string
				var mgr *desktop.BrokerDesktopManager
				if kind == "remote_broker_no_dispatch_path" {
					brokerID = env.seedAdvertisingBroker(t, proj.ID, "remote").ID
				} else {
					b := env.seedAdvertisingBroker(t, proj.ID, "colocated")
					brokerID = b.ID
					mgr = desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
						BrokerID:           b.ID,
						TargetID:           "docker:" + b.ID,
						SupportedWorkloads: []string{"desktops"},
						EnabledWorkloads:   []string{"desktops"},
						MaxDesktops:        2,
					})
					env.adapter.RegisterBroker(b.ID, mgr)
				}
				spy := &dispatchSpyAdapter{BrokerAdapter: env.adapter}
				env.deps.setAdapter(spy)

				req := CreateDesktopRequest{Name: "Refused"}
				if selection == "explicit" {
					req.BrokerID = brokerID
				}
				for attempt := 0; attempt < 2; attempt++ { // second attempt is a retry
					resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, req)
					assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
					assert.Equal(t, ErrCodeIsolatedProviderRequired, refusalCode(t, resp))
				}

				assert.Zero(t, spy.creates.Load(), "zero broker dispatch")
				rows, err := env.st.ListDesktopsByProject(context.Background(), proj.ID)
				require.NoError(t, err)
				assert.Empty(t, rows, "zero desktop rows")
				if mgr != nil {
					used, _, releases := mgr.CapacitySnapshot()
					assert.Zero(t, used, "zero capacity charge")
					assert.Zero(t, releases)
				}
			})
		}
	}
}

// TestHostLaunchClosed_ManagerRefusesRecoveryAndReconcileReplay proves the
// broker manager itself refuses a replayed create (the shape restart, recovery
// and reconciliation would use) before reserving anything, even if placement
// were bypassed.
func TestHostLaunchClosed_ManagerRefusesRecoveryAndReconcileReplay(t *testing.T) {
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           "b",
		TargetID:           "docker:b",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        1,
	})
	for i := 0; i < 3; i++ {
		alloc, err := mgr.ReserveAndCreate(context.Background(), "p", "existing-desktop", "n", 2, 2)
		assert.Nil(t, alloc)
		assert.ErrorIs(t, err, desktop.ErrIsolatedProviderRequired)
	}
	used, _, _ := mgr.CapacitySnapshot()
	assert.Zero(t, used)
	_, ok := mgr.GetByDesktopID("existing-desktop")
	assert.False(t, ok)
}
