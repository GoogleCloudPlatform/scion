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
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestBrokerHostOSMatches(t *testing.T) {
	assert.False(t, BrokerHostOSMatches(nil, "linux"))
	assert.False(t, BrokerHostOSMatches(&store.RuntimeBroker{}, "linux"))
	assert.False(t, BrokerHostOSMatches(&store.RuntimeBroker{HostOS: "unknown"}, "linux"))
	assert.False(t, BrokerHostOSMatches(&store.RuntimeBroker{HostOS: "unknown"}, "unknown"))
	assert.False(t, BrokerHostOSMatches(&store.RuntimeBroker{HostOS: "darwin"}, "linux"))
	assert.False(t, BrokerHostOSMatches(&store.RuntimeBroker{HostOS: "linux/amd64"}, "linux"))
	assert.False(t, BrokerHostOSMatches(&store.RuntimeBroker{HostOS: "linux"}))
	assert.True(t, BrokerHostOSMatches(&store.RuntimeBroker{HostOS: "linux"}, "linux"))
	assert.True(t, BrokerHostOSMatches(&store.RuntimeBroker{HostOS: "  LINUX "}, "linux"))
	assert.True(t, BrokerHostOSMatches(&store.RuntimeBroker{HostOS: "darwin"}, "linux", "darwin"))
}

func TestBrokerJoin_HostOS(t *testing.T) {
	forFlatAndLegacy(t, func(t *testing.T, flat bool) {
		f := newOwnedBrokerFixture(t, flat, "hostos-join")
		join := func(hostOS string) {
			t.Helper()
			resp := f.reregister(t, func(r *CreateBrokerRegistrationRequest) {
				r.PreserveSettings = true
				r.Force = true
			})
			req := BrokerJoinRequest{
				BrokerID:  f.id,
				JoinToken: resp.JoinToken,
				Hostname:  "hostos-join",
				Version:   "v1.2.0",
				HostOS:    hostOS,
			}
			if flat {
				req.RuntimeTarget = f.base.RuntimeTarget
			}
			rec := doRequestNoAuthLoopback(t, f.srv, http.MethodPost, "/api/v1/brokers/join", req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		}

		// Uppercase + surrounding whitespace is normalised to lowercase ASCII.
		join("  LINUX \t")
		assert.Equal(t, "linux", f.row(t).HostOS)

		// Omitted/empty (older broker) succeeds and leaves stored value empty.
		join("")
		assert.Equal(t, "", f.row(t).HostOS)

		// Valid token persists again.
		join("darwin")
		assert.Equal(t, "darwin", f.row(t).HostOS)

		// Malformed / oversized / non-ASCII / unknown values are rejected to empty.
		for _, bad := range []string{
			strings.Repeat("a", api.MaxBrokerHostOSLen+1),
			"lin\u00fcx",
			"linux/amd64",
			"linux\x00",
			"unknown",
			"123bad",
		} {
			join("linux")
			require.Equal(t, "linux", f.row(t).HostOS)
			join(bad)
			assert.Equal(t, "", f.row(t).HostOS, "bad hostOs %q must normalise to empty", bad)
		}
	})
}

func TestBrokerHeartbeat_HostOS(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	id := tid("hostos-hb")
	createSummaryBroker(t, s, &store.RuntimeBroker{
		ID:            id,
		Name:          "hostos-hb",
		Version:       "v1.2.0",
		LastHeartbeat: time.Now(),
	})
	storedBroker := func() *store.RuntimeBroker {
		b, err := s.GetRuntimeBroker(ctx, id)
		require.NoError(t, err)
		return b
	}
	stored := func() string {
		return storedBroker().HostOS
	}

	// HostOS-only self heartbeat normalises and persists.
	sendAsBroker(t, srv, id, map[string]interface{}{"status": "online", "hostOs": "  Darwin  "})
	assert.Equal(t, "darwin", stored(), "a self heartbeat persists normalised hostOs")

	// User-initiated heartbeat cannot overwrite an existing hostOs, even when
	// carrying a refreshable field that enters RefreshRuntimeBrokerState.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+id+"/heartbeat",
		map[string]interface{}{
			"status":       "online",
			"hostOs":       "linux",
			"capabilities": map[string]interface{}{"webPty": true},
		})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	b := storedBroker()
	assert.Equal(t, "darwin", b.HostOS, "a user heartbeat must not overwrite hostOs")
	require.NotNil(t, b.Capabilities)
	assert.True(t, b.Capabilities.WebPTY, "refreshable capabilities must be applied on user heartbeat")

	// User-initiated heartbeat omitting hostOs cannot clear an existing hostOs,
	// even when carrying a refreshable field that enters RefreshRuntimeBrokerState.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+id+"/heartbeat",
		map[string]interface{}{
			"status":       "online",
			"capabilities": map[string]interface{}{"webPty": true, "sync": true},
		})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	b = storedBroker()
	assert.Equal(t, "darwin", b.HostOS, "a user heartbeat must not clear hostOs")
	require.NotNil(t, b.Capabilities)
	assert.True(t, b.Capabilities.Sync, "refreshable capabilities must be applied on user heartbeat")

	// Omitted hostOs on a self heartbeat (older broker) succeeds and clears stale value.
	sendAsBroker(t, srv, id, map[string]interface{}{"status": "online"})
	assert.Equal(t, "", stored(), "an omitted hostOs on self heartbeat clears stale value")

	// User-initiated heartbeat cannot set hostOs when currently empty, even when
	// carrying a refreshable field that enters RefreshRuntimeBrokerState.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+id+"/heartbeat",
		map[string]interface{}{
			"status":       "online",
			"hostOs":       "linux",
			"capabilities": map[string]interface{}{"webPty": true, "sync": true, "attach": true},
		})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	b = storedBroker()
	assert.Equal(t, "", b.HostOS, "a user heartbeat must not set hostOs from empty")
	require.NotNil(t, b.Capabilities)
	assert.True(t, b.Capabilities.Attach, "refreshable capabilities must be applied on user heartbeat")

	// Malformed / oversized / non-ASCII / unknown values on self heartbeat are blanked.
	for _, bad := range []string{
		strings.Repeat("x", api.MaxBrokerHostOSLen+1),
		"lin\u00fcx",
		"linux/amd64",
		"lin\nux",
		"unknown",
	} {
		sendAsBroker(t, srv, id, map[string]interface{}{"status": "online", "hostOs": "linux"})
		require.Equal(t, "linux", stored())
		sendAsBroker(t, srv, id, map[string]interface{}{"status": "online", "hostOs": bad})
		assert.Equal(t, "", stored(), "bad hostOs %q must be blanked", bad)
	}
}

func TestRuntimeBroker_HostOSUserPathsCannotModify(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// 1. POST /api/v1/brokers (user registration initiation) ignores hostOs.
	rec := doRequestLoopback(t, srv, http.MethodPost, "/api/v1/brokers", map[string]interface{}{
		"name":   "hostos-create-user",
		"hostOs": "linux",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var createResp CreateBrokerRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createResp))
	b, err := s.GetRuntimeBroker(ctx, createResp.BrokerID)
	require.NoError(t, err)
	assert.Empty(t, b.HostOS, "POST /api/v1/brokers must not accept hostOs")

	// 2. PATCH /api/v1/runtime-brokers/{id} ignores hostOs (cannot set or overwrite).
	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/runtime-brokers/"+createResp.BrokerID, map[string]interface{}{
		"name":   "hostos-patched",
		"hostOs": "linux",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	b, err = s.GetRuntimeBroker(ctx, createResp.BrokerID)
	require.NoError(t, err)
	assert.Empty(t, b.HostOS, "PATCH /api/v1/runtime-brokers/{id} must not set hostOs")

	// Set via broker-authenticated heartbeat, then confirm PATCH cannot overwrite it.
	sendAsBroker(t, srv, createResp.BrokerID, map[string]interface{}{"status": "online", "hostOs": "darwin"})
	b, err = s.GetRuntimeBroker(ctx, createResp.BrokerID)
	require.NoError(t, err)
	require.Equal(t, "darwin", b.HostOS)

	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/runtime-brokers/"+createResp.BrokerID, map[string]interface{}{
		"name":   "hostos-patched-again",
		"hostOs": "linux",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	b, err = s.GetRuntimeBroker(ctx, createResp.BrokerID)
	require.NoError(t, err)
	assert.Equal(t, "darwin", b.HostOS, "PATCH /api/v1/runtime-brokers/{id} must not overwrite hostOs")

	// 3. Deprecated POST /api/v1/projects/register embedded broker ignores hostOs.
	embID := tid("hostos-embedded-proj-reg")
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", map[string]interface{}{
		"name": "hostos-proj",
		"broker": map[string]interface{}{
			"id":     embID,
			"name":   "hostos-emb-broker",
			"hostOs": "linux",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	b, err = s.GetRuntimeBroker(ctx, embID)
	require.NoError(t, err)
	assert.Empty(t, b.HostOS, "POST /api/v1/projects/register must not accept hostOs")
}

func TestRuntimeBroker_HostOSExposedReadOnly(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	id := tid("hostos-read")
	createSummaryBroker(t, s, &store.RuntimeBroker{
		ID:            id,
		Name:          "hostos-read",
		Version:       "v1.2.0",
		HostOS:        "LINUX", // raw uppercase in DB must be normalised on read
		LastHeartbeat: time.Now(),
	})

	// GET /api/v1/runtime-brokers/{id}
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/runtime-brokers/"+id, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got struct {
		HostOS string `json:"hostOs"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "linux", got.HostOS)

	// GET /api/v1/runtime-brokers
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/runtime-brokers", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list struct {
		Brokers []struct {
			ID     string `json:"id"`
			HostOS string `json:"hostOs"`
		} `json:"brokers"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	found := false
	for _, b := range list.Brokers {
		if b.ID == id {
			found = true
			assert.Equal(t, "linux", b.HostOS)
		}
	}
	assert.True(t, found, "broker must appear in list response")

	// GET /api/v1/admin/health/summary
	resp, _ := getHealthSummary(t, srv)
	rows := summaryBrokerByID(resp)
	assert.Equal(t, "linux", rows[id].HostOS)

	// Invalid raw value in DB reads as empty.
	row, err := s.GetRuntimeBroker(ctx, id)
	require.NoError(t, err)
	row.HostOS = "bad/os"
	require.NoError(t, s.UpdateRuntimeBroker(ctx, row))

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/runtime-brokers/"+id, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	_, hasHostOS := raw["hostOs"]
	assert.False(t, hasHostOS, "invalid raw DB value must be omitted on read")
}

func TestEmbeddedFlat_WritesHostOS(t *testing.T) {
	f := newFlatRegFixture(t, true)
	row := registerColocatedFlatRow(t, f, EmbeddedFlatRegistrationOptions{})
	assert.Equal(t, api.NormalizeBrokerHostOS(runtime.GOOS), row.HostOS)
}
