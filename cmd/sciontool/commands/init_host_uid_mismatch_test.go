// Copyright 2026 The Scion Authors.

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/services"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

func TestHostUIDMismatchWarning(t *testing.T) {
	for _, tc := range []struct {
		name               string
		hostUID, hostGID   string
		targetUID, targetG int
		rootless           bool
		euid, egid         int
		want               []string // substrings; nil means no warning
	}{
		{name: "matching drop", hostUID: "1002", hostGID: "1003", targetUID: 1002, targetG: 1003},
		{name: "no ids passed", targetUID: 0, targetG: 0},
		{name: "rootless", hostUID: "1002", hostGID: "1003", rootless: true, euid: 1000, egid: 1000},
		{name: "host root, no drop", hostUID: "0", hostGID: "0"},
		{name: "drop to a different uid", hostUID: "1002", hostGID: "1003", targetUID: 1000, targetG: 1000,
			want: []string{"uid mismatch", "harness will run as uid 1000 (gid 1000)", "agent runtime passed uid 1002 (gid 1003)"}},
		{name: "gid differs", hostUID: "1002", hostGID: "1003", targetUID: 1002, targetG: 1002,
			want: []string{"uid 1002 (gid 1002)", "uid 1002 (gid 1003)"}},
		{name: "no drop, init as root", hostUID: "1002", hostGID: "1003", euid: 0, egid: 0,
			want: []string{"uid 0 (gid 0, no privilege drop)"}},
		{name: "no drop, init not root", hostUID: "1002", hostGID: "1003", euid: 1000, egid: 1000,
			want: []string{"uid 1000 (gid 1000, no privilege drop)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := hostUIDMismatchWarning(tc.hostUID, tc.hostGID, tc.targetUID, tc.targetG, tc.rootless, tc.euid, tc.egid)
			if tc.want == nil {
				if got != "" {
					t.Fatalf("unexpected warning: %q", got)
				}
				return
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("warning %q lacks %q", got, w)
				}
			}
		})
	}
}

func TestRootfulHostUIDRealignmentError(t *testing.T) {
	for _, tc := range []struct {
		name               string
		hostUID, hostGID   string
		targetUID, targetG int
		rootless           bool
		euid, egid         int
		want               []string // substrings; nil means no error
	}{
		{name: "rootful matching drop", hostUID: "1002", hostGID: "1003", targetUID: 1002, targetG: 1003, euid: 0, egid: 0},
		{name: "rootful no ids passed", targetUID: 0, targetG: 0, euid: 0, egid: 0},
		{name: "rootful host uid only", hostUID: "1002", hostGID: "", targetUID: 0, targetG: 0, euid: 0, egid: 0},
		{name: "rootful host root no drop", hostUID: "0", hostGID: "0", targetUID: 0, targetG: 0, euid: 0, egid: 0},
		{name: "rootless sandbox euid 0", hostUID: "1002", hostGID: "1003", rootless: true, euid: 0, egid: 0},
		{name: "rootless keep-id euid 1000", hostUID: "1002", hostGID: "1003", rootless: true, euid: 1000, egid: 1000},
		{name: "non-root container euid 1000", hostUID: "1002", hostGID: "1003", rootless: false, euid: 1000, egid: 1000},
		{name: "rootful realignment failed no drop", hostUID: "1002", hostGID: "1003", targetUID: 0, targetG: 0, euid: 0, egid: 0,
			want: []string{"host uid/gid realignment failed under rootful runtime", "expected uid 1002 (gid 1003)", "actual uid 0 (gid 0, no privilege drop)"}},
		{name: "rootful drop to wrong uid", hostUID: "1002", hostGID: "1003", targetUID: 1000, targetG: 1000, euid: 0, egid: 0,
			want: []string{"expected uid 1002 (gid 1003)", "actual uid 1000 (gid 1000)"}},
		{name: "rootful gid differs", hostUID: "1002", hostGID: "1003", targetUID: 1002, targetG: 1000, euid: 0, egid: 0,
			want: []string{"expected uid 1002 (gid 1003)", "actual uid 1002 (gid 1000)"}},
		{name: "rootful invalid host uid", hostUID: "notanumber", hostGID: "1003", targetUID: 0, targetG: 0, euid: 0, egid: 0,
			want: []string{"expected uid notanumber (gid 1003)", "actual uid 0 (gid 0, no privilege drop)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := rootfulHostUIDRealignmentError(tc.hostUID, tc.hostGID, tc.targetUID, tc.targetG, tc.rootless, tc.euid, tc.egid)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %v, got nil", tc.want)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err.Error(), w)
				}
			}
		})
	}
}

func withRootfulInitSeams(t *testing.T, uid, euid, egid int, hasCap, mapped bool) {
	t.Helper()
	origGetuid := setupHostUserGetuid
	origHasCap := setupHostUserHasCapSetUID
	origMapped := setupHostUserIsUIDMapped
	origEuid := runInitGeteuid
	origEgid := runInitGetegid
	setupHostUserGetuid = func() int { return uid }
	setupHostUserHasCapSetUID = func() bool { return hasCap }
	setupHostUserIsUIDMapped = func(int) bool { return mapped }
	runInitGeteuid = func() int { return euid }
	runInitGetegid = func() int { return egid }
	t.Cleanup(func() {
		setupHostUserGetuid = origGetuid
		setupHostUserHasCapSetUID = origHasCap
		setupHostUserIsUIDMapped = origMapped
		runInitGeteuid = origEuid
		runInitGetegid = origEgid
	})
}

func readAgentInfoStatus(t *testing.T, home string) (string, string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "agent-info.json"))
	if err != nil {
		t.Fatalf("read agent-info.json: %v", err)
	}
	var info struct {
		Phase  string `json:"phase"`
		Detail struct {
			Message string `json:"message"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatalf("unmarshal agent-info.json: %v", err)
	}
	return info.Phase, info.Detail.Message
}

func TestRunInit_RootfulHostUIDRealignment(t *testing.T) {
	// Sentinel error returned by stubbed runGitCloneWorkspace so non-failing
	// cases stop deterministically right after passing the realignment gate,
	// without spawning a real harness or touching the host.
	errStopAtGitClone := errors.New("test sentinel: passed realignment gate")

	t.Run("rootful directSetUID failure stops init with clear error", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "1002")
		t.Setenv("SCION_HOST_GID", "1003")
		t.Setenv("SCION_ALT_USERMOD", "1")
		withRootfulInitSeams(t, 0, 0, 0, true, true)
		withScionUserLookup(t, func(string) (*user.User, error) {
			return &user.User{Username: "scion", Uid: "1000", Gid: "1000", HomeDir: home}, nil
		})
		withRunDirectSetUID(t, func(string, string, string, bool) error {
			return errors.New("sed /etc/passwd: read-only file system")
		})

		cloneReached, servicesReached := false, false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })
		withRunServicesStart(t, func(context.Context, *services.Manager, []api.ServiceSpec, int, int, string, bool) error {
			servicesReached = true
			return nil
		})

		got := RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if got != 1 {
			t.Fatalf("RunInit() = %d, want 1", got)
		}
		if cloneReached || servicesReached {
			t.Errorf("downstream ran despite realignment failure: gitClone=%v services=%v", cloneReached, servicesReached)
		}
		phase, msg := readAgentInfoStatus(t, home)
		if phase != string(state.PhaseError) {
			t.Errorf("agent-info phase = %q, want %q", phase, state.PhaseError)
		}
		for _, want := range []string{"expected uid 1002 (gid 1003)", "actual uid 0 (gid 0, no privilege drop)"} {
			if !strings.Contains(msg, want) {
				t.Errorf("agent-info message %q lacks %q", msg, want)
			}
		}
	})

	t.Run("rootful post-adjust verify mismatch stops init with clear error", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "1002")
		t.Setenv("SCION_HOST_GID", "1003")
		t.Setenv("SCION_ALT_USERMOD", "1")
		withRootfulInitSeams(t, 0, 0, 0, true, true)
		withScionUserLookup(t, func(string) (*user.User, error) {
			// Both pre- and post-adjust lookups still report image default 1000:1000.
			return &user.User{Username: "scion", Uid: "1000", Gid: "1000", HomeDir: home}, nil
		})
		withRunDirectSetUID(t, func(string, string, string, bool) error { return nil })

		cloneReached := false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })

		got := RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if got != 1 {
			t.Fatalf("RunInit() = %d, want 1", got)
		}
		if cloneReached {
			t.Error("gitClone ran despite post-adjust verify mismatch")
		}
		phase, msg := readAgentInfoStatus(t, home)
		if phase != string(state.PhaseError) {
			t.Errorf("agent-info phase = %q, want %q", phase, state.PhaseError)
		}
		if !strings.Contains(msg, "expected uid 1002 (gid 1003)") || !strings.Contains(msg, "actual uid 0") {
			t.Errorf("agent-info message = %q, want expected uid 1002 and actual uid 0", msg)
		}
	})

	t.Run("rootful missing scion user stops init", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "1002")
		t.Setenv("SCION_HOST_GID", "1003")
		t.Setenv("SCION_ALT_USERMOD", "1")
		withRootfulInitSeams(t, 0, 0, 0, true, true)
		withScionUserLookup(t, func(string) (*user.User, error) {
			return nil, errors.New("user: unknown user scion")
		})
		withRunDirectSetUID(t, func(string, string, string, bool) error { return nil })

		cloneReached := false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })

		got := RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if got != 1 {
			t.Fatalf("RunInit() = %d, want 1", got)
		}
		if cloneReached {
			t.Error("gitClone ran despite missing scion user")
		}
	})

	t.Run("rootful invalid SCION_HOST_UID stops init", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "notanumber")
		t.Setenv("SCION_HOST_GID", "1003")
		withRootfulInitSeams(t, 0, 0, 0, true, true)

		cloneReached := false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })

		got := RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if got != 1 {
			t.Fatalf("RunInit() = %d, want 1", got)
		}
		if cloneReached {
			t.Error("gitClone ran despite invalid SCION_HOST_UID")
		}
	})

	t.Run("RequirePrivilegeDrop=true still returns exitCodePrivilegeDropRequired", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "1002")
		t.Setenv("SCION_HOST_GID", "1003")
		t.Setenv("SCION_ALT_USERMOD", "1")
		withRootfulInitSeams(t, 0, 0, 0, true, true)
		withScionUserLookup(t, func(string) (*user.User, error) {
			return nil, errors.New("user: unknown user scion")
		})

		got := RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true, RequirePrivilegeDrop: true})
		if got != exitCodePrivilegeDropRequired {
			t.Fatalf("RunInit(RequirePrivilegeDrop=true) = %d, want %d", got, exitCodePrivilegeDropRequired)
		}
	})

	t.Run("rootless sandbox without CAP_SETUID is unaffected", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "1002")
		t.Setenv("SCION_HOST_GID", "1003")
		withRootfulInitSeams(t, 0, 0, 0, false, true)
		withScionUserLookup(t, func(string) (*user.User, error) {
			return &user.User{Username: "scion", Uid: "1000", Gid: "1000", HomeDir: home}, nil
		})

		cloneReached := false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })

		_ = RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if !cloneReached {
			t.Error("expected rootless sandbox without CAP_SETUID to pass realignment gate and reach gitClone")
		}
	})

	t.Run("rootless unmapped user namespace is unaffected", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "1002")
		t.Setenv("SCION_HOST_GID", "1003")
		withRootfulInitSeams(t, 0, 0, 0, true, false)
		withScionUserLookup(t, func(string) (*user.User, error) {
			return &user.User{Username: "scion", Uid: "1000", Gid: "1000", HomeDir: home}, nil
		})

		cloneReached := false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })

		_ = RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if !cloneReached {
			t.Error("expected rootless unmapped user namespace to pass realignment gate and reach gitClone")
		}
	})

	t.Run("non-root container with host uid set is unaffected", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "1002")
		t.Setenv("SCION_HOST_GID", "1003")
		withRootfulInitSeams(t, 2000, 2000, 2000, false, true)
		withScionUserLookup(t, func(string) (*user.User, error) {
			return &user.User{Username: "scion", Uid: "1000", Gid: "1000", HomeDir: home}, nil
		})

		cloneReached := false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })

		_ = RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if !cloneReached {
			t.Error("expected non-root container to pass realignment gate and reach gitClone")
		}
	})

	t.Run("rootful with SCION_HOST_UID=0 and SCION_HOST_GID=0 is unaffected", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "0")
		t.Setenv("SCION_HOST_GID", "0")
		t.Setenv("SCION_ALT_USERMOD", "1")
		withRootfulInitSeams(t, 0, 0, 0, true, true)
		withScionUserLookup(t, func(string) (*user.User, error) {
			return nil, errors.New("user: unknown user scion")
		})

		cloneReached := false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })

		_ = RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if !cloneReached {
			t.Error("expected rootful container with SCION_HOST_UID=0/SCION_HOST_GID=0 to pass realignment gate and reach gitClone")
		}
	})

	t.Run("rootful successful realignment proceeds with aligned uid/gid", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "1002")
		t.Setenv("SCION_HOST_GID", "1003")
		t.Setenv("SCION_ALT_USERMOD", "1")
		withRootfulInitSeams(t, 0, 0, 0, true, true)
		var lookups int
		withScionUserLookup(t, func(string) (*user.User, error) {
			lookups++
			if lookups == 1 {
				return &user.User{Username: "scion", Uid: "1000", Gid: "1000", HomeDir: home}, nil
			}
			return &user.User{Username: "scion", Uid: "1002", Gid: "1003", HomeDir: home}, nil
		})
		origByID := lookupUserByID
		lookupUserByID = func(string) (*user.User, error) {
			return &user.User{Username: "scion", Uid: "1002", Gid: "1003", HomeDir: home}, nil
		}
		t.Cleanup(func() { lookupUserByID = origByID })
		withRunDirectSetUID(t, func(string, string, string, bool) error { return nil })

		var gotUID, gotGID int
		cloneReached := false
		withRunGitCloneWorkspace(t, func(uid, gid int, _ string, _ bool) error {
			cloneReached = true
			gotUID, gotGID = uid, gid
			return errStopAtGitClone
		})

		_ = RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if !cloneReached {
			t.Fatal("expected successful rootful realignment to pass gate and reach gitClone")
		}
		if gotUID != 1002 || gotGID != 1003 {
			t.Errorf("gitClone got uid=%d gid=%d, want 1002:1003", gotUID, gotGID)
		}
	})

	t.Run("rootful with unset SCION_HOST_UID/GID is unaffected", func(t *testing.T) {
		testutil.ScrubHubEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("SCION_HOST_UID", "")
		t.Setenv("SCION_HOST_GID", "")
		withRootfulInitSeams(t, 0, 0, 0, true, true)

		cloneReached := false
		withRunGitCloneWorkspace(t, func(int, int, string, bool) error { cloneReached = true; return errStopAtGitClone })

		_ = RunInit([]string{"true"}, InitRunOptions{DisableTermSignalForwarding: true})
		if !cloneReached {
			t.Error("expected rootful container with unset SCION_HOST_UID/GID to pass realignment gate and reach gitClone")
		}
	})
}
