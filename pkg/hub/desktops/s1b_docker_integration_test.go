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

//go:build s1b_docker && !no_sqlite

package desktops

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/dockermgmt"
)

// rawDockerHelper talks strictly to the local Docker Engine Unix socket over
// net/http (zero os/exec) for test-only daemon inspection, negative controls,
// A->B replacement fixtures, and isolated fixture cleanup.
type rawDockerHelper struct {
	hc         *http.Client
	socketPath string
	apiVersion string
}

func newRawDockerHelper(socketPath string) *rawDockerHelper {
	if socketPath == "" {
		socketPath = "/var/run/docker.sock"
	}
	dialer := &net.Dialer{}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &rawDockerHelper{
		hc:         &http.Client{Transport: tr, Timeout: 20 * time.Second},
		socketPath: socketPath,
		apiVersion: "v1.45",
	}
}

func (d *rawDockerHelper) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker/"+d.apiVersion+path, r)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, data, err
}

func (d *rawDockerHelper) inspectJSON(ctx context.Context, id string) (map[string]any, int, error) {
	code, data, err := d.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil)
	if err != nil || code != http.StatusOK {
		return nil, code, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, code, err
	}
	return out, code, nil
}

func (d *rawDockerHelper) isRunning(ctx context.Context, id string) bool {
	info, code, err := d.inspectJSON(ctx, id)
	if err != nil || code != http.StatusOK {
		return false
	}
	st, _ := info["State"].(map[string]any)
	running, _ := st["Running"].(bool)
	return running
}

func (d *rawDockerHelper) forceRemove(ctx context.Context, id string) {
	_, _, _ = d.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)+"?force=true&v=true", nil)
}

func (d *rawDockerHelper) cleanupRun(ctx context.Context, runID string) error {
	filters, _ := json.Marshal(map[string][]string{
		"label": {dockermgmt.LabelRunID + "=" + runID},
	})
	code, data, err := d.do(ctx, http.MethodGet, "/containers/json?all=true&filters="+url.QueryEscape(string(filters)), nil)
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("list run containers: status=%d err=%v", code, err)
	}
	var items []struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(data, &items); err != nil {
		return err
	}
	for _, it := range items {
		d.forceRemove(ctx, it.ID)
	}
	return nil
}

func (d *rawDockerHelper) runExec(ctx context.Context, containerID, user string, env, cmd []string, detach bool) (string, error) {
	code, data, err := d.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(containerID)+"/exec", map[string]any{
		"User":         user,
		"AttachStdin":  false,
		"AttachStdout": !detach,
		"AttachStderr": !detach,
		"Tty":          false,
		"Env":          env,
		"Cmd":          cmd,
	})
	if err != nil || code != http.StatusCreated {
		return "", fmt.Errorf("create exec status=%d err=%v body=%s", code, err, string(data))
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		return "", err
	}
	code, raw, err := d.do(ctx, http.MethodPost, "/exec/"+url.PathEscape(created.ID)+"/start", map[string]any{
		"Detach": detach,
		"Tty":    false,
	})
	if err != nil || code != http.StatusOK {
		return "", fmt.Errorf("start exec status=%d err=%v", code, err)
	}
	if detach {
		return "", nil
	}
	var stdout bytes.Buffer
	pos := 0
	for pos+8 <= len(raw) {
		stype := raw[pos]
		n := int(binary.BigEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		if pos+n > len(raw) {
			break
		}
		if stype == 1 {
			stdout.Write(raw[pos : pos+n])
		}
		pos += n
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (d *rawDockerHelper) countFootProcs(ctx context.Context, containerID string) (int, error) {
	out, err := d.runExec(ctx, containerID, "10001:10003",
		[]string{"HOME=/home/desktop", "XDG_RUNTIME_DIR=/run/user/10001"},
		[]string{"/usr/bin/python3", "-c", `
import glob, os
count = 0
for p in glob.glob("/proc/[0-9]*/exe"):
    try:
        if os.readlink(p) == "/usr/bin/foot":
            count += 1
    except OSError:
        pass
print(count)
`}, false)
	if err != nil {
		return -1, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

func (d *rawDockerHelper) createRawServiceContainer(ctx context.Context, imageID, name string, labels map[string]string) (string, error) {
	code, data, err := d.do(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(name), map[string]any{
		"Image":  imageID,
		"User":   "10002:10002",
		"Env":    []string{"HOME=/home/scion-capture", "XDG_RUNTIME_DIR=/run/user/10002"},
		"Cmd":    []string{"service"},
		"Labels": labels,
		"HostConfig": map[string]any{
			"NetworkMode": "none",
			"CapDrop":     []string{"ALL"},
			"SecurityOpt": []string{"no-new-privileges:true"},
			"GroupAdd":    []string{"10003"},
			"Privileged":  false,
		},
	})
	if err != nil || code != http.StatusCreated {
		return "", fmt.Errorf("create raw container status=%d err=%v body=%s", code, err, string(data))
	}
	var resp struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}
	code, _, err = d.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(resp.ID)+"/start", nil)
	if err != nil || (code != http.StatusNoContent && code != http.StatusNotModified) {
		return "", fmt.Errorf("start raw container status=%d err=%v", code, err)
	}
	// Wait briefly for Sway IPC + protected display alias.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out, execErr := d.runExec(ctx, resp.ID, "10002:10002",
			[]string{"HOME=/home/scion-capture", "XDG_RUNTIME_DIR=/run/user/10002"},
			[]string{"/usr/bin/python3", "-c", `import glob, os; print("OK" if os.path.exists("/run/scion-wayland/wayland-1") and glob.glob("/run/user/10002/sway-ipc.*.sock") else "WAIT")`},
			false)
		if execErr == nil && out == "OK" {
			return resp.ID, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return resp.ID, fmt.Errorf("timed out waiting for raw service container %s display", resp.ID)
}

// hookManagementProvider wraps dockermgmt.Provider to inject a deterministic
// before-DestroyInstance callback for the during-destroy A->B race fixture.
type hookManagementProvider struct {
	desktop.ManagementProvider
	beforeDestroy func(ctx context.Context, instanceID string, expected desktop.ManagementInstanceIdentity)
}

func (h *hookManagementProvider) DestroyInstance(ctx context.Context, instanceID string, expected desktop.ManagementInstanceIdentity) error {
	if h.beforeDestroy != nil {
		h.beforeDestroy(ctx, instanceID, expected)
	}
	return h.ManagementProvider.DestroyInstance(ctx, instanceID, expected)
}

func TestS1B_DockerManagementOnlyAcceptance(t *testing.T) {
	runID := strings.TrimSpace(os.Getenv("S1B_RUN_ID"))
	imageID := strings.TrimSpace(os.Getenv("S1B_IMAGE_ID"))
	socketPath := strings.TrimSpace(os.Getenv("S1B_DOCKER_SOCK"))
	if socketPath == "" {
		socketPath = "/var/run/docker.sock"
	}
	require.NotEmpty(t, runID, "S1B_RUN_ID must be set")
	require.NoError(t, dockermgmt.ValidateImageID(imageID), "S1B_IMAGE_ID must be a valid immutable sha256:... image ID")

	ctx := context.Background()
	raw := newRawDockerHelper(socketPath)
	require.NoError(t, raw.cleanupRun(ctx, runID))
	t.Cleanup(func() {
		_ = raw.cleanupRun(context.Background(), runID)
	})

	report := map[string]any{
		"run_id":   runID,
		"image_id": imageID,
		"fixtures": map[string]any{},
	}
	fixtures := report["fixtures"].(map[string]any)

	newProvider := func(opts ...func(*dockermgmt.Config)) *dockermgmt.Provider {
		cfg := dockermgmt.Config{
			RunID:      runID,
			ImageID:    imageID,
			SocketPath: socketPath,
		}
		for _, fn := range opts {
			fn(&cfg)
		}
		p, err := dockermgmt.New(cfg)
		require.NoError(t, err)
		return p
	}

	setupHubEnv := func(t *testing.T, maxDesktops int, mp desktop.ManagementProvider) (*intentEnv, *desktop.BrokerDesktopManager, *controlledDualModeAdapter) {
		t.Helper()
		ie := newIntentEnv(t, maxDesktops)
		mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID:           ie.broker.ID,
			TargetID:           "linux:" + ie.broker.ID,
			SupportedWorkloads: []string{"desktops"},
			EnabledWorkloads:   []string{"desktops"},
			MaxDesktops:        maxDesktops,
			ManagementProvider: mp,
		})
		adapter := newControlledDualModeAdapter(ie.adapter)
		adapter.RegisterBroker(ie.broker.ID, mgr)
		adapter.setSelected(ie.broker.ID, true)
		ie.deps.setAdapter(adapter)
		_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		require.NoError(t, err)
		return ie, mgr, adapter
	}

	// -------------------------------------------------------------------------
	// Fixture 1: Healthy Create + Exact Mapped Process Proof
	// -------------------------------------------------------------------------
	t.Run("1_healthy_create_and_mapped_foot", func(t *testing.T) {
		defer func() { _ = raw.cleanupRun(ctx, runID) }()
		mp := newProvider()
		ie, mgr, _ := setupHubEnv(t, 1, mp)

		resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Healthy", RequestID: "req-s1b-1"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		dID := stringID(t, decodeBody(t, resp))
		row, err := ie.st.GetDesktop(ctx, dID)
		require.NoError(t, err)

		alloc, ok := mgr.GetByDesktopID(dID)
		require.True(t, ok)
		require.NotEmpty(t, alloc.InstanceID)
		assert.Nil(t, alloc.Mux, "management-only mode must have nil Mux")
		assert.False(t, mgr.SourceVerified())

		// Inspect real container hardening directly via Docker Engine API.
		info, code, err := raw.inspectJSON(ctx, alloc.InstanceID)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, imageID, info["Image"])
		hc := info["HostConfig"].(map[string]any)
		assert.Equal(t, "none", hc["NetworkMode"])
		assert.Equal(t, false, hc["Privileged"])
		cfgMap := info["Config"].(map[string]any)
		assert.Equal(t, "10002:10002", cfgMap["User"])

		st, err := mp.Inspect(ctx, alloc.InstanceID)
		require.NoError(t, err)
		assert.True(t, st.Running)
		assert.True(t, st.NonRootApp)
		assert.True(t, st.ProtectedDisplayReady)
		assert.True(t, st.InteractiveAppRunning)

		footCount, err := raw.countFootProcs(ctx, alloc.InstanceID)
		require.NoError(t, err)
		assert.Equal(t, 1, footCount)

		used, _, rel := mgr.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		assert.Equal(t, 1, charges)
		assert.Zero(t, releases)
		assert.Equal(t, 1, held)

		fixtures["1_healthy_create"] = map[string]any{
			"pass":        true,
			"instance_id": alloc.InstanceID,
			"foot_procs":  footCount,
			"mux_nil":     alloc.Mux == nil,
			"used":        used,
			"charges":     charges,
			"held":        held,
			"operation":   row.OperationID,
		}
	})

	// -------------------------------------------------------------------------
	// Fixture 2: Negative Controls, Concurrent Duplicate Create & Interruptions
	// -------------------------------------------------------------------------
	t.Run("2_negative_controls_concurrent_dup_and_interruptions", func(t *testing.T) {
		defer func() { _ = raw.cleanupRun(ctx, runID) }()
		mp := newProvider()

		// 2a. Missing foot (blank compositor) -> InteractiveAppRunning == false.
		blankLabels := map[string]string{
			dockermgmt.LabelManaged:      "true",
			dockermgmt.LabelRunID:        runID,
			dockermgmt.LabelProjectID:    "proj-neg",
			dockermgmt.LabelDesktopID:    "desk-neg-blank",
			dockermgmt.LabelAllocationID: "alloc-neg-blank",
			dockermgmt.LabelOperationID:  "op-neg-blank",
			dockermgmt.LabelIncarnation:  "1",
		}
		blankID, err := raw.createRawServiceContainer(ctx, imageID, dockermgmt.ContainerName(runID, "alloc-neg-blank"), blankLabels)
		require.NoError(t, err)
		stBlank, err := mp.Inspect(ctx, blankID)
		require.NoError(t, err)
		assert.True(t, stBlank.ProtectedDisplayReady)
		assert.False(t, stBlank.InteractiveAppRunning, "missing foot must withhold readiness")
		assert.Equal(t, desktop.ReasonAppNotReady, stBlank.ReasonCode)

		// 2b. Wrong-UID mapped foot (running as 10002:10002 instead of 10001:10003).
		_, err = raw.runExec(ctx, blankID, "10002:10002",
			[]string{"HOME=/home/scion-capture", "XDG_RUNTIME_DIR=/run/user/10002", "WAYLAND_DISPLAY=wayland-1"},
			[]string{"/usr/bin/foot", "/bin/sh"}, true)
		require.NoError(t, err)
		time.Sleep(800 * time.Millisecond)
		stWrongUID, err := mp.Inspect(ctx, blankID)
		require.NoError(t, err)
		assert.False(t, stWrongUID.InteractiveAppRunning, "wrong-UID foot node must withhold readiness")
		raw.forceRemove(ctx, blankID)

		// 2c. Unmapped foot (valid 10001 foot moved to scratchpad -> visible=false).
		reqUnmap := desktop.ManagementCreateRequest{
			OperationID: "op-unmap", AllocationID: "alloc-unmap", Incarnation: 1,
			ProjectID: "proj-neg", DesktopID: "desk-unmap", Name: "Unmap",
		}
		stLive, err := mp.Create(ctx, reqUnmap)
		require.NoError(t, err)
		assert.True(t, stLive.InteractiveAppRunning)
		_, err = raw.runExec(ctx, stLive.InstanceID, "10002:10002",
			[]string{"HOME=/home/scion-capture", "XDG_RUNTIME_DIR=/run/user/10002"},
			[]string{"/usr/bin/python3", "-c", `import glob, subprocess; s=sorted(glob.glob("/run/user/10002/sway-ipc.*.sock"))[0]; subprocess.run(["/usr/bin/swaymsg", "-s", s, "move", "scratchpad"], check=True)`},
			false)
		require.NoError(t, err)
		stUnmapped, err := mp.Inspect(ctx, stLive.InstanceID)
		require.NoError(t, err)
		assert.False(t, stUnmapped.InteractiveAppRunning, "unmapped foot must withhold readiness")
		raw.forceRemove(ctx, stLive.InstanceID)

		// 2d. Concurrent duplicate Create -> winning creator launches 1 foot, observer inspects ONLY.
		reqDup := desktop.ManagementCreateRequest{
			OperationID: "op-dup", AllocationID: "alloc-dup", Incarnation: 1,
			ProjectID: "proj-neg", DesktopID: "desk-dup", Name: "Dup",
		}
		var wg sync.WaitGroup
		dupRes := make([]desktop.ManagementInstanceStatus, 2)
		dupErr := make([]error, 2)
		startCh := make(chan struct{})
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				dupRes[idx], dupErr[idx] = mp.Create(ctx, reqDup)
			}(i)
		}
		close(startCh)
		wg.Wait()
		require.NoError(t, dupErr[0])
		require.NoError(t, dupErr[1])
		assert.Equal(t, dupRes[0].InstanceID, dupRes[1].InstanceID)
		dupFootCount, err := raw.countFootProcs(ctx, dupRes[0].InstanceID)
		require.NoError(t, err)
		assert.Equal(t, 1, dupFootCount, "concurrent duplicate Create must launch exactly 1 foot")
		raw.forceRemove(ctx, dupRes[0].InstanceID)

		// 2e. Interruption BEFORE app dispatch -> retry inspects ONLY (0 foot procs).
		mpBefore := newProvider(func(c *dockermgmt.Config) {
			c.BeforeAppDispatch = func(context.Context, string, desktop.ManagementCreateRequest) error {
				return errors.New("interrupted before app dispatch")
			}
		})
		reqPre := desktop.ManagementCreateRequest{
			OperationID: "op-pre", AllocationID: "alloc-pre", Incarnation: 1,
			ProjectID: "proj-neg", DesktopID: "desk-pre", Name: "Pre",
		}
		stPre, err := mpBefore.Create(ctx, reqPre)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		require.NotEmpty(t, stPre.InstanceID)
		mpShort := newProvider(func(c *dockermgmt.Config) { c.AppMapTimeout = 600 * time.Millisecond })
		_, err = mpShort.Create(ctx, reqPre)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		preFootCount, err := raw.countFootProcs(ctx, stPre.InstanceID)
		require.NoError(t, err)
		assert.Zero(t, preFootCount, "retry after pre-dispatch interruption must NOT launch foot")
		raw.forceRemove(ctx, stPre.InstanceID)

		// 2f. Interruption AFTER app dispatch BEFORE mapping -> retry recovers via inspect ONLY (1 foot proc).
		mpAfter := newProvider(func(c *dockermgmt.Config) {
			c.AfterAppDispatch = func(context.Context, string, desktop.ManagementCreateRequest) error {
				return errors.New("interrupted after app dispatch")
			}
		})
		reqPost := desktop.ManagementCreateRequest{
			OperationID: "op-post", AllocationID: "alloc-post", Incarnation: 1,
			ProjectID: "proj-neg", DesktopID: "desk-post", Name: "Post",
		}
		stPost, err := mpAfter.Create(ctx, reqPost)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		require.NotEmpty(t, stPost.InstanceID)
		stRecovered, err := mp.Create(ctx, reqPost)
		require.NoError(t, err)
		assert.Equal(t, stPost.InstanceID, stRecovered.InstanceID)
		postFootCount, err := raw.countFootProcs(ctx, stPost.InstanceID)
		require.NoError(t, err)
		assert.Equal(t, 1, postFootCount)
		raw.forceRemove(ctx, stPost.InstanceID)

		fixtures["2_negative_controls_and_interruptions"] = map[string]any{
			"pass":                 true,
			"blank_withheld":       !stBlank.InteractiveAppRunning,
			"wrong_uid_withheld":   !stWrongUID.InteractiveAppRunning,
			"unmapped_withheld":    !stUnmapped.InteractiveAppRunning,
			"concurrent_dup_foots": dupFootCount,
			"pre_interrupt_foots":  preFootCount,
			"post_interrupt_foots": postFootCount,
		}
	})

	// -------------------------------------------------------------------------
	// Fixture 3: Fault After App Launch -> Cold Manager & Provider Reconstruction
	//            -> Signed ReconcileBroker -> Exact Retry (1 Launch, 1 Slot, 1 Charge)
	// -------------------------------------------------------------------------
	t.Run("3_fault_after_foot_cold_reconstruction_and_exact_retry", func(t *testing.T) {
		defer func() { _ = raw.cleanupRun(ctx, runID) }()
		var faultedID string
		mp1 := newProvider(func(c *dockermgmt.Config) {
			c.AfterAppDispatch = func(_ context.Context, cid string, _ desktop.ManagementCreateRequest) error {
				faultedID = cid
				return errors.New("simulated lost reply after foot dispatch")
			}
		})
		ie, mgr1, adapter := setupHubEnv(t, 1, mp1)

		resp1 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Cold", RequestID: "req-s1b-cold"})
		defer func() { _ = resp1.Body.Close() }()
		require.NotEqual(t, http.StatusCreated, resp1.StatusCode)
		require.NotEmpty(t, faultedID)

		// Discard ALL manager AND provider memory (cold in-process reconstruction
		// from Docker daemon + signed Hub expectations; reported separately from
		// an OS process restart).
		mgr1.Close()
		mp2 := newProvider()
		mgr2 := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID:           ie.broker.ID,
			TargetID:           "linux:" + ie.broker.ID,
			SupportedWorkloads: []string{"desktops"},
			EnabledWorkloads:   []string{"desktops"},
			MaxDesktops:        1,
			ManagementProvider: mp2,
		})
		adapter.RegisterBroker(ie.broker.ID, mgr2)

		// Wait briefly for foot to finish mapping, then run signed ReconcileBroker.
		require.Eventually(t, func() bool {
			st, err := mp2.Inspect(ctx, faultedID)
			return err == nil && st.InteractiveAppRunning
		}, 10*time.Second, 150*time.Millisecond)

		rep, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, rep.Outcomes, 1)
		assert.Equal(t, desktop.StateLive, rep.Outcomes[0].State)

		// Retry exact same RequestID -> succeeds with 1 container, 1 foot, 1 slot, 1 charge.
		resp2 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Cold", RequestID: "req-s1b-cold"})
		require.Equal(t, http.StatusOK, resp2.StatusCode)
		dID := stringID(t, decodeBody(t, resp2))

		inv, err := mp2.Inventory(ctx)
		require.NoError(t, err)
		require.Len(t, inv, 1)
		assert.Equal(t, faultedID, inv[0].InstanceID)
		footCount, err := raw.countFootProcs(ctx, faultedID)
		require.NoError(t, err)
		assert.Equal(t, 1, footCount)

		used, _, _ := mgr2.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Equal(t, 1, used)
		assert.Equal(t, 1, charges)
		assert.Zero(t, releases)
		assert.Equal(t, 1, held)

		fixtures["3_cold_reconstruction_and_retry"] = map[string]any{
			"pass":                true,
			"reconstruction_mode": "cold_in_process_manager_and_provider_discard",
			"desktop_id":          dID,
			"instance_id":         faultedID,
			"foot_procs":          footCount,
			"used":                used,
			"charges":             charges,
			"held":                held,
		}
	})

	// -------------------------------------------------------------------------
	// Fixture 4: Partial Cancellation, Late Success, Competing Admission & Authority
	// -------------------------------------------------------------------------
	t.Run("4_cancellation_competing_admission_and_authority", func(t *testing.T) {
		defer func() { _ = raw.cleanupRun(ctx, runID) }()
		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce, relOnce sync.Once
		unblock := func() { relOnce.Do(func() { close(release) }) }
		defer unblock()

		mp := newProvider(func(c *dockermgmt.Config) {
			c.BeforeAppDispatch = func(context.Context, string, desktop.ManagementCreateRequest) error {
				enterOnce.Do(func() {
					close(entered)
					<-release
				})
				return nil
			}
		})
		ie, mgr, adapter := setupHubEnv(t, 1, mp)

		createCh := make(chan *http.Response, 1)
		go func() {
			createCh <- ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Cancel", RequestID: "req-s1b-cancel"})
		}()
		<-entered

		rows, err := ie.st.ListDesktopsByBroker(ctx, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		dID := rows[0].ID

		delCh := make(chan int, 1)
		go func() {
			delCh <- ie.deleteDesktopHTTP(t, dID)
		}()
		require.Eventually(t, func() bool {
			cur, gerr := ie.st.GetDesktop(ctx, dID)
			return gerr == nil && cur.DeletedAt != nil
		}, 3*time.Second, 20*time.Millisecond)

		unblock()
		cResp := <-createCh
		defer func() { _ = cResp.Body.Close() }()
		dStatus := <-delCh
		assert.NotEqual(t, http.StatusCreated, cResp.StatusCode, "late success after cancellation must be rejected")
		assert.Equal(t, http.StatusOK, dStatus)

		used, _, rel := mgr.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Zero(t, used)
		assert.Equal(t, 1, rel)
		assert.Equal(t, 1, charges)
		assert.Equal(t, 1, releases)
		assert.Zero(t, held)

		// Now create a live desktop on MaxDesktops=1 and verify competing admission
		// is blocked, and missing/conflicting authority retains occupancy.
		mpClean := newProvider()
		mgr.Close()
		mgrClean := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID:           ie.broker.ID,
			TargetID:           "linux:" + ie.broker.ID,
			SupportedWorkloads: []string{"desktops"},
			EnabledWorkloads:   []string{"desktops"},
			MaxDesktops:        1,
			ManagementProvider: mpClean,
		})
		adapter.RegisterBroker(ie.broker.ID, mgrClean)
		_, err = ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		require.NoError(t, err)

		rLive := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Live", RequestID: "req-s1b-live4"})
		require.Equal(t, http.StatusCreated, rLive.StatusCode)
		liveID := stringID(t, decodeBody(t, rLive))
		liveRow, err := ie.st.GetDesktop(ctx, liveID)
		require.NoError(t, err)

		// Competing admission refused on MaxDesktops=1.
		rCompete := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Compete", RequestID: "req-s1b-compete4"})
		defer func() { _ = rCompete.Body.Close() }()
		assert.NotEqual(t, http.StatusCreated, rCompete.StatusCode)

		// Missing authority (OperationID omitted) -> quarantined, occupancy retained.
		adapter.setSelected(ie.broker.ID, false)
		repNoAuth, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		require.NoError(t, err)
		require.NotEmpty(t, repNoAuth.Outcomes)
		usedNow, _, _ := mgrClean.CapacitySnapshot()
		assert.Equal(t, 1, usedNow)

		// Conflicting OperationID on Delete -> rejected, occupancy retained.
		adapter.setSelected(ie.broker.ID, true)
		_, err = adapter.Manage(ctx, ie.broker.ID, desktop.ManagementCommand{
			Verb: desktop.VerbDelete, ProjectID: liveRow.ProjectID, DesktopID: liveRow.ID,
			AllocationID: liveRow.AllocationID, Incarnation: liveRow.Incarnation,
			Revision: liveRow.Revision + 1, OperationID: "op-wrong",
		})
		require.Error(t, err)
		usedNow, _, _ = mgrClean.CapacitySnapshot()
		assert.Equal(t, 1, usedNow)

		fixtures["4_cancellation_and_authority"] = map[string]any{
			"pass":                       true,
			"late_create_rejected":       cResp.StatusCode != http.StatusCreated,
			"competing_create_rejected":  rCompete.StatusCode != http.StatusCreated,
			"occupancy_retained_on_auth": usedNow == 1,
		}
	})

	// -------------------------------------------------------------------------
	// Fixture 5a (SEPARATE): Same-Label A->B Replacement BEFORE DestroyInstance
	// -------------------------------------------------------------------------
	t.Run("5a_same_label_replacement_before_destroy", func(t *testing.T) {
		defer func() { _ = raw.cleanupRun(ctx, runID) }()
		mp := newProvider()
		ie, mgr, _ := setupHubEnv(t, 1, mp)

		resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-A5a", RequestID: "req-s1b-5a"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		dID := stringID(t, decodeBody(t, resp))
		row, err := ie.st.GetDesktop(ctx, dID)
		require.NoError(t, err)
		allocA, ok := mgr.GetByDesktopID(dID)
		require.True(t, ok)
		idA := allocA.InstanceID

		// Replace A with distinct B carrying identical logical labels BEFORE Delete.
		raw.forceRemove(ctx, idA)
		idB, err := raw.createRawServiceContainer(ctx, imageID, dockermgmt.ContainerName(runID, row.AllocationID), map[string]string{
			dockermgmt.LabelManaged:      "true",
			dockermgmt.LabelRunID:        runID,
			dockermgmt.LabelProjectID:    row.ProjectID,
			dockermgmt.LabelDesktopID:    row.ID,
			dockermgmt.LabelAllocationID: row.AllocationID,
			dockermgmt.LabelOperationID:  row.OperationID,
			dockermgmt.LabelIncarnation:  strconv.FormatInt(row.Incarnation, 10),
			dockermgmt.LabelName:         row.Name,
		})
		require.NoError(t, err)
		require.NotEqual(t, idA, idB)

		// Signed Hub Delete must fail closed, leave B alive, retain held=1, and refuse competing alloc-2.
		delStatus := ie.deleteDesktopHTTP(t, dID)
		assert.Equal(t, http.StatusServiceUnavailable, delStatus)
		bAlive := raw.isRunning(ctx, idB)
		assert.True(t, bAlive, "replacement B must remain alive (zero destruction of B)")
		used, _, rel := mgr.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		assert.Equal(t, 1, charges)
		assert.Zero(t, releases)
		assert.Equal(t, 1, held)

		rCompete := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Compete5a", RequestID: "req-s1b-5a-compete"})
		defer func() { _ = rCompete.Body.Close() }()
		assert.NotEqual(t, http.StatusCreated, rCompete.StatusCode, "last slot must remain unavailable while B is alive")

		// Record result BEFORE isolated fixture cleanup removes B.
		fixtures["5a_replacement_before_destroy"] = map[string]any{
			"pass":              true,
			"id_a":              idA,
			"id_b":              idB,
			"b_alive":           bAlive,
			"delete_status":     delStatus,
			"held":              held,
			"used":              used,
			"last_slot_refused": rCompete.StatusCode != http.StatusCreated,
		}
	})

	// -------------------------------------------------------------------------
	// Fixture 5b (SEPARATE): Same-Label A->B Replacement DURING DestroyInstance
	// -------------------------------------------------------------------------
	t.Run("5b_same_label_replacement_during_destroy", func(t *testing.T) {
		defer func() { _ = raw.cleanupRun(ctx, runID) }()
		baseMP := newProvider()
		var idA, idB string
		var swapOnce sync.Once
		var rowLabels map[string]string
		var rowAllocID string

		hookedMP := &hookManagementProvider{
			ManagementProvider: baseMP,
			beforeDestroy: func(dctx context.Context, targetID string, _ desktop.ManagementInstanceIdentity) {
				swapOnce.Do(func() {
					assert.Equal(t, idA, targetID, "conditional destroy must target exact A only")
					raw.forceRemove(dctx, idA)
					var err error
					idB, err = raw.createRawServiceContainer(dctx, imageID, dockermgmt.ContainerName(runID, rowAllocID), rowLabels)
					require.NoError(t, err)
				})
			},
		}
		ie, mgr, _ := setupHubEnv(t, 1, hookedMP)

		resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-A5b", RequestID: "req-s1b-5b"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		dID := stringID(t, decodeBody(t, resp))
		row, err := ie.st.GetDesktop(ctx, dID)
		require.NoError(t, err)
		allocA, ok := mgr.GetByDesktopID(dID)
		require.True(t, ok)
		idA = allocA.InstanceID
		rowAllocID = row.AllocationID
		rowLabels = map[string]string{
			dockermgmt.LabelManaged:      "true",
			dockermgmt.LabelRunID:        runID,
			dockermgmt.LabelProjectID:    row.ProjectID,
			dockermgmt.LabelDesktopID:    row.ID,
			dockermgmt.LabelAllocationID: row.AllocationID,
			dockermgmt.LabelOperationID:  row.OperationID,
			dockermgmt.LabelIncarnation:  strconv.FormatInt(row.Incarnation, 10),
			dockermgmt.LabelName:         row.Name,
		}

		delStatus := ie.deleteDesktopHTTP(t, dID)
		assert.Equal(t, http.StatusServiceUnavailable, delStatus)
		require.NotEmpty(t, idB)
		require.NotEqual(t, idA, idB)
		bAlive := raw.isRunning(ctx, idB)
		assert.True(t, bAlive, "replacement B must remain alive (vanished A cannot settle B)")
		used, _, rel := mgr.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		assert.Equal(t, 1, charges)
		assert.Zero(t, releases)
		assert.Equal(t, 1, held)

		rCompete := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Compete5b", RequestID: "req-s1b-5b-compete"})
		defer func() { _ = rCompete.Body.Close() }()
		assert.NotEqual(t, http.StatusCreated, rCompete.StatusCode, "last slot must remain unavailable while B is alive")

		// Record result BEFORE isolated fixture cleanup removes B.
		fixtures["5b_replacement_during_destroy"] = map[string]any{
			"pass":              true,
			"id_a":              idA,
			"id_b":              idB,
			"b_alive":           bAlive,
			"delete_status":     delStatus,
			"held":              held,
			"used":              used,
			"last_slot_refused": rCompete.StatusCode != http.StatusCreated,
		}
	})

	// -------------------------------------------------------------------------
	// Fixture 6 (SEPARATE): Unchanged-A Matched Teardown + Actual MaxDesktops=1 Reuse
	// -------------------------------------------------------------------------
	t.Run("6_matched_teardown_and_actual_last_slot_reuse", func(t *testing.T) {
		defer func() { _ = raw.cleanupRun(ctx, runID) }()
		mp := newProvider()
		ie, mgr, _ := setupHubEnv(t, 1, mp)

		resp1 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Reuse-1", RequestID: "req-s1b-6a"})
		require.Equal(t, http.StatusCreated, resp1.StatusCode)
		d1ID := stringID(t, decodeBody(t, resp1))
		alloc1, ok := mgr.GetByDesktopID(d1ID)
		require.True(t, ok)
		idA := alloc1.InstanceID

		// Matched teardown of unchanged A.
		require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, d1ID))
		assert.False(t, raw.isRunning(ctx, idA), "A must be absent on Docker daemon after matched teardown")
		inv, err := mp.Inventory(ctx)
		require.NoError(t, err)
		assert.Empty(t, inv)
		usedAfterDel, _, relAfterDel := mgr.CapacitySnapshot()
		c1, r1, h1 := ie.ledger.snapshot()
		assert.Zero(t, usedAfterDel)
		assert.Equal(t, 1, relAfterDel)
		assert.Equal(t, 1, c1)
		assert.Equal(t, 1, r1)
		assert.Zero(t, h1)

		// Actual last-slot reuse on MaxDesktops=1 (alloc-2 succeeds BEFORE cleanup).
		resp2 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Reuse-2", RequestID: "req-s1b-6b"})
		require.Equal(t, http.StatusCreated, resp2.StatusCode)
		d2ID := stringID(t, decodeBody(t, resp2))
		alloc2, ok := mgr.GetByDesktopID(d2ID)
		require.True(t, ok)
		require.NotEqual(t, idA, alloc2.InstanceID)

		st2, err := mp.Inspect(ctx, alloc2.InstanceID)
		require.NoError(t, err)
		assert.True(t, st2.InteractiveAppRunning)
		usedReuse, _, _ := mgr.CapacitySnapshot()
		c2, r2, h2 := ie.ledger.snapshot()
		assert.Equal(t, 1, usedReuse)
		assert.Equal(t, 2, c2)
		assert.Equal(t, 1, r2)
		assert.Equal(t, 1, h2)

		fixtures["6_matched_teardown_and_reuse"] = map[string]any{
			"pass":                 true,
			"id_a_destroyed":       idA,
			"id_reuse_created":     alloc2.InstanceID,
			"after_delete_held":    h1,
			"after_reuse_charges":  c2,
			"after_reuse_releases": r2,
			"after_reuse_held":     h2,
		}
	})

	rawReport, err := json.MarshalIndent(report, "", "  ")
	require.NoError(t, err)
	fmt.Printf("S1B_RESULT_JSON_BEGIN\n%s\nS1B_RESULT_JSON_END\n", string(rawReport))
}
