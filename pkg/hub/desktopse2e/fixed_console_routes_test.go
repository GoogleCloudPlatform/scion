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

//go:build unix && !no_sqlite

package desktopse2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

const fixedConsolePassword = "viewonly"

// serveFakeWindowsConsole accepts RFB connections on a private Unix socket
// (standing in for the SSH forward to the loopback TightVNC listener) and
// serves a small VNC-authenticated framebuffer.
func serveFakeWindowsConsole(t *testing.T, sock string) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				br := bufio.NewReader(conn)
				_, _ = conn.Write([]byte(desktop.RFBProtocolVersion38))
				if _, err := io.CopyN(io.Discard, br, 12); err != nil {
					return
				}
				_, _ = conn.Write([]byte{1, desktop.RFBSecurityVNCAuth})
				if b, err := br.ReadByte(); err != nil || b != desktop.RFBSecurityVNCAuth {
					return
				}
				_, _ = conn.Write(make([]byte, 16))
				if _, err := io.CopyN(io.Discard, br, 16); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0, 0, 0, 0})
				if _, err := br.ReadByte(); err != nil {
					return
				}
				_, _ = conn.Write(desktop.EncodeRFBServerInit(32, 24, "fixed"))
				for {
					mt, err := br.ReadByte()
					if err != nil {
						return
					}
					switch mt {
					case desktop.RFBMsgSetPixelFormat:
						_, _ = io.CopyN(io.Discard, br, 19)
					case desktop.RFBMsgSetEncodings:
						var h [3]byte
						if _, err := io.ReadFull(br, h[:]); err != nil {
							return
						}
						_, _ = io.CopyN(io.Discard, br, int64(binary.BigEndian.Uint16(h[1:3]))*4)
					case desktop.RFBMsgFramebufferUpdateRequest:
						var r [9]byte
						if _, err := io.ReadFull(br, r[:]); err != nil {
							return
						}
						if r[0] == 0 && binary.BigEndian.Uint16(r[5:7]) > 1 {
							_, _ = conn.Write(desktop.EncodeRFBFramebufferUpdateRaw(desktop.MakeLiveTestFrame(32, 24, 1, 0x61)))
						}
					default:
						return
					}
				}
			}(conn)
		}
	}()
}

func TestComponent_RealHubServer_FixedConsoleWatchOnlyBindingAndRetirement(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{"overrides": map[string]bool{experiments.Desktops: true}})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	mkProject := func(name string) *store.Project {
		p := &store.Project{ID: uuid.NewString(), Name: name, Slug: name, Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"}}
		require.NoError(t, st.CreateProject(ctx, p))
		return p
	}
	bound, foreign := mkProject("bound-project"), mkProject("foreign-project")

	broker := &store.RuntimeBroker{
		ID: uuid.NewString(), Name: "fixed-console-broker", Slug: "fixed-console-broker", Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{SupportedWorkloads: []string{"agents", "desktops"}, EnabledWorkloads: []string{"agents", "desktops"}},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	for _, p := range []*store.Project{bound, foreign} {
		require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{ProjectID: p.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline}))
	}

	sockDir, err := os.MkdirTemp("", "fcs")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	require.NoError(t, os.Chmod(sockDir, 0o700))
	stateDir := filepath.Join(sockDir, "state")
	serveFakeWindowsConsole(t, filepath.Join(sockDir, "vnc.sock"))

	newBrokerMgr := func() *desktop.BrokerDesktopManager {
		fc, err := desktop.NewFixedConsole(desktop.FixedConsoleConfig{
			ConsoleID: "win-trial", ProjectID: bound.ID,
			Address: "unix://" + filepath.Join(sockDir, "vnc.sock"), Password: []byte(fixedConsolePassword), StateDir: stateDir,
		})
		require.NoError(t, err)
		mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID: broker.ID, TargetID: "linux:" + broker.ID,
			SupportedWorkloads: []string{"agents", "desktops"}, EnabledWorkloads: []string{"agents", "desktops"},
			MaxDesktops: 1, SourceFactory: fc.SourceFactory(), Binding: fc,
		})
		t.Cleanup(func() { _ = mgr.Close() })
		return mgr
	}
	adapter := desktops.NewLocalBrokerAdapter()
	firstMgr := newBrokerMgr()
	adapter.RegisterBroker(broker.ID, firstMgr)

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	do := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, err := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+cfg.DevAuthToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		require.NotContains(t, string(b), fixedConsolePassword, "credential must never appear in an API response")
		return resp.StatusCode, b
	}
	errCode := func(b []byte) string {
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(b, &e))
		return e.Error.Code
	}
	create := func(p *store.Project, brokerID string) (int, []byte) {
		return do(http.MethodPost, "/api/v1/projects/"+p.ID+"/desktops", desktops.CreateDesktopRequest{Name: "fixed", BrokerID: brokerID})
	}

	// Foreign project: refused before attachment, even with explicit placement.
	code, body := create(foreign, broker.ID)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, "project_binding_mismatch", errCode(body))

	// Automatic placement never selects the fixed-console broker, for any project.
	for _, p := range []*store.Project{foreign, bound} {
		code, body = create(p, "")
		require.Equal(t, http.StatusUnprocessableEntity, code)
		require.Equal(t, "no_eligible_broker", errCode(body))
	}
	used, _, _ := firstMgr.CapacitySnapshot()
	require.Zero(t, used, "refused creates must not reserve capacity")

	// Bound project with explicit placement attaches.
	code, body = create(bound, broker.ID)
	require.Equal(t, http.StatusCreated, code, string(body))
	var created desktops.DesktopResponse
	require.NoError(t, json.Unmarshal(body, &created))

	// Participant to pass to (must be an active project member under SEC-7).
	passToUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "passto-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: "Pass To",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, passToUser))
	memberRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: memberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      passToUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          bound.ID,
	})
	require.NoError(t, err)
	passTo := passToUser.ID
	code, _ = do(http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: passTo, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, code)

	before, err := st.GetDesktop(ctx, created.ID)
	require.NoError(t, err)

	// Take and Pass are refused with watch_only before any reservation, even
	// without a usable connection id.
	code, body = do(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{ConnectionID: "any-tab"})
	require.Equal(t, http.StatusConflict, code, string(body))
	require.Equal(t, "watch_only", errCode(body))
	code, body = do(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/pass", desktops.ControlRequest{TargetPrincipalID: passTo, ConnectionID: "any-tab"})
	require.Equal(t, http.StatusConflict, code, string(body))
	require.Equal(t, "watch_only", errCode(body))

	after, err := st.GetDesktop(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, before.ControlGeneration, after.ControlGeneration, "watch_only refusal must not advance control_generation")
	require.True(t, after.ControlPaused)
	require.Empty(t, after.ActiveOperatorID)
	require.Empty(t, after.PendingOperatorID)

	// GET reports watch_only so the viewer can omit control prompts.
	getWatchOnly := func() bool {
		code, body := do(http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
		require.Equal(t, http.StatusOK, code, string(body))
		var raw map[string]any
		require.NoError(t, json.Unmarshal(body, &raw))
		v, present := raw["watch_only"]
		require.True(t, present, "watch_only must always be present")
		return v == true
	}
	require.True(t, getWatchOnly())

	// Broker restart: the allocation is unknown to the fresh manager, yet the
	// bound fixed console still fails closed to watch_only, and Take/Pass keep
	// answering 409 without advancing control_generation.
	adapter.RegisterBroker(broker.ID, newBrokerMgr())
	require.True(t, getWatchOnly(), "unknown allocation on a bound fixed-console broker must fail closed")
	code, body = do(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{ConnectionID: "any-tab"})
	require.Equal(t, http.StatusConflict, code, string(body))
	require.Equal(t, "watch_only", errCode(body))
	code, body = do(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/pass", desktops.ControlRequest{TargetPrincipalID: passTo, ConnectionID: "any-tab"})
	require.Equal(t, http.StatusConflict, code, string(body))
	require.Equal(t, "watch_only", errCode(body))
	afterRestart, err := st.GetDesktop(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, before.ControlGeneration, afterRestart.ControlGeneration)
	adapter.RegisterBroker(broker.ID, firstMgr)

	// Delete retires the binding.
	code, body = do(http.MethodDelete, "/api/v1/desktops/"+created.ID, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	code, body = create(bound, broker.ID)
	require.Equal(t, http.StatusConflict, code)
	require.Equal(t, "binding_retired", errCode(body))

	// Broker restart: a fresh manager over the same state directory stays retired.
	adapter.RegisterBroker(broker.ID, newBrokerMgr())
	code, body = create(bound, broker.ID)
	require.Equal(t, http.StatusConflict, code)
	require.Equal(t, "binding_retired", errCode(body))
}
