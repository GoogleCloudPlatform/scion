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

package dockermgmt

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
)

const testPinnedImageID = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type mockContainer struct {
	id            string
	name          string
	image         string
	user          string
	cmd           []string
	labels        map[string]string
	hostConfig    containerHostConfig
	status        string
	running       bool
	svcInspect    serviceInspectResult
	appInspect    appProcInspectResult
	footExecCount int
	stickyDelete  bool // if true, DELETE returns 204 but container remains present
}

type mockExec struct {
	id          string
	containerID string
	req         execCreateRequest
	started     bool
	exitCode    int
	stdout      []byte
}

type mockDockerEngine struct {
	mu           sync.Mutex
	srv          *httptest.Server
	containers   map[string]*mockContainer // by ID
	byName       map[string]string         // name -> ID
	execs        map[string]*mockExec
	nextID       int
	nextExecID   int
	createStatus int // optional forced status on POST /containers/create
	delay        time.Duration
	deleteCalls  []string
	startCalls   int
	totalExecs   int
	appExecCalls int
	onAppExec    func(c *mockContainer)
}

func newMockDockerEngine(t *testing.T) *mockDockerEngine {
	t.Helper()
	m := &mockDockerEngine{
		containers: make(map[string]*mockContainer),
		byName:     make(map[string]string),
		execs:      make(map[string]*mockExec),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func encodeDockerStdout(payload []byte) []byte {
	var buf bytes.Buffer
	hdr := make([]byte, 8)
	hdr[0] = 1 // stdout
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	buf.Write(hdr)
	buf.Write(payload)
	return buf.Bytes()
}

func defaultHealthyServiceInspect() serviceInspectResult {
	return serviceInspectResult{
		DisplayReady: true,
		SwayIPCOK:    true,
		Nodes: []mappedWindowNode{{
			PID:     42,
			AppID:   "foot",
			Visible: true,
			Width:   1280,
			Height:  800,
			UIDReal: 10001,
			UIDEff:  10001,
			GIDReal: 10003,
			GIDEff:  10003,
			State:   "S",
		}},
	}
}

func defaultHealthyAppInspect() appProcInspectResult {
	return appProcInspectResult{
		Procs: []appProcInfo{{
			PID:            42,
			Readable:       true,
			UIDReal:        10001,
			UIDEff:         10001,
			State:          "S",
			Exe:            "/usr/bin/foot",
			WaylandDisplay: "/run/scion-wayland/wayland-1",
		}},
	}
}

func (m *mockDockerEngine) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	delay := m.delay
	m.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}

	// Strip /v1.45 prefix.
	path := r.URL.Path
	if idx := strings.Index(path, "/containers"); idx >= 0 {
		path = path[idx:]
	} else if idx := strings.Index(path, "/exec"); idx >= 0 {
		path = path[idx:]
	}

	switch {
	case r.Method == http.MethodGet && path == "/containers/json":
		m.handleList(w, r)
	case r.Method == http.MethodPost && path == "/containers/create":
		m.handleCreate(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
		idOrName := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
		idOrName, _ = url.PathUnescape(idOrName)
		m.handleInspect(w, idOrName)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/start"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/start")
		m.handleStart(w, id)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
		id := strings.TrimPrefix(path, "/containers/")
		m.handleDelete(w, id)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/exec"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/exec")
		m.handleExecCreate(w, r, id)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/start"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/exec/"), "/start")
		m.handleExecStart(w, r, id)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/json"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/exec/"), "/json")
		m.handleExecInspect(w, id)
	default:
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
	}
}

func (m *mockDockerEngine) handleList(w http.ResponseWriter, r *http.Request) {
	var wantLabels []string
	if raw := r.URL.Query().Get("filters"); raw != "" {
		var f map[string][]string
		_ = json.Unmarshal([]byte(raw), &f)
		wantLabels = f["label"]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]containerSummary, 0, len(m.containers))
	for _, c := range m.containers {
		match := true
		for _, kv := range wantLabels {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || c.labels[k] != v {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		state := c.status
		if state == "" {
			if c.running {
				state = "running"
			} else {
				state = "exited"
			}
		}
		out = append(out, containerSummary{
			ID:      c.id,
			Names:   []string{"/" + c.name},
			Image:   c.image,
			ImageID: c.image,
			State:   state,
			Labels:  c.labels,
		})
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (m *mockDockerEngine) handleCreate(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.createStatus != 0 {
		w.WriteHeader(m.createStatus)
		_, _ = fmt.Fprintf(w, `{"message":"forced status %d"}`, m.createStatus)
		return
	}
	name := r.URL.Query().Get("name")
	if name != "" {
		if _, exists := m.byName[name]; exists {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"Conflict. The container name is already in use"}`))
			return
		}
	}
	var req containerCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"message":"bad request"}`, http.StatusBadRequest)
		return
	}
	m.nextID++
	id := fmt.Sprintf("%064x", m.nextID)
	labels := make(map[string]string, len(req.Labels))
	for k, v := range req.Labels {
		labels[k] = v
	}
	c := &mockContainer{
		id:         id,
		name:       name,
		image:      req.Image,
		user:       req.User,
		cmd:        req.Cmd,
		labels:     labels,
		hostConfig: req.HostConfig,
		status:     "created",
		running:    false,
		svcInspect: serviceInspectResult{DisplayReady: true, SwayIPCOK: true},
	}
	m.containers[id] = c
	if name != "" {
		m.byName[name] = id
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(containerCreateResponse{ID: id})
}

func (m *mockDockerEngine) lookupLocked(idOrName string) *mockContainer {
	if c, ok := m.containers[idOrName]; ok {
		return c
	}
	if id, ok := m.byName[idOrName]; ok {
		return m.containers[id]
	}
	return nil
}

func (m *mockDockerEngine) handleInspect(w http.ResponseWriter, idOrName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.lookupLocked(idOrName)
	if c == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container"}`))
		return
	}
	var resp containerInspect
	resp.ID = c.id
	resp.Image = c.image
	resp.Name = "/" + c.name
	resp.State.Running = c.running
	resp.State.Status = c.status
	resp.Config.Image = c.image
	resp.Config.User = c.user
	resp.Config.Labels = c.labels
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *mockDockerEngine) handleStart(w http.ResponseWriter, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.containers[id]
	if c == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	c.status = "running"
	c.running = true
	m.startCalls++
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockDockerEngine) handleDelete(w http.ResponseWriter, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteCalls = append(m.deleteCalls, id)
	c := m.containers[id]
	if c == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if !c.stickyDelete {
		delete(m.containers, id)
		if c.name != "" && m.byName[c.name] == id {
			delete(m.byName, c.name)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockDockerEngine) handleExecCreate(w http.ResponseWriter, r *http.Request, containerID string) {
	var req execCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"message":"bad exec request"}`, http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.containers[containerID] == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	m.nextExecID++
	eid := fmt.Sprintf("exec-%d", m.nextExecID)
	m.execs[eid] = &mockExec{id: eid, containerID: containerID, req: req}
	m.totalExecs++
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(execCreateResponse{ID: eid})
}

func (m *mockDockerEngine) handleExecStart(w http.ResponseWriter, r *http.Request, execID string) {
	var startReq execStartRequest
	_ = json.NewDecoder(r.Body).Decode(&startReq)

	m.mu.Lock()
	ex := m.execs[execID]
	if ex == nil {
		m.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	c := m.containers[ex.containerID]
	if c == nil {
		m.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	ex.started = true

	// Interactive foot launch exec (detached, user 10001:10003, /usr/bin/foot).
	if len(ex.req.Cmd) > 0 && ex.req.Cmd[0] == expectedAppExecutable {
		c.footExecCount++
		m.appExecCalls++
		if m.onAppExec != nil {
			m.onAppExec(c)
		} else {
			c.svcInspect = defaultHealthyServiceInspect()
			c.appInspect = defaultHealthyAppInspect()
		}
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}

	// Read-only inspection execs.
	var payload []byte
	switch ex.req.User {
	case serviceUserSpec:
		payload, _ = json.Marshal(c.svcInspect)
	case appUserSpec:
		payload, _ = json.Marshal(c.appInspect)
	}
	ex.exitCode = 0
	ex.stdout = payload
	m.mu.Unlock()

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encodeDockerStdout(payload))
}

func (m *mockDockerEngine) handleExecInspect(w http.ResponseWriter, execID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.execs[execID]
	if ex == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(execInspectResponse{
		ID:       ex.id,
		Running:  false,
		ExitCode: ex.exitCode,
	})
}

func newTestProvider(t *testing.T, eng *mockDockerEngine, opts ...func(*Config)) *Provider {
	t.Helper()
	cfg := Config{
		RunID:               "run-1",
		ImageID:             testPinnedImageID,
		HTTPClient:          eng.srv.Client(),
		BaseURL:             eng.srv.URL,
		InventoryTimeout:    2 * time.Second,
		InspectTimeout:      2 * time.Second,
		CreateTimeout:       5 * time.Second,
		DestroyTimeout:      2 * time.Second,
		ServiceReadyTimeout: 2 * time.Second,
		AppMapTimeout:       2 * time.Second,
		PollInterval:        10 * time.Millisecond,
	}
	for _, fn := range opts {
		fn(&cfg)
	}
	p, err := New(cfg)
	require.NoError(t, err)
	return p
}

func testCreateReq() desktop.ManagementCreateRequest {
	return desktop.ManagementCreateRequest{
		OperationID:  "op-1",
		AllocationID: "alloc-1",
		Incarnation:  1,
		ProjectID:    "proj-1",
		DesktopID:    "desk-1",
		Name:         "Desktop-1",
	}
}

func TestConfigValidation_ImmutableImageIDPin(t *testing.T) {
	badImages := []string{
		"",
		"desktop-linux-s1b:local",
		"sha256:1234",
		"sha256:" + strings.Repeat("A", 64), // uppercase rejected
		"gcr.io/proj/img@sha256:" + strings.Repeat("a", 64),
	}
	for _, img := range badImages {
		_, err := New(Config{RunID: "run-1", ImageID: img})
		assert.Error(t, err, "expected invalid image ID %q to be rejected", img)
	}
	_, err := New(Config{RunID: "", ImageID: testPinnedImageID})
	assert.Error(t, err)
	_, err = New(Config{RunID: "bad run/id", ImageID: testPinnedImageID})
	assert.Error(t, err)

	p, err := New(Config{RunID: "run-1", ImageID: testPinnedImageID})
	require.NoError(t, err)
	assert.NotNil(t, p)
}

func TestCreate_HealthyHardenedContainerAndMappedFoot(t *testing.T) {
	eng := newMockDockerEngine(t)
	p := newTestProvider(t, eng)

	req := testCreateReq()
	st, err := p.Create(context.Background(), req)
	require.NoError(t, err)
	assert.NotEmpty(t, st.InstanceID)
	assert.True(t, st.Present)
	assert.True(t, st.Running)
	assert.True(t, st.NonRootApp)
	assert.True(t, st.ProtectedDisplayReady)
	assert.True(t, st.InteractiveAppRunning)
	assert.Equal(t, req.OperationID, st.OperationID)
	assert.Equal(t, req.AllocationID, st.AllocationID)

	eng.mu.Lock()
	c := eng.containers[st.InstanceID]
	appCalls := eng.appExecCalls
	eng.mu.Unlock()
	require.NotNil(t, c)
	assert.Equal(t, 1, appCalls, "must launch exactly one fixed foot exec")
	assert.Equal(t, testPinnedImageID, c.image)
	assert.Equal(t, "10002:10002", c.user)
	assert.Equal(t, "none", c.hostConfig.NetworkMode)
	assert.Equal(t, []string{"ALL"}, c.hostConfig.CapDrop)
	assert.Equal(t, []string{"no-new-privileges:true"}, c.hostConfig.SecurityOpt)
	assert.Equal(t, []string{"10003"}, c.hostConfig.GroupAdd)
	assert.False(t, c.hostConfig.Privileged)
	assert.Equal(t, []string{"service"}, c.cmd)
	assert.Equal(t, ContainerName("run-1", "alloc-1"), c.name)
}

func TestCreate_PreStartRefusalVsUncertainError(t *testing.T) {
	t.Run("404_image_missing_is_definite_pre_start_refusal", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		eng.createStatus = http.StatusNotFound
		p := newTestProvider(t, eng)
		_, err := p.Create(context.Background(), testCreateReq())
		require.ErrorIs(t, err, desktop.ErrCreateRefusedBeforeStart)
	})

	t.Run("500_daemon_error_is_uncertain", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		eng.createStatus = http.StatusInternalServerError
		p := newTestProvider(t, eng)
		_, err := p.Create(context.Background(), testCreateReq())
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.NotErrorIs(t, err, desktop.ErrCreateRefusedBeforeStart)
	})
}

func TestCreate_NameConflict_ObserverInspectsOnlyAndRejectsMismatch(t *testing.T) {
	t.Run("matching_existing_container_recovers_without_second_exec", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		p := newTestProvider(t, eng)
		req := testCreateReq()

		st1, err := p.Create(context.Background(), req)
		require.NoError(t, err)
		eng.mu.Lock()
		assert.Equal(t, 1, eng.appExecCalls)
		eng.mu.Unlock()

		// Second Create hits HTTP 409 name conflict -> MUST inspect only, zero extra execs.
		st2, err := p.Create(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, st1.InstanceID, st2.InstanceID)
		eng.mu.Lock()
		assert.Equal(t, 1, eng.appExecCalls, "conflict observer must NEVER dispatch foot exec")
		eng.mu.Unlock()
	})

	t.Run("conflicting_operation_or_image_rejected_conservatively", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		p := newTestProvider(t, eng)
		req := testCreateReq()
		_, err := p.Create(context.Background(), req)
		require.NoError(t, err)

		// Different operation on same allocation -> conflict rejected.
		other := req
		other.OperationID = "op-different"
		_, err = p.Create(context.Background(), other)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		eng.mu.Lock()
		assert.Equal(t, 1, eng.appExecCalls)
		eng.mu.Unlock()
	})

	t.Run("multiple_containers_same_allocation_rejected", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		p := newTestProvider(t, eng)
		req := testCreateReq()
		st1, err := p.Create(context.Background(), req)
		require.NoError(t, err)

		// Inject a second container with the same allocation_id label.
		eng.mu.Lock()
		dupID := fmt.Sprintf("%064x", 999)
		eng.containers[dupID] = &mockContainer{
			id:      dupID,
			name:    "rogue-dup",
			image:   testPinnedImageID,
			status:  "running",
			running: true,
			labels: map[string]string{
				LabelManaged:      "true",
				LabelRunID:        "run-1",
				LabelAllocationID: req.AllocationID,
				LabelOperationID:  req.OperationID,
				LabelProjectID:    req.ProjectID,
				LabelDesktopID:    req.DesktopID,
				LabelIncarnation:  "1",
			},
		}
		eng.mu.Unlock()

		_, err = p.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.NotEmpty(t, st1.InstanceID)
		eng.mu.Lock()
		assert.Equal(t, 1, eng.appExecCalls)
		eng.mu.Unlock()
	})
}

func TestCreate_ConcurrentDuplicateAttempts_SingleAppLaunch(t *testing.T) {
	eng := newMockDockerEngine(t)
	p := newTestProvider(t, eng)
	req := testCreateReq()

	const workers = 4
	var wg sync.WaitGroup
	results := make([]desktop.ManagementInstanceStatus, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = p.Create(context.Background(), req)
		}(i)
	}
	close(start)
	wg.Wait()

	var canonicalID string
	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		if canonicalID == "" {
			canonicalID = results[i].InstanceID
		}
		assert.Equal(t, canonicalID, results[i].InstanceID)
	}
	eng.mu.Lock()
	assert.Len(t, eng.containers, 1)
	assert.Equal(t, 1, eng.startCalls, "only the winning container creator may start the container")
	assert.Equal(t, 1, eng.appExecCalls, "only the winning container creator may launch foot")
	eng.mu.Unlock()
}

func TestCreate_InterruptionsBeforeAndAfterAppDispatch_NoRepeatExec(t *testing.T) {
	t.Run("interrupted_before_app_dispatch_retry_inspects_only", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		p1 := newTestProvider(t, eng, func(c *Config) {
			c.BeforeAppDispatch = func(context.Context, string, desktop.ManagementCreateRequest) error {
				return errors.New("interrupted before foot dispatch")
			}
		})
		req := testCreateReq()
		st1, err := p1.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.NotEmpty(t, st1.InstanceID)
		eng.mu.Lock()
		assert.Zero(t, eng.appExecCalls)
		eng.mu.Unlock()

		// Retry with a fresh provider (cold reconstruction): hits 409 conflict,
		// MUST inspect only (no check-then-exec retry!) and stay uncertain.
		p2 := newTestProvider(t, eng, func(c *Config) {
			c.AppMapTimeout = 80 * time.Millisecond
		})
		_, err = p2.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		eng.mu.Lock()
		assert.Zero(t, eng.appExecCalls, "retry must NEVER perform check-then-exec after conflict")
		eng.mu.Unlock()
	})

	t.Run("interrupted_after_app_dispatch_before_mapping_recovers_via_inspect_only", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		// App launches, maps slightly later; creator faults right after dispatch.
		eng.onAppExec = func(c *mockContainer) {
			// Initially unmapped (blank compositor).
			c.svcInspect = serviceInspectResult{DisplayReady: true, SwayIPCOK: true}
			c.appInspect = appProcInspectResult{}
		}
		p1 := newTestProvider(t, eng, func(c *Config) {
			c.AfterAppDispatch = func(context.Context, string, desktop.ManagementCreateRequest) error {
				return errors.New("lost reply right after foot dispatch")
			}
		})
		req := testCreateReq()
		st1, err := p1.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		require.NotEmpty(t, st1.InstanceID)
		eng.mu.Lock()
		assert.Equal(t, 1, eng.appExecCalls)
		eng.mu.Unlock()

		// While foot is still unmapped, retry stays uncertain with zero extra execs.
		p2 := newTestProvider(t, eng, func(c *Config) {
			c.AppMapTimeout = 60 * time.Millisecond
		})
		_, err = p2.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		eng.mu.Lock()
		assert.Equal(t, 1, eng.appExecCalls)
		// Now foot finishes mapping on Sway.
		eng.containers[st1.InstanceID].svcInspect = defaultHealthyServiceInspect()
		eng.containers[st1.InstanceID].appInspect = defaultHealthyAppInspect()
		eng.mu.Unlock()

		// Exact retry recovers via inspection ONLY (still 1 foot exec total).
		st3, err := p2.Create(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, st1.InstanceID, st3.InstanceID)
		assert.True(t, st3.InteractiveAppRunning)
		eng.mu.Lock()
		assert.Equal(t, 1, eng.appExecCalls)
		eng.mu.Unlock()
	})
}

func TestInspect_NegativeControls(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(c *mockContainer)
		wantDisplay bool
		wantNonRoot bool
		wantApp     bool
		wantReason  string
	}{
		{
			name: "missing_foot_blank_compositor",
			mutate: func(c *mockContainer) {
				c.svcInspect = serviceInspectResult{DisplayReady: true, SwayIPCOK: true, Nodes: nil}
				c.appInspect = appProcInspectResult{}
			},
			wantDisplay: true, wantNonRoot: true, wantApp: false, wantReason: desktop.ReasonAppNotReady,
		},
		{
			name: "unmapped_foot_not_visible",
			mutate: func(c *mockContainer) {
				c.svcInspect = defaultHealthyServiceInspect()
				c.svcInspect.Nodes[0].Visible = false
			},
			wantDisplay: true, wantNonRoot: true, wantApp: false, wantReason: desktop.ReasonAppNotReady,
		},
		{
			name: "wrong_executable_spoofing_app_id",
			mutate: func(c *mockContainer) {
				c.svcInspect = defaultHealthyServiceInspect()
				c.appInspect = defaultHealthyAppInspect()
				c.appInspect.Procs[0].Exe = "/usr/bin/python3"
			},
			wantDisplay: true, wantNonRoot: true, wantApp: false, wantReason: desktop.ReasonAppNotReady,
		},
		{
			name: "wrong_uid_10002_service_process",
			mutate: func(c *mockContainer) {
				c.svcInspect = defaultHealthyServiceInspect()
				c.svcInspect.Nodes[0].UIDReal = 10002
				c.svcInspect.Nodes[0].UIDEff = 10002
				c.appInspect = appProcInspectResult{Procs: []appProcInfo{{PID: 42, Readable: false, Error: "EACCES"}}}
			},
			wantDisplay: true, wantNonRoot: true, wantApp: false, wantReason: desktop.ReasonAppNotReady,
		},
		{
			name: "root_uid_0_node",
			mutate: func(c *mockContainer) {
				c.svcInspect = defaultHealthyServiceInspect()
				c.svcInspect.Nodes[0].UIDReal = 0
				c.svcInspect.Nodes[0].UIDEff = 0
			},
			wantDisplay: true, wantNonRoot: false, wantApp: false, wantReason: desktop.ReasonAppNotNonRoot,
		},
		{
			name: "wrong_wayland_display",
			mutate: func(c *mockContainer) {
				c.svcInspect = defaultHealthyServiceInspect()
				c.appInspect = defaultHealthyAppInspect()
				c.appInspect.Procs[0].WaylandDisplay = "wayland-0"
			},
			wantDisplay: true, wantNonRoot: true, wantApp: false, wantReason: desktop.ReasonAppNotReady,
		},
		{
			name: "protected_display_not_ready",
			mutate: func(c *mockContainer) {
				c.svcInspect = serviceInspectResult{DisplayReady: false, SwayIPCOK: true}
			},
			wantDisplay: false, wantNonRoot: true, wantApp: false, wantReason: desktop.ReasonDisplayNotReady,
		},
		{
			name: "image_id_mismatch",
			mutate: func(c *mockContainer) {
				c.image = "sha256:" + strings.Repeat("f", 64)
			},
			wantDisplay: false, wantNonRoot: false, wantApp: false, wantReason: desktop.ReasonIdentityMismatch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newMockDockerEngine(t)
			p := newTestProvider(t, eng)
			st, err := p.Create(context.Background(), testCreateReq())
			require.NoError(t, err)

			eng.mu.Lock()
			tc.mutate(eng.containers[st.InstanceID])
			eng.mu.Unlock()

			got, err := p.Inspect(context.Background(), st.InstanceID)
			require.NoError(t, err)
			assert.True(t, got.Present)
			assert.Equal(t, tc.wantDisplay, got.ProtectedDisplayReady)
			assert.Equal(t, tc.wantNonRoot, got.NonRootApp)
			assert.Equal(t, tc.wantApp, got.InteractiveAppRunning)
			assert.Equal(t, tc.wantReason, got.ReasonCode)
		})
	}
}

func TestInventory_LightweightAndScopedToRunID(t *testing.T) {
	eng := newMockDockerEngine(t)
	p := newTestProvider(t, eng)
	st, err := p.Create(context.Background(), testCreateReq())
	require.NoError(t, err)

	// Add a container belonging to another RunID; Inventory must ignore it.
	eng.mu.Lock()
	otherID := fmt.Sprintf("%064x", 777)
	eng.containers[otherID] = &mockContainer{
		id:      otherID,
		name:    "other-run",
		image:   testPinnedImageID,
		status:  "running",
		running: true,
		labels: map[string]string{
			LabelManaged:      "true",
			LabelRunID:        "run-other",
			LabelAllocationID: "alloc-other",
		},
	}
	execsBefore := eng.totalExecs
	eng.mu.Unlock()

	entries, err := p.Inventory(context.Background())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, st.InstanceID, entries[0].InstanceID)
	assert.Equal(t, "alloc-1", entries[0].AllocationID)
	assert.Equal(t, "op-1", entries[0].OperationID)
	assert.True(t, entries[0].Running)

	eng.mu.Lock()
	assert.Equal(t, execsBefore, eng.totalExecs, "Inventory must NEVER execute commands inside containers")
	eng.mu.Unlock()
}

func TestDestroyInstance_ConditionalFencing(t *testing.T) {
	eng := newMockDockerEngine(t)
	p := newTestProvider(t, eng)
	req := testCreateReq()
	st, err := p.Create(context.Background(), req)
	require.NoError(t, err)

	expected := desktop.ManagementInstanceIdentity{
		InstanceID:   st.InstanceID,
		AllocationID: req.AllocationID,
		DesktopID:    req.DesktopID,
		ProjectID:    req.ProjectID,
		Incarnation:  req.Incarnation,
		OperationID:  req.OperationID,
	}

	// Mismatched operation ID must NOT issue DELETE.
	wrongOp := expected
	wrongOp.OperationID = "op-other"
	err = p.DestroyInstance(context.Background(), st.InstanceID, wrongOp)
	require.ErrorIs(t, err, desktop.ErrOperationMismatch)
	eng.mu.Lock()
	assert.Empty(t, eng.deleteCalls)
	eng.mu.Unlock()

	// Sticky delete (container still present after DELETE) fails closed.
	eng.mu.Lock()
	eng.containers[st.InstanceID].stickyDelete = true
	eng.mu.Unlock()
	err = p.DestroyInstance(context.Background(), st.InstanceID, expected)
	require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)

	// Matched delete removes exact instance ID and confirms 404 absence.
	eng.mu.Lock()
	eng.containers[st.InstanceID].stickyDelete = false
	eng.deleteCalls = nil
	eng.mu.Unlock()
	require.NoError(t, p.DestroyInstance(context.Background(), st.InstanceID, expected))
	eng.mu.Lock()
	assert.Equal(t, []string{st.InstanceID}, eng.deleteCalls)
	assert.Empty(t, eng.containers)
	eng.mu.Unlock()

	// Idempotent on already-absent instance (404 on pre-inspect, zero DELETE calls).
	eng.mu.Lock()
	eng.deleteCalls = nil
	eng.mu.Unlock()
	require.NoError(t, p.DestroyInstance(context.Background(), st.InstanceID, expected))
	eng.mu.Lock()
	assert.Empty(t, eng.deleteCalls)
	eng.mu.Unlock()
}

func TestPerCallTimeouts(t *testing.T) {
	eng := newMockDockerEngine(t)
	eng.delay = 250 * time.Millisecond
	p := newTestProvider(t, eng, func(c *Config) {
		c.InventoryTimeout = 40 * time.Millisecond
		c.InspectTimeout = 40 * time.Millisecond
		c.CreateTimeout = 40 * time.Millisecond
		c.DestroyTimeout = 40 * time.Millisecond
	})

	_, err := p.Inventory(context.Background())
	require.ErrorIs(t, err, context.DeadlineExceeded)

	_, err = p.Inspect(context.Background(), fmt.Sprintf("%064x", 1))
	require.ErrorIs(t, err, context.DeadlineExceeded)

	_, err = p.Create(context.Background(), testCreateReq())
	require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)

	err = p.DestroyInstance(context.Background(), fmt.Sprintf("%064x", 1), desktop.ManagementInstanceIdentity{
		InstanceID:   fmt.Sprintf("%064x", 1),
		AllocationID: "alloc-1",
		OperationID:  "op-1",
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestOwnershipGuards_RequireManagedLabel(t *testing.T) {
	eng := newMockDockerEngine(t)
	var createdIDs []string
	p := newTestProvider(t, eng, func(c *Config) {
		c.OnContainerCreated = func(id string) {
			createdIDs = append(createdIDs, id)
		}
	})

	req := testCreateReq()
	st, err := p.Create(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, []string{st.InstanceID}, createdIDs)

	// Remove the managed label while keeping all other labels and image intact.
	eng.mu.Lock()
	delete(eng.containers[st.InstanceID].labels, LabelManaged)
	eng.mu.Unlock()

	// Inspect must reject with ReasonIdentityMismatch and withhold readiness.
	got, err := p.Inspect(context.Background(), st.InstanceID)
	require.NoError(t, err)
	assert.True(t, got.Present)
	assert.False(t, got.InteractiveAppRunning)
	assert.Equal(t, desktop.ReasonIdentityMismatch, got.ReasonCode)

	// Name-conflict observer in Create must reject conservatively without launching app.
	_, err = p.Create(context.Background(), req)
	require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
	eng.mu.Lock()
	assert.Equal(t, 1, eng.appExecCalls)
	eng.mu.Unlock()

	// Conditional DestroyInstance must refuse and issue ZERO DELETE calls.
	err = p.DestroyInstance(context.Background(), st.InstanceID, desktop.ManagementInstanceIdentity{
		InstanceID:   st.InstanceID,
		AllocationID: req.AllocationID,
		DesktopID:    req.DesktopID,
		ProjectID:    req.ProjectID,
		Incarnation:  req.Incarnation,
		OperationID:  req.OperationID,
	})
	require.ErrorIs(t, err, desktop.ErrOperationMismatch)
	eng.mu.Lock()
	assert.Empty(t, eng.deleteCalls)
	eng.mu.Unlock()
}

type recordedHTTPCall struct {
	Method string
	Path   string
	Status int
	Body   []byte
}

type testRecordingTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	calls   []recordedHTTPCall
	onAfter func(method, path string, status int, body []byte)
}

func (rt *testRecordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if rerr != nil {
		return nil, rerr
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))

	rt.mu.Lock()
	rt.calls = append(rt.calls, recordedHTTPCall{
		Method: req.Method,
		Path:   req.URL.Path,
		Status: resp.StatusCode,
		Body:   append([]byte(nil), body...),
	})
	cb := rt.onAfter
	rt.mu.Unlock()

	if cb != nil {
		cb(req.Method, req.URL.Path, resp.StatusCode, body)
	}
	return resp, nil
}

func (rt *testRecordingTransport) snapshot() []recordedHTTPCall {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	out := make([]recordedHTTPCall, len(rt.calls))
	copy(out, rt.calls)
	return out
}

func TestCreate_ConflictObserver_PreStartCreated_DeterministicRecovery(t *testing.T) {
	eng := newMockDockerEngine(t)
	req := testCreateReq()
	expectedName := ContainerName("run-1", req.AllocationID)

	createdCh := make(chan string, 1)
	releaseStartCh := make(chan struct{})
	var releaseOnce sync.Once
	releaseStart := func() { releaseOnce.Do(func() { close(releaseStartCh) }) }

	var (
		sawListCreated         bool
		sawNameInspectCreated  bool
		sawExactInspectCreated bool
		obsMu                  sync.Mutex
	)

	winnerRT := &testRecordingTransport{base: eng.srv.Client().Transport}
	observerRT := &testRecordingTransport{
		base: eng.srv.Client().Transport,
		onAfter: func(method, path string, status int, body []byte) {
			if method != http.MethodGet || status != http.StatusOK {
				return
			}
			if strings.HasSuffix(path, "/containers/json") {
				var list []containerSummary
				if json.Unmarshal(body, &list) == nil && len(list) == 1 && list[0].State == "created" {
					obsMu.Lock()
					sawListCreated = true
					obsMu.Unlock()
				}
				return
			}
			if strings.HasSuffix(path, "/json") {
				var insp containerInspect
				if json.Unmarshal(body, &insp) == nil && insp.State.Status == "created" && !insp.State.Running {
					obsMu.Lock()
					if strings.Contains(path, "/containers/"+expectedName+"/json") {
						sawNameInspectCreated = true
					} else if insp.ID != "" && strings.Contains(path, "/containers/"+insp.ID+"/json") {
						sawExactInspectCreated = true
						obsMu.Unlock()
						releaseStart()
						return
					}
					obsMu.Unlock()
				}
			}
		},
	}

	winnerProvider := newTestProvider(t, eng, func(c *Config) {
		c.HTTPClient = &http.Client{Transport: winnerRT}
		c.OnContainerCreated = func(containerID string) {
			createdCh <- containerID
			select {
			case <-releaseStartCh:
			case <-time.After(1 * time.Second):
			}
		}
	})
	observerProvider := newTestProvider(t, eng, func(c *Config) {
		c.HTTPClient = &http.Client{Transport: observerRT}
	})

	var wg sync.WaitGroup
	var winSt, obsSt desktop.ManagementInstanceStatus
	var winErr, obsErr error

	wg.Add(1)
	go func() {
		defer wg.Done()
		winSt, winErr = winnerProvider.Create(context.Background(), req)
	}()

	createdID := <-createdCh

	wg.Add(1)
	go func() {
		defer wg.Done()
		obsSt, obsErr = observerProvider.Create(context.Background(), req)
		releaseStart()
	}()

	wg.Wait()

	require.NoError(t, winErr)
	require.NoError(t, obsErr)
	assert.Equal(t, createdID, winSt.InstanceID)
	assert.Equal(t, createdID, obsSt.InstanceID)
	assert.True(t, obsSt.Present)
	assert.True(t, obsSt.Running)
	assert.True(t, obsSt.NonRootApp)
	assert.True(t, obsSt.ProtectedDisplayReady)
	assert.True(t, obsSt.InteractiveAppRunning)

	obsMu.Lock()
	assert.True(t, sawListCreated, "observer must observe State=created on /containers/json")
	assert.True(t, sawNameInspectCreated, "observer must observe Status=created on initial name inspect")
	assert.True(t, sawExactInspectCreated, "observer must observe Status=created on exact-ID inspect before winner starts")
	obsMu.Unlock()

	// Verify observer performed zero mutations (no /start, no /usr/bin/foot exec)
	// and never re-inspected by container name after the initial name lookup.
	nameInspects := 0
	exactIDInspects := 0
	for _, call := range observerRT.snapshot() {
		assert.False(t, call.Method == http.MethodPost && strings.HasSuffix(call.Path, "/start") && strings.Contains(call.Path, "/containers/"),
			"observer must never start the container")
		if call.Method == http.MethodGet && strings.Contains(call.Path, "/containers/"+expectedName+"/json") {
			nameInspects++
		}
		if call.Method == http.MethodGet && strings.Contains(call.Path, "/containers/"+createdID+"/json") {
			exactIDInspects++
		}
	}
	assert.Equal(t, 1, nameInspects, "observer must inspect by name exactly once")
	assert.GreaterOrEqual(t, exactIDInspects, 2, "observer must inspect by exact immutable ID before returning ready")

	eng.mu.Lock()
	assert.Len(t, eng.containers, 1)
	assert.Equal(t, 1, eng.startCalls, "only the winning creator may start the container")
	assert.Equal(t, 1, eng.appExecCalls, "only the winning creator may dispatch /usr/bin/foot")
	eng.mu.Unlock()
}

func TestCreate_ConflictObserver_ZeroInventoryMatches_PositiveNameInspectSucceeds(t *testing.T) {
	eng := newMockDockerEngine(t)
	req := testCreateReq()

	// Pre-create container in "created" state without starting it.
	eng.mu.Lock()
	id := fmt.Sprintf("%064x", 10)
	name := ContainerName("run-1", req.AllocationID)
	eng.containers[id] = &mockContainer{
		id:         id,
		name:       name,
		image:      testPinnedImageID,
		user:       serviceUserSpec,
		cmd:        []string{"service"},
		status:     "created",
		running:    false,
		svcInspect: defaultHealthyServiceInspect(),
		appInspect: defaultHealthyAppInspect(),
		labels: map[string]string{
			LabelManaged:      "true",
			LabelRunID:        "run-1",
			LabelProjectID:    req.ProjectID,
			LabelDesktopID:    req.DesktopID,
			LabelAllocationID: req.AllocationID,
			LabelOperationID:  req.OperationID,
			LabelIncarnation:  "1",
			LabelName:         req.Name,
		},
	}
	eng.byName[name] = id
	eng.mu.Unlock()

	var exactInspects int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if idx := strings.Index(path, "/containers"); idx >= 0 {
			path = path[idx:]
		}
		if r.Method == http.MethodGet && path == "/containers/json" {
			// Simulate zero inventory matches.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
			return
		}
		if r.Method == http.MethodGet && path == "/containers/"+id+"/json" {
			mu.Lock()
			exactInspects++
			n := exactInspects
			mu.Unlock()
			if n >= 2 {
				eng.mu.Lock()
				eng.containers[id].status = "running"
				eng.containers[id].running = true
				eng.mu.Unlock()
			}
		}
		eng.handle(w, r)
	}))
	defer srv.Close()

	p, err := New(Config{
		RunID:        "run-1",
		ImageID:      testPinnedImageID,
		HTTPClient:   srv.Client(),
		BaseURL:      srv.URL,
		PollInterval: 5 * time.Millisecond,
	})
	require.NoError(t, err)

	st, err := p.Create(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, id, st.InstanceID)
	assert.True(t, st.Running)
	assert.True(t, st.InteractiveAppRunning)
	eng.mu.Lock()
	assert.Equal(t, 0, eng.startCalls)
	assert.Equal(t, 0, eng.appExecCalls)
	eng.mu.Unlock()
}

func TestCreate_ConflictObserver_InventoryToNameContinuity(t *testing.T) {
	req := testCreateReq()
	name := ContainerName("run-1", req.AllocationID)
	idA := fmt.Sprintf("%064x", 0xaa)
	idB := fmt.Sprintf("%064x", 0xbb)
	labels := map[string]string{
		LabelManaged:      "true",
		LabelRunID:        "run-1",
		LabelProjectID:    req.ProjectID,
		LabelDesktopID:    req.DesktopID,
		LabelAllocationID: req.AllocationID,
		LabelOperationID:  req.OperationID,
		LabelIncarnation:  "1",
		LabelName:         req.Name,
	}

	t.Run("inventory_id_A_to_name_id_B_rejected", func(t *testing.T) {
		var exactInspects, execs, starts int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if idx := strings.Index(path, "/containers"); idx >= 0 {
				path = path[idx:]
			}
			switch {
			case r.Method == http.MethodPost && path == "/containers/create":
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":"Conflict"}`))
			case r.Method == http.MethodGet && path == "/containers/json":
				_ = json.NewEncoder(w).Encode([]containerSummary{{
					ID: idA, Names: []string{"/" + name}, Image: testPinnedImageID, ImageID: testPinnedImageID, State: "created", Labels: labels,
				}})
			case r.Method == http.MethodGet && path == "/containers/"+name+"/json":
				var insp containerInspect
				insp.ID = idB
				insp.Image = testPinnedImageID
				insp.Name = "/" + name
				insp.State.Status = "created"
				insp.State.Running = false
				insp.Config.Labels = labels
				_ = json.NewEncoder(w).Encode(insp)
			case r.Method == http.MethodGet && strings.HasSuffix(path, "/json"):
				exactInspects++
				w.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodPost && strings.HasSuffix(path, "/start"):
				starts++
				w.WriteHeader(http.StatusInternalServerError)
			default:
				execs++
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		p, err := New(Config{
			RunID:         "run-1",
			ImageID:       testPinnedImageID,
			HTTPClient:    srv.Client(),
			BaseURL:       srv.URL,
			AppMapTimeout: 2 * time.Second,
			PollInterval:  10 * time.Millisecond,
		})
		require.NoError(t, err)

		start := time.Now()
		_, err = p.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.Less(t, time.Since(start), 500*time.Millisecond)
		assert.Zero(t, exactInspects)
		assert.Zero(t, starts)
		assert.Zero(t, execs)
	})

	t.Run("inventory_running_to_name_created_regression_rejected", func(t *testing.T) {
		var exactInspects, execs, starts int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if idx := strings.Index(path, "/containers"); idx >= 0 {
				path = path[idx:]
			}
			switch {
			case r.Method == http.MethodPost && path == "/containers/create":
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":"Conflict"}`))
			case r.Method == http.MethodGet && path == "/containers/json":
				_ = json.NewEncoder(w).Encode([]containerSummary{{
					ID: idA, Names: []string{"/" + name}, Image: testPinnedImageID, ImageID: testPinnedImageID, State: "running", Labels: labels,
				}})
			case r.Method == http.MethodGet && path == "/containers/"+name+"/json":
				var insp containerInspect
				insp.ID = idA
				insp.Image = testPinnedImageID
				insp.Name = "/" + name
				insp.State.Status = "created"
				insp.State.Running = false
				insp.Config.Labels = labels
				_ = json.NewEncoder(w).Encode(insp)
			case r.Method == http.MethodGet && strings.HasSuffix(path, "/json"):
				exactInspects++
				w.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodPost && strings.HasSuffix(path, "/start"):
				starts++
				w.WriteHeader(http.StatusInternalServerError)
			default:
				execs++
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		p, err := New(Config{
			RunID:         "run-1",
			ImageID:       testPinnedImageID,
			HTTPClient:    srv.Client(),
			BaseURL:       srv.URL,
			AppMapTimeout: 2 * time.Second,
			PollInterval:  10 * time.Millisecond,
		})
		require.NoError(t, err)

		start := time.Now()
		_, err = p.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.Less(t, time.Since(start), 500*time.Millisecond)
		assert.Zero(t, exactInspects)
		assert.Zero(t, starts)
		assert.Zero(t, execs)
	})
}

func TestCreate_ConflictObserver_409ThenName404_Unconfirmed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if idx := strings.Index(path, "/containers"); idx >= 0 {
			path = path[idx:]
		}
		switch {
		case r.Method == http.MethodPost && path == "/containers/create":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"Conflict"}`))
		case r.Method == http.MethodGet && path == "/containers/json":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/json"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p, err := New(Config{
		RunID:      "run-1",
		ImageID:    testPinnedImageID,
		HTTPClient: srv.Client(),
		BaseURL:    srv.URL,
	})
	require.NoError(t, err)

	_, err = p.Create(context.Background(), testCreateReq())
	require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
}

func TestCreate_ConflictObserver_TerminalUnknownContradictoryStates_FailClosedPromptly(t *testing.T) {
	req := testCreateReq()
	name := ContainerName("run-1", req.AllocationID)
	badStates := []struct {
		name    string
		status  string
		running bool
	}{
		{name: "exited", status: "exited", running: false},
		{name: "dead", status: "dead", running: false},
		{name: "paused_running_true", status: "paused", running: true},
		{name: "restarting_running_true", status: "restarting", running: true},
		{name: "removing", status: "removing", running: false},
		{name: "empty_unknown", status: "", running: false},
		{name: "contradictory_exited_running_true", status: "exited", running: true},
		{name: "contradictory_created_running_true", status: "created", running: true},
		{name: "contradictory_running_running_false", status: "running", running: false},
		{name: "contradictory_empty_running_true", status: "", running: true},
	}

	for _, phase := range []string{"initial_name_inspect", "mid_wait_after_created"} {
		for _, tc := range badStates {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				eng := newMockDockerEngine(t)
				id := fmt.Sprintf("%064x", 20)
				initStatus := tc.status
				initRunning := tc.running
				if phase == "mid_wait_after_created" {
					initStatus = "created"
					initRunning = false
				}
				eng.mu.Lock()
				eng.containers[id] = &mockContainer{
					id:         id,
					name:       name,
					image:      testPinnedImageID,
					status:     initStatus,
					running:    initRunning,
					svcInspect: defaultHealthyServiceInspect(),
					appInspect: defaultHealthyAppInspect(),
					labels: map[string]string{
						LabelManaged:      "true",
						LabelRunID:        "run-1",
						LabelProjectID:    req.ProjectID,
						LabelDesktopID:    req.DesktopID,
						LabelAllocationID: req.AllocationID,
						LabelOperationID:  req.OperationID,
						LabelIncarnation:  "1",
						LabelName:         req.Name,
					},
				}
				eng.byName[name] = id
				eng.mu.Unlock()

				var exactCalls int
				var mu sync.Mutex
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path := r.URL.Path
					if idx := strings.Index(path, "/containers"); idx >= 0 {
						path = path[idx:]
					}
					if phase == "mid_wait_after_created" && r.Method == http.MethodGet && path == "/containers/"+id+"/json" {
						mu.Lock()
						exactCalls++
						n := exactCalls
						mu.Unlock()
						if n >= 2 {
							eng.mu.Lock()
							eng.containers[id].status = tc.status
							eng.containers[id].running = tc.running
							eng.mu.Unlock()
						}
					}
					eng.handle(w, r)
				}))
				defer srv.Close()

				p, err := New(Config{
					RunID:         "run-1",
					ImageID:       testPinnedImageID,
					HTTPClient:    srv.Client(),
					BaseURL:       srv.URL,
					AppMapTimeout: 2 * time.Second,
					PollInterval:  10 * time.Millisecond,
				})
				require.NoError(t, err)

				start := time.Now()
				_, err = p.Create(context.Background(), req)
				require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
				assert.Less(t, time.Since(start), 500*time.Millisecond, "terminal/invalid state must fail promptly without waiting out AppMapTimeout")
				eng.mu.Lock()
				assert.Equal(t, 0, eng.startCalls)
				assert.Equal(t, 0, eng.appExecCalls)
				assert.Equal(t, 0, eng.totalExecs, "must not run readiness execs on non-running/invalid state")
				eng.mu.Unlock()
			})
		}
	}
}

func TestCreate_ConflictObserver_RunningToCreatedRegression_FailClosedPromptly(t *testing.T) {
	req := testCreateReq()
	name := ContainerName("run-1", req.AllocationID)

	t.Run("name_running_then_exact_id_created", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		id := fmt.Sprintf("%064x", 30)
		eng.mu.Lock()
		eng.containers[id] = &mockContainer{
			id:      id,
			name:    name,
			image:   testPinnedImageID,
			status:  "running",
			running: true,
			labels: map[string]string{
				LabelManaged:      "true",
				LabelRunID:        "run-1",
				LabelProjectID:    req.ProjectID,
				LabelDesktopID:    req.DesktopID,
				LabelAllocationID: req.AllocationID,
				LabelOperationID:  req.OperationID,
				LabelIncarnation:  "1",
				LabelName:         req.Name,
			},
		}
		eng.byName[name] = id
		eng.mu.Unlock()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if idx := strings.Index(path, "/containers"); idx >= 0 {
				path = path[idx:]
			}
			if r.Method == http.MethodGet && path == "/containers/"+id+"/json" {
				eng.mu.Lock()
				eng.containers[id].status = "created"
				eng.containers[id].running = false
				eng.mu.Unlock()
			}
			eng.handle(w, r)
		}))
		defer srv.Close()

		p, err := New(Config{
			RunID:         "run-1",
			ImageID:       testPinnedImageID,
			HTTPClient:    srv.Client(),
			BaseURL:       srv.URL,
			AppMapTimeout: 2 * time.Second,
			PollInterval:  10 * time.Millisecond,
		})
		require.NoError(t, err)

		start := time.Now()
		_, err = p.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.Less(t, time.Since(start), 500*time.Millisecond)
		eng.mu.Lock()
		assert.Equal(t, 0, eng.startCalls)
		assert.Equal(t, 0, eng.appExecCalls)
		eng.mu.Unlock()
	})

	t.Run("created_then_running_with_probe_error_then_created", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		id := fmt.Sprintf("%064x", 31)
		eng.mu.Lock()
		eng.containers[id] = &mockContainer{
			id:      id,
			name:    name,
			image:   testPinnedImageID,
			status:  "created",
			running: false,
			labels: map[string]string{
				LabelManaged:      "true",
				LabelRunID:        "run-1",
				LabelProjectID:    req.ProjectID,
				LabelDesktopID:    req.DesktopID,
				LabelAllocationID: req.AllocationID,
				LabelOperationID:  req.OperationID,
				LabelIncarnation:  "1",
				LabelName:         req.Name,
			},
		}
		eng.byName[name] = id
		eng.mu.Unlock()

		var mu sync.Mutex
		var exactInspectCount int
		var failedProbeCount int

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if idx := strings.Index(path, "/containers"); idx >= 0 {
				path = path[idx:]
			} else if idx := strings.Index(path, "/exec"); idx >= 0 {
				path = path[idx:]
			}
			if r.Method == http.MethodGet && path == "/containers/"+id+"/json" {
				mu.Lock()
				exactInspectCount++
				n := exactInspectCount
				mu.Unlock()
				eng.mu.Lock()
				switch n {
				case 1:
					eng.containers[id].status = "created"
					eng.containers[id].running = false
				case 2:
					eng.containers[id].status = "running"
					eng.containers[id].running = true
				default:
					// Regression to created after running was observed (with failed probe).
					eng.containers[id].status = "created"
					eng.containers[id].running = false
				}
				eng.mu.Unlock()
			}
			if r.Method == http.MethodPost && path == "/containers/"+id+"/exec" {
				mu.Lock()
				failedProbeCount++
				mu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"transient exec probe error"}`))
				return
			}
			eng.handle(w, r)
		}))
		defer srv.Close()

		p, err := New(Config{
			RunID:         "run-1",
			ImageID:       testPinnedImageID,
			HTTPClient:    srv.Client(),
			BaseURL:       srv.URL,
			AppMapTimeout: 2 * time.Second,
			PollInterval:  10 * time.Millisecond,
		})
		require.NoError(t, err)

		start := time.Now()
		_, err = p.Create(context.Background(), req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.Less(t, time.Since(start), 500*time.Millisecond, "seenRunning must stay latched across probe error so regression fails promptly")
		mu.Lock()
		assert.Equal(t, 1, failedProbeCount, "expected readiness probe error to occur on the running observation")
		assert.Equal(t, 3, exactInspectCount, "expected prompt rejection on the 3rd exact-ID inspect")
		mu.Unlock()
		eng.mu.Lock()
		assert.Equal(t, 0, eng.startCalls)
		assert.Equal(t, 0, eng.appExecCalls)
		eng.mu.Unlock()
	})
}

func TestCreate_ConflictObserver_VanishedID_NoNameReadoption(t *testing.T) {
	eng := newMockDockerEngine(t)
	req := testCreateReq()
	name := ContainerName("run-1", req.AllocationID)
	idA := fmt.Sprintf("%064x", 40)
	idB := fmt.Sprintf("%064x", 41)
	labels := map[string]string{
		LabelManaged:      "true",
		LabelRunID:        "run-1",
		LabelProjectID:    req.ProjectID,
		LabelDesktopID:    req.DesktopID,
		LabelAllocationID: req.AllocationID,
		LabelOperationID:  req.OperationID,
		LabelIncarnation:  "1",
		LabelName:         req.Name,
	}

	eng.mu.Lock()
	eng.containers[idA] = &mockContainer{
		id:      idA,
		name:    name,
		image:   testPinnedImageID,
		status:  "created",
		running: false,
		labels:  labels,
	}
	eng.byName[name] = idA
	eng.mu.Unlock()

	var mu sync.Mutex
	var nameInspects int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if idx := strings.Index(path, "/containers"); idx >= 0 {
			path = path[idx:]
		}
		if r.Method == http.MethodGet && path == "/containers/"+name+"/json" {
			mu.Lock()
			nameInspects++
			mu.Unlock()
		}
		if r.Method == http.MethodGet && path == "/containers/"+idA+"/json" {
			// Delete idA and install a healthy replacement idB under the same name.
			eng.mu.Lock()
			delete(eng.containers, idA)
			eng.containers[idB] = &mockContainer{
				id:         idB,
				name:       name,
				image:      testPinnedImageID,
				status:     "running",
				running:    true,
				svcInspect: defaultHealthyServiceInspect(),
				appInspect: defaultHealthyAppInspect(),
				labels:     labels,
			}
			eng.byName[name] = idB
			eng.mu.Unlock()
		}
		eng.handle(w, r)
	}))
	defer srv.Close()

	p, err := New(Config{
		RunID:         "run-1",
		ImageID:       testPinnedImageID,
		HTTPClient:    srv.Client(),
		BaseURL:       srv.URL,
		AppMapTimeout: 2 * time.Second,
		PollInterval:  10 * time.Millisecond,
	})
	require.NoError(t, err)

	start := time.Now()
	st, err := p.Create(context.Background(), req)
	require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
	assert.False(t, st.Present)
	assert.Equal(t, desktop.ReasonInstanceAbsent, st.ReasonCode)
	assert.Less(t, time.Since(start), 500*time.Millisecond)
	mu.Lock()
	assert.Equal(t, 1, nameInspects, "must never re-lookup or adopt replacement by name after disappearance")
	mu.Unlock()
}

func TestCreate_ConflictObserver_MidWaitIdentityMismatch_BeforeReadinessExec(t *testing.T) {
	req := testCreateReq()
	name := ContainerName("run-1", req.AllocationID)
	cases := []struct {
		name   string
		mutate func(c *mockContainer)
	}{
		{name: "id_replaced", mutate: func(c *mockContainer) { c.id = fmt.Sprintf("%064x", 9999) }},
		{name: "image_changed", mutate: func(c *mockContainer) { c.image = "sha256:" + strings.Repeat("e", 64) }},
		{name: "managed_removed", mutate: func(c *mockContainer) { delete(c.labels, LabelManaged) }},
		{name: "run_id_changed", mutate: func(c *mockContainer) { c.labels[LabelRunID] = "run-other" }},
		{name: "project_id_changed", mutate: func(c *mockContainer) { c.labels[LabelProjectID] = "proj-other" }},
		{name: "desktop_id_changed", mutate: func(c *mockContainer) { c.labels[LabelDesktopID] = "desk-other" }},
		{name: "allocation_id_changed", mutate: func(c *mockContainer) { c.labels[LabelAllocationID] = "alloc-other" }},
		{name: "operation_id_changed", mutate: func(c *mockContainer) { c.labels[LabelOperationID] = "op-other" }},
		{name: "incarnation_changed", mutate: func(c *mockContainer) { c.labels[LabelIncarnation] = "2" }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newMockDockerEngine(t)
			id := fmt.Sprintf("%064x", 50)
			eng.mu.Lock()
			eng.containers[id] = &mockContainer{
				id:         id,
				name:       name,
				image:      testPinnedImageID,
				status:     "created",
				running:    false,
				svcInspect: defaultHealthyServiceInspect(),
				appInspect: defaultHealthyAppInspect(),
				labels: map[string]string{
					LabelManaged:      "true",
					LabelRunID:        "run-1",
					LabelProjectID:    req.ProjectID,
					LabelDesktopID:    req.DesktopID,
					LabelAllocationID: req.AllocationID,
					LabelOperationID:  req.OperationID,
					LabelIncarnation:  "1",
					LabelName:         req.Name,
				},
			}
			eng.byName[name] = id
			eng.mu.Unlock()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Path
				if idx := strings.Index(path, "/containers"); idx >= 0 {
					path = path[idx:]
				}
				if r.Method == http.MethodGet && path == "/containers/"+id+"/json" {
					eng.mu.Lock()
					c := eng.containers[id]
					c.status = "running"
					c.running = true
					tc.mutate(c)
					eng.mu.Unlock()
				}
				eng.handle(w, r)
			}))
			defer srv.Close()

			p, err := New(Config{
				RunID:         "run-1",
				ImageID:       testPinnedImageID,
				HTTPClient:    srv.Client(),
				BaseURL:       srv.URL,
				AppMapTimeout: 2 * time.Second,
				PollInterval:  10 * time.Millisecond,
			})
			require.NoError(t, err)

			start := time.Now()
			st, err := p.Create(context.Background(), req)
			require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
			assert.Equal(t, desktop.ReasonIdentityMismatch, st.ReasonCode)
			assert.Less(t, time.Since(start), 500*time.Millisecond)
			eng.mu.Lock()
			assert.Zero(t, eng.totalExecs, "identity must be validated before any readiness exec")
			assert.Zero(t, eng.startCalls)
			eng.mu.Unlock()
		})
	}
}

func TestCreate_ConflictObserver_StuckCreated_BoundedTimeoutAndCancellation(t *testing.T) {
	req := testCreateReq()
	name := ContainerName("run-1", req.AllocationID)
	seedCreated := func(eng *mockDockerEngine) {
		id := fmt.Sprintf("%064x", 60)
		eng.mu.Lock()
		eng.containers[id] = &mockContainer{
			id:      id,
			name:    name,
			image:   testPinnedImageID,
			status:  "created",
			running: false,
			labels: map[string]string{
				LabelManaged:      "true",
				LabelRunID:        "run-1",
				LabelProjectID:    req.ProjectID,
				LabelDesktopID:    req.DesktopID,
				LabelAllocationID: req.AllocationID,
				LabelOperationID:  req.OperationID,
				LabelIncarnation:  "1",
				LabelName:         req.Name,
			},
		}
		eng.byName[name] = id
		eng.mu.Unlock()
	}

	t.Run("stuck_created_respects_continuous_timeout", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		seedCreated(eng)
		p := newTestProvider(t, eng, func(c *Config) {
			c.AppMapTimeout = 80 * time.Millisecond
			c.PollInterval = 10 * time.Millisecond
		})

		start := time.Now()
		_, err := p.Create(context.Background(), req)
		elapsed := time.Since(start)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.GreaterOrEqual(t, elapsed, 60*time.Millisecond)
		assert.Less(t, elapsed, 500*time.Millisecond)
		eng.mu.Lock()
		assert.Zero(t, eng.startCalls)
		assert.Zero(t, eng.appExecCalls)
		eng.mu.Unlock()
	})

	t.Run("cancelled_context_exits_promptly", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		seedCreated(eng)
		p := newTestProvider(t, eng, func(c *Config) {
			c.AppMapTimeout = 2 * time.Second
			c.PollInterval = 10 * time.Millisecond
		})

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		_, err := p.Create(ctx, req)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.Less(t, time.Since(start), 500*time.Millisecond)
		eng.mu.Lock()
		assert.Zero(t, eng.startCalls)
		assert.Zero(t, eng.appExecCalls)
		eng.mu.Unlock()
	})
}

func TestCreate_WinnerPath_CreatedAndNonRunningDisplay_FailClosedPromptly(t *testing.T) {
	t.Run("winner_never_waits_on_created_in_waitForMappedApp", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		p := newTestProvider(t, eng, func(c *Config) {
			c.AppMapTimeout = 2 * time.Second
			c.PollInterval = 10 * time.Millisecond
			c.AfterAppDispatch = func(_ context.Context, containerID string, _ desktop.ManagementCreateRequest) error {
				eng.mu.Lock()
				eng.containers[containerID].status = "created"
				eng.containers[containerID].running = false
				eng.mu.Unlock()
				return nil
			}
		})

		start := time.Now()
		_, err := p.Create(context.Background(), testCreateReq())
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.Less(t, time.Since(start), 500*time.Millisecond, "winner path must never wait on created")
	})

	t.Run("waitForProtectedDisplay_rejects_contradictory_running_state", func(t *testing.T) {
		eng := newMockDockerEngine(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if idx := strings.Index(path, "/containers"); idx >= 0 {
				path = path[idx:]
			}
			if r.Method == http.MethodGet && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json") {
				id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
				eng.mu.Lock()
				if c := eng.containers[id]; c != nil {
					c.status = "paused"
					c.running = true
				}
				eng.mu.Unlock()
			}
			eng.handle(w, r)
		}))
		defer srv.Close()

		p, err := New(Config{
			RunID:               "run-1",
			ImageID:             testPinnedImageID,
			HTTPClient:          srv.Client(),
			BaseURL:             srv.URL,
			ServiceReadyTimeout: 2 * time.Second,
			PollInterval:        10 * time.Millisecond,
		})
		require.NoError(t, err)

		start := time.Now()
		_, err = p.Create(context.Background(), testCreateReq())
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		assert.Less(t, time.Since(start), 500*time.Millisecond)
		eng.mu.Lock()
		assert.Zero(t, eng.appExecCalls, "must not dispatch /usr/bin/foot when container state is non-running/contradictory")
		eng.mu.Unlock()
	})
}

func TestInspect_RejectsContradictoryAndNonRunningStates(t *testing.T) {
	cases := []struct {
		name    string
		status  string
		running bool
	}{
		{name: "created", status: "created", running: false},
		{name: "exited", status: "exited", running: false},
		{name: "dead", status: "dead", running: false},
		{name: "paused_running_true", status: "paused", running: true},
		{name: "contradictory_exited_running_true", status: "exited", running: true},
		{name: "contradictory_created_running_true", status: "created", running: true},
		{name: "contradictory_empty_running_true", status: "", running: true},
		{name: "contradictory_running_running_false", status: "running", running: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newMockDockerEngine(t)
			p := newTestProvider(t, eng)
			st, err := p.Create(context.Background(), testCreateReq())
			require.NoError(t, err)

			eng.mu.Lock()
			eng.containers[st.InstanceID].status = tc.status
			eng.containers[st.InstanceID].running = tc.running
			execsBefore := eng.totalExecs
			eng.mu.Unlock()

			got, err := p.Inspect(context.Background(), st.InstanceID)
			require.NoError(t, err)
			assert.True(t, got.Present)
			assert.False(t, got.Running)
			assert.False(t, got.InteractiveAppRunning)
			assert.Equal(t, desktop.ReasonInstanceNotRunning, got.ReasonCode)
			eng.mu.Lock()
			assert.Equal(t, execsBefore, eng.totalExecs, "Inspect must not execute readiness probes on non-running/contradictory states")
			eng.mu.Unlock()
		})
	}
}
