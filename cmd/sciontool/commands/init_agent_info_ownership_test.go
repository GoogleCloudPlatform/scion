/*
Copyright 2026 The Scion Authors.
*/

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"sync"
	"testing"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/services"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/supervisor"
)

func TestRunInit_StatusHandlerChownsAgentInfoToTargetOwner(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_WORKSPACE_PATH", workspace)
	t.Setenv("SCION_AGENT_NAME", "test-agent")
	t.Setenv("SCION_HUB_ENDPOINT", "")
	t.Setenv("SCION_HOST_UID", "")
	t.Setenv("SCION_HOST_GID", "")

	origSetup, origLookup, origGeteuid, origChown, origServices :=
		runSetupHostUser, lookupUserByID, postPreStartGeteuid, runChownTreeRootOwned, runServicesStart
	t.Cleanup(func() {
		runSetupHostUser = origSetup
		lookupUserByID = origLookup
		postPreStartGeteuid = origGeteuid
		runChownTreeRootOwned = origChown
		runServicesStart = origServices
	})

	runSetupHostUser = func(bool) (int, int, bool) { return 1000, 1001, false }
	lookupUserByID = func(uid string) (*user.User, error) {
		return &user.User{Uid: uid, Gid: "1001", Username: "scion", HomeDir: home}, nil
	}
	postPreStartGeteuid = func() int { return 0 }
	runChownTreeRootOwned = func(string, int, int, bool) (int, int, error) {
		t.Errorf("post-pre-start ownership walk should be skipped when no root pre-start hook ran")
		return 0, 0, nil
	}
	runServicesStart = func(context.Context, *services.Manager, []api.ServiceSpec, int, int, string, bool) error {
		return nil
	}

	var mu sync.Mutex
	var chowns []struct{ uid, gid int }
	restoreStatusChown := handlers.SetStatusChownForTest(
		func() int { return 0 },
		func(fd, uid, gid int) error {
			mu.Lock()
			chowns = append(chowns, struct{ uid, gid int }{uid, gid})
			mu.Unlock()
			return nil
		},
	)
	t.Cleanup(restoreStatusChown)

	// Trigger an early return via ResolveWorkingDir AFTER EventPreStart has
	// written agent-info.json (via RunInit's statusHandler) AND then
	// reportInitFailure writes PhaseError (also via RunInit's bound helper).
	code := RunInit([]string{"/bin/true"}, InitRunOptions{
		ResolveWorkingDir: func() (string, error) {
			return "", errors.New("stop after pre-start for test")
		},
	})

	if code != exitCodeNoUsableHarnessCwd {
		t.Fatalf("RunInit exit code = %d, want %d", code, exitCodeNoUsableHarnessCwd)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(chowns) < 2 {
		t.Fatalf("expected at least 2 fchown calls (pre-start status + reportInitFailure), got %d (%+v)", len(chowns), chowns)
	}
	for i, c := range chowns {
		if c.uid != 1000 || c.gid != 1001 {
			t.Errorf("fchown call %d = %d:%d, want 1000:1001", i, c.uid, c.gid)
		}
	}

	raw, err := os.ReadFile(filepath.Join(home, "agent-info.json"))
	if err != nil {
		t.Fatalf("read agent-info.json: %v", err)
	}
	var info map[string]any
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("unmarshal agent-info.json: %v", err)
	}
	if info["phase"] != string(state.PhaseError) {
		t.Errorf("agent-info.json phase = %v, want %q", info["phase"], state.PhaseError)
	}
}

func TestHandleLimitsExceeded_UsesStatusHandlerPathAndOwner(t *testing.T) {
	home := t.TempDir()
	statusHandler := newInitStatusHandler(home, 1000, 1001)

	var chowns []struct{ uid, gid int }
	restore := handlers.SetStatusChownForTest(
		func() int { return 0 },
		func(fd, uid, gid int) error {
			chowns = append(chowns, struct{ uid, gid int }{uid, gid})
			return nil
		},
	)
	t.Cleanup(restore)

	sup := supervisor.New(supervisor.Config{})
	handleLimitsExceeded(sup, statusHandler, "duration", "max_duration exceeded")

	if len(chowns) != 1 || chowns[0].uid != 1000 || chowns[0].gid != 1001 {
		t.Fatalf("fchown calls = %+v, want [{uid:1000 gid:1001}]", chowns)
	}

	raw, err := os.ReadFile(filepath.Join(home, "agent-info.json"))
	if err != nil {
		t.Fatalf("read agent-info.json: %v", err)
	}
	var info map[string]any
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("unmarshal agent-info.json: %v", err)
	}
	if info["activity"] != string(state.ActivityLimitsExceeded) {
		t.Errorf("agent-info.json activity = %v, want %q", info["activity"], state.ActivityLimitsExceeded)
	}
}
