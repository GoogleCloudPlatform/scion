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
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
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
		fc, err := desktop.NewFixedConsoleForTest(desktop.FixedConsoleConfig{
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
		return do(http.MethodPost, "/api/v1/projects/"+p.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "fixed", BrokerID: brokerID})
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

// A saved fixed-console record whose source is no longer verified (a broker
// upgraded to the production wiring, which never builds a verified fixed
// console) is masked, never streamed, never re-attached and never dialed,
// while authorized cleanup still succeeds. An already-open viewer loses its
// stream when the old broker goes away.
func TestComponent_RealHubServer_UnverifiedFixedConsoleMaskedRefusedAndCleanedUp(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{"overrides": map[string]bool{experiments.Desktops: true}})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	project := &store.Project{ID: uuid.NewString(), Name: "bound", Slug: "bound", Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"}}
	require.NoError(t, st.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: uuid.NewString(), Name: "fixed-console-broker", Slug: "fixed-console-broker", Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{SupportedWorkloads: []string{"agents", "desktops"}, EnabledWorkloads: []string{"agents", "desktops"}},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{ProjectID: project.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline}))

	sockDir, err := os.MkdirTemp("", "fcu")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	require.NoError(t, os.Chmod(sockDir, 0o700))
	fixtureSock := filepath.Join(sockDir, "vnc.sock")
	serveFakeWindowsConsole(t, fixtureSock)

	// Dial-counting probes for the endpoints the unverified console points at.
	var dials atomic.Int32
	probeSock := filepath.Join(sockDir, "probe.sock")
	us, err := net.Listen("unix", probeSock)
	require.NoError(t, err)
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = us.Close(); _ = tcp.Close() })
	for _, ln := range []net.Listener{us, tcp} {
		go func(ln net.Listener) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				dials.Add(1)
				_ = c.Close()
			}
		}(ln)
	}

	stateDir := filepath.Join(sockDir, "state")
	fixtureCfg := desktop.FixedConsoleConfig{
		ConsoleID: "win-trial", ProjectID: project.ID,
		Address: "unix://" + fixtureSock, Password: []byte(fixedConsolePassword), StateDir: stateDir,
	}
	fixture, err := desktop.NewFixedConsoleForTest(fixtureCfg)
	require.NoError(t, err)
	oldMgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: broker.ID, TargetID: "linux:" + broker.ID,
		SupportedWorkloads: []string{"agents", "desktops"}, EnabledWorkloads: []string{"agents", "desktops"},
		MaxDesktops: 1, SourceFactory: fixture.SourceFactory(), Binding: fixture,
	})
	t.Cleanup(func() { _ = oldMgr.Close() })
	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, oldMgr)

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
	create := func() (int, []byte) {
		return do(http.MethodPost, "/api/v1/projects/"+project.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "fixed", BrokerID: broker.ID})
	}

	// Pre-upgrade fixture state: a saved record with an open viewer.
	code, body := create()
	require.Equal(t, http.StatusCreated, code, string(body))
	var created desktops.DesktopResponse
	require.NoError(t, json.Unmarshal(body, &created))
	require.NotEmpty(t, created.AllocationID)

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/api/v1/desktops/" + created.ID + "/stream"
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer " + cfg.DevAuthToken}})
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	t.Cleanup(func() { _ = ws.Close() })
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, ver, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "RFB 003.008\n", string(ver))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("RFB 003.008\n")))
	_, _, err = ws.ReadMessage() // security types
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage() // security result
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage() // server init
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, body := do(http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
		var r desktops.DesktopResponse
		return json.Unmarshal(body, &r) == nil && r.ViewerCount == 1
	}, 5*time.Second, 20*time.Millisecond, "viewer must be registered before the upgrade")

	// Upgrade: the broker restarts with the production wiring. Its old
	// process (and every stream it served) goes away; the new manager's
	// source is an unverified fixed console pointing at the probe endpoints.
	require.NoError(t, oldMgr.Close())
	for i, addr := range []string{"unix://" + probeSock, tcp.Addr().String()} {
		first := i == 0
		c := fixtureCfg
		c.Address = addr
		unverified, err := desktop.NewFixedConsole(c)
		require.NoError(t, err)
		adapter.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID: broker.ID, TargetID: "linux:" + broker.ID,
			SupportedWorkloads: []string{"agents", "desktops"}, EnabledWorkloads: []string{"agents", "desktops"},
			MaxDesktops: 1, SourceFactory: unverified.SourceFactory(), Binding: unverified,
		}))

		// The already-open viewer's stream ends; no further frame arrives.
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		for first {
			if _, _, err := ws.ReadMessage(); err != nil {
				var ne net.Error
				require.False(t, errors.As(err, &ne) && ne.Timeout(), "open viewer stream must end, not stall")
				break
			}
		}

		// Existing view: masked, unavailable, nothing raw, nothing dialed.
		code, body = do(http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
		require.Equal(t, http.StatusOK, code, string(body))
		var raw map[string]any
		require.NoError(t, json.Unmarshal(body, &raw))
		require.Equal(t, true, raw["source_unverified"])
		require.Equal(t, "unavailable", raw["status"])
		require.Equal(t, "unavailable", raw["control_state"])
		require.Equal(t, false, raw["frame_ready"])
		require.Equal(t, true, raw["watch_only"])
		for _, k := range []string{"broker_id", "target_id", "allocation_id", "stream_path"} {
			require.Empty(t, raw[k], k)
		}
		for _, leak := range []string{probeSock, tcp.Addr().String(), sockDir, fixedConsolePassword} {
			require.NotContains(t, string(body), leak)
		}
		code, body = do(http.MethodGet, "/api/v1/projects/"+project.ID+"/desktops", nil)
		require.Equal(t, http.StatusOK, code, string(body))
		require.Contains(t, string(body), `"source_unverified":true`)
		require.NotContains(t, string(body), probeSock)
		require.Contains(t, string(body), `"stream_path":""`)

		// Reopen: refused before any viewer registration.
		_, resp, err = websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer " + cfg.DevAuthToken}})
		require.Error(t, err)
		require.Equal(t, http.StatusConflict, resp.StatusCode)

		// Explicit create (and a retry) refused with no capacity charge.
		for i := 0; i < 2; i++ {
			code, body = create()
			require.Equal(t, http.StatusUnprocessableEntity, code, string(body))
			require.Equal(t, desktops.ErrCodeSourceUnverified, errCode(body))
		}
		// Automatic placement never selects it either.
		code, body = do(http.MethodPost, "/api/v1/projects/"+project.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "auto"})
		require.Equal(t, http.StatusUnprocessableEntity, code)
		require.Equal(t, "no_eligible_broker", errCode(body))
		code, body = do(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{ConnectionID: "tab"})
		require.Equal(t, http.StatusConflict, code, string(body))
		require.Equal(t, "watch_only", errCode(body))
	}
	require.Zero(t, dials.Load(), "no dial attempts on create, reopen, view or control for an unverified endpoint")

	// Authorized cleanup still succeeds and touches only local state.
	code, body = do(http.MethodDelete, "/api/v1/desktops/"+created.ID, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	code, _ = do(http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
	require.NotEqual(t, http.StatusInternalServerError, code)
	require.Zero(t, dials.Load(), "cleanup must not dial or touch the external endpoint")
}
