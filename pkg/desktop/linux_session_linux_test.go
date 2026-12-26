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

//go:build linux

package desktop

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHelperLinuxWaylandProcess is a subprocess helper invoked by the Linux
// Wayland session launcher tests via GO_WANT_HELPER_PROCESS=1.
func TestHelperLinuxWaylandProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	// Arguments after "--" start with the helper role ("sway", "wayvnc", "editor").
	idx := -1
	for i, arg := range os.Args {
		if arg == "--" {
			idx = i
			break
		}
	}
	if idx < 0 || idx+1 >= len(os.Args) {
		fmt.Fprintln(os.Stderr, "helper missing role after --")
		os.Exit(2)
	}
	role := os.Args[idx+1]
	roleArgs := os.Args[idx+2:]

	recordPID := func(envKey string) {
		if p := os.Getenv(envKey); p != "" {
			_ = os.WriteFile(p, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
	}
	recordEnv := func(envKey string) {
		if p := os.Getenv(envKey); p != "" {
			_ = os.WriteFile(p, []byte(strings.Join(os.Environ(), "\n")), 0o600)
		}
	}

	switch role {
	case "sway", "sway-ignore-sigterm":
		recordPID("SCION_TEST_SWAY_PID_FILE")
		recordEnv("SCION_TEST_SWAY_ENV_FILE")
		xdg := os.Getenv("XDG_RUNTIME_DIR")
		if xdg == "" {
			fmt.Fprintln(os.Stderr, "XDG_RUNTIME_DIR not set")
			os.Exit(3)
		}
		if os.Getenv("WLR_BACKENDS") != "headless" {
			fmt.Fprintf(os.Stderr, "unexpected WLR_BACKENDS=%q\n", os.Getenv("WLR_BACKENDS"))
			os.Exit(4)
		}
		if os.Getenv("WLR_LIBINPUT_NO_DEVICES") != "1" {
			fmt.Fprintf(os.Stderr, "unexpected WLR_LIBINPUT_NO_DEVICES=%q\n", os.Getenv("WLR_LIBINPUT_NO_DEVICES"))
			os.Exit(5)
		}
		if p := os.Getenv("SCION_TEST_RUNTIME_DIR_FILE"); p != "" {
			_ = os.WriteFile(p, []byte(xdg), 0o600)
		}
		// Verify -c <sway.conf> was passed and is readable.
		confFound := false
		for i := 0; i+1 < len(roleArgs); i++ {
			if roleArgs[i] == "-c" {
				if data, err := os.ReadFile(roleArgs[i+1]); err == nil && strings.Contains(string(data), "HEADLESS-1") {
					confFound = true
				}
			}
		}
		if !confFound {
			fmt.Fprintf(os.Stderr, "sway config missing or invalid in args %v\n", roleArgs)
			os.Exit(6)
		}

		sockPath := filepath.Join(xdg, "wayland-1")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen unix %s: %v\n", sockPath, err)
			os.Exit(7)
		}
		defer func() { _ = ln.Close() }()

		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		if role == "sway-ignore-sigterm" {
			// Intentionally ignore SIGTERM to test SIGKILL escalation.
			for range sigCh {
			}
		}
		<-sigCh
		os.Exit(0)

	case "wayvnc-fail":
		recordPID("SCION_TEST_WAYVNC_PID_FILE")
		fmt.Fprintln(os.Stderr, "simulated wayvnc startup failure")
		os.Exit(42)

	case "wayvnc":
		recordPID("SCION_TEST_WAYVNC_PID_FILE")
		recordEnv("SCION_TEST_WAYVNC_ENV_FILE")
		xdg := os.Getenv("XDG_RUNTIME_DIR")
		if xdg == "" {
			fmt.Fprintln(os.Stderr, "wayvnc XDG_RUNTIME_DIR not set")
			os.Exit(9)
		}
		if os.Getenv("WAYLAND_DISPLAY") != "wayland-1" {
			fmt.Fprintf(os.Stderr, "unexpected WAYLAND_DISPLAY=%q\n", os.Getenv("WAYLAND_DISPLAY"))
			os.Exit(10)
		}
		if len(roleArgs) < 2 || roleArgs[len(roleArgs)-2] != "--unix-socket" {
			fmt.Fprintf(os.Stderr, "wayvnc must be invoked with --unix-socket <path>, got args: %v\n", roleArgs)
			os.Exit(11)
		}
		sockPath := roleArgs[len(roleArgs)-1]
		if filepath.Dir(sockPath) != xdg {
			fmt.Fprintf(os.Stderr, "wayvnc socket %q must live inside XDG_RUNTIME_DIR %q\n", sockPath, xdg)
			os.Exit(12)
		}
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "wayvnc listen unix %s: %v\n", sockPath, err)
			os.Exit(13)
		}
		defer func() { _ = ln.Close() }()

		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		go func() {
			<-sigCh
			_ = ln.Close()
			os.Exit(0)
		}()

		frame := MakeLiveTestFrame(32, 24, 1, 0xAB)
		for {
			conn, err := ln.Accept()
			if err != nil {
				os.Exit(0)
			}
			go serveFakeRFBConn(conn, frame)
		}

	case "editor":
		recordPID("SCION_TEST_EDITOR_PID_FILE")
		recordEnv("SCION_TEST_EDITOR_ENV_FILE")
		if os.Getenv("WAYLAND_DISPLAY") != "wayland-1" {
			fmt.Fprintf(os.Stderr, "editor unexpected WAYLAND_DISPLAY=%q\n", os.Getenv("WAYLAND_DISPLAY"))
			os.Exit(20)
		}
		if os.Getenv("GDK_BACKEND") != "wayland" {
			fmt.Fprintf(os.Stderr, "editor unexpected GDK_BACKEND=%q\n", os.Getenv("GDK_BACKEND"))
			os.Exit(21)
		}
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		<-sigCh
		os.Exit(0)

	default:
		fmt.Fprintf(os.Stderr, "unknown helper role %q\n", role)
		os.Exit(99)
	}
}

func serveFakeRFBConn(conn net.Conn, frame *Framebuffer) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	// 1. Server ProtocolVersion.
	if _, err := conn.Write([]byte(RFBProtocolVersion38)); err != nil {
		return
	}
	clientVer := make([]byte, 12)
	if _, err := io.ReadFull(br, clientVer); err != nil {
		return
	}
	// 2. Security types: 1 type = None (1).
	if _, err := conn.Write([]byte{1, RFBSecurityNone}); err != nil {
		return
	}
	secChoice, err := br.ReadByte()
	if err != nil || secChoice != RFBSecurityNone {
		return
	}
	// SecurityResult: OK (0).
	if _, err := conn.Write([]byte{0, 0, 0, 0}); err != nil {
		return
	}
	// 3. ClientInit.
	if _, err := br.ReadByte(); err != nil {
		return
	}
	// 4. ServerInit.
	if _, err := conn.Write(EncodeRFBServerInit(frame.Width, frame.Height, "Fake WayVNC")); err != nil {
		return
	}
	// 5. Handle client messages.
	for {
		msgType, err := br.ReadByte()
		if err != nil {
			return
		}
		switch msgType {
		case RFBMsgSetPixelFormat:
			var rest [19]byte
			if _, err := io.ReadFull(br, rest[:]); err != nil {
				return
			}
		case RFBMsgSetEncodings:
			var hdr [3]byte
			if _, err := io.ReadFull(br, hdr[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint16(hdr[1:3])
			if _, err := io.CopyN(io.Discard, br, int64(n)*4); err != nil {
				return
			}
		case RFBMsgFramebufferUpdateRequest:
			var req [9]byte
			if _, err := io.ReadFull(br, req[:]); err != nil {
				return
			}
			if _, err := conn.Write(EncodeRFBFramebufferUpdateRaw(frame)); err != nil {
				return
			}
		case RFBMsgKeyEvent:
			var rest [7]byte
			if _, err := io.ReadFull(br, rest[:]); err != nil {
				return
			}
		case RFBMsgPointerEvent:
			var rest [5]byte
			if _, err := io.ReadFull(br, rest[:]); err != nil {
				return
			}
		case RFBMsgClientCutText:
			var hdr [7]byte
			if _, err := io.ReadFull(br, hdr[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(hdr[3:7])
			if _, err := io.CopyN(io.Discard, br, int64(n)); err != nil {
				return
			}
		default:
			return
		}
	}
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		raw, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		v, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || v <= 0 {
			return false
		}
		pid = v
		return true
	}, 3*time.Second, 20*time.Millisecond, "expected PID file %s to be written", path)
	return pid
}

func assertProcessGone(t *testing.T, pid int, label string) {
	t.Helper()
	require.Eventually(t, func() bool {
		err := syscall.Kill(pid, 0)
		return errors.Is(err, syscall.ESRCH)
	}, 3*time.Second, 20*time.Millisecond, "expected %s process (pid=%d) to be terminated and reaped", label, pid)
}

func helperSessionConfig(t *testing.T, swayRole, wayvncRole, editorRole string) (LinuxWaylandSessionConfig, string, string, string, string) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)

	markerDir := t.TempDir()
	rtBase, err := os.MkdirTemp("", "dt-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(rtBase) })
	swayPIDFile := filepath.Join(markerDir, "sway.pid")
	wayvncPIDFile := filepath.Join(markerDir, "wayvnc.pid")
	editorPIDFile := filepath.Join(markerDir, "editor.pid")
	runtimeDirFile := filepath.Join(markerDir, "runtime.dir")

	cfg := LinuxWaylandSessionConfig{
		SwayBin:        exe,
		SwayArgs:       []string{"-test.run=^TestHelperLinuxWaylandProcess$", "--", swayRole},
		WayVNCBin:      exe,
		WayVNCArgs:     []string{"-test.run=^TestHelperLinuxWaylandProcess$", "--", wayvncRole},
		Width:          1280,
		Height:         720,
		StartupTimeout: 5 * time.Second,
		ShutdownGrace:  500 * time.Millisecond,
		BaseRuntimeDir: rtBase,
		ExtraEnv: []string{
			"GO_WANT_HELPER_PROCESS=1",
			"SCION_TEST_SWAY_PID_FILE=" + swayPIDFile,
			"SCION_TEST_WAYVNC_PID_FILE=" + wayvncPIDFile,
			"SCION_TEST_EDITOR_PID_FILE=" + editorPIDFile,
			"SCION_TEST_RUNTIME_DIR_FILE=" + runtimeDirFile,
		},
	}
	if editorRole != "" {
		cfg.EditorBin = exe
		cfg.EditorArgs = []string{"-test.run=^TestHelperLinuxWaylandProcess$", "--", editorRole}
	}
	return cfg, swayPIDFile, wayvncPIDFile, editorPIDFile, runtimeDirFile
}

func TestLinuxWaylandSession_HappyPath_FrameAndProcessGroupCleanup(t *testing.T) {
	cfg, swayPIDFile, wayvncPIDFile, editorPIDFile, runtimeDirFile := helperSessionConfig(t, "sway", "wayvnc", "editor")
	factory := NewLinuxWaylandSourceFactory(cfg)

	src, err := factory(context.Background(), "desktop-1", "alloc-1")
	require.NoError(t, err)

	swayPID := readPIDFile(t, swayPIDFile)
	wayvncPID := readPIDFile(t, wayvncPIDFile)
	editorPID := readPIDFile(t, editorPIDFile)

	rawRuntimeDir, err := os.ReadFile(runtimeDirFile)
	require.NoError(t, err)
	runtimeDir := strings.TrimSpace(string(rawRuntimeDir))
	fi, err := os.Stat(runtimeDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "XDG_RUNTIME_DIR must be private 0700")

	wayvncSock := filepath.Join(runtimeDir, "wayvnc.sock")
	sockInfo, err := os.Lstat(wayvncSock)
	require.NoError(t, err)
	assert.NotZero(t, sockInfo.Mode()&os.ModeSocket, "wayvnc must listen on a private Unix domain socket")

	mux := NewSessionMultiplexer("alloc-1", "Test Linux Desktop", 1, 1, src)
	mux.Start(context.Background())

	// Wait for a real RFB frame from fake wayvnc through RFBCaptureSource over Unix socket.
	require.Eventually(t, func() bool {
		fb := src.LatestFrame()
		return fb != nil && fb.CaptureHealthy && !IsGrayOrBlankFrame(fb)
	}, 5*time.Second, 20*time.Millisecond, "expected live non-gray RFB frame from wayvnc unix socket")

	fb := src.LatestFrame()
	require.NotNil(t, fb)
	assert.Equal(t, uint16(32), fb.Width)
	assert.Equal(t, uint16(24), fb.Height)
	assert.Equal(t, byte(0xAB), fb.Pixels[0])

	// Closing the multiplexer must terminate the entire process group, reap all
	// children (zero zombies), and remove the private XDG_RUNTIME_DIR and socket.
	require.NoError(t, mux.Close())

	assertProcessGone(t, swayPID, "sway")
	assertProcessGone(t, wayvncPID, "wayvnc")
	assertProcessGone(t, editorPID, "editor")

	_, sockStatErr := os.Stat(wayvncSock)
	assert.True(t, os.IsNotExist(sockStatErr), "expected wayvnc unix socket %s to be removed", wayvncSock)
	_, statErr := os.Stat(runtimeDir)
	assert.True(t, os.IsNotExist(statErr), "expected private XDG_RUNTIME_DIR %s to be removed", runtimeDir)
}

func TestLinuxWaylandSession_EnvAllowlistStripsParentSecrets(t *testing.T) {
	// Unit-test buildSessionEnv directly for allowlist semantics.
	env := buildSessionEnv([]string{
		"PATH=/usr/bin",
		"HOME=/home/test",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TERM=xterm-256color",
		"TMPDIR=/tmp",
		"SCION_HUB_TOKEN=super-secret-hub-token",
		"GITHUB_TOKEN=ghp_super_secret",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"DISPLAY=:0",
	}, map[string]string{
		"XDG_RUNTIME_DIR": "/tmp/private",
		"WAYLAND_DISPLAY": "wayland-1",
	}, nil)
	envJoined := strings.Join(env, "\n")
	assert.Contains(t, envJoined, "PATH=/usr/bin")
	assert.Contains(t, envJoined, "LANG=C.UTF-8")
	assert.Contains(t, envJoined, "LC_ALL=C.UTF-8")
	assert.Contains(t, envJoined, "XDG_RUNTIME_DIR=/tmp/private")
	assert.NotContains(t, envJoined, "SCION_HUB_TOKEN")
	assert.NotContains(t, envJoined, "GITHUB_TOKEN")
	assert.NotContains(t, envJoined, "AWS_SECRET_ACCESS_KEY")
	assert.NotContains(t, envJoined, "DISPLAY=:0")

	// End-to-end subprocess check: parent secrets must NOT appear in sway,
	// wayvnc, or editor child environments.
	t.Setenv("SCION_HUB_TOKEN", "secret-hub-token-must-not-leak")
	t.Setenv("GITHUB_TOKEN", "secret-github-token-must-not-leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-aws-key-must-not-leak")
	t.Setenv("LANG", "C.UTF-8")

	cfg, _, _, _, _ := helperSessionConfig(t, "sway", "wayvnc", "editor")
	envDir := t.TempDir()
	swayEnvFile := filepath.Join(envDir, "sway.env")
	wayvncEnvFile := filepath.Join(envDir, "wayvnc.env")
	editorEnvFile := filepath.Join(envDir, "editor.env")
	cfg.ExtraEnv = append(cfg.ExtraEnv,
		"SCION_TEST_SWAY_ENV_FILE="+swayEnvFile,
		"SCION_TEST_WAYVNC_ENV_FILE="+wayvncEnvFile,
		"SCION_TEST_EDITOR_ENV_FILE="+editorEnvFile,
	)

	src, err := NewLinuxWaylandSourceFactory(cfg)(context.Background(), "desktop-env", "alloc-env")
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })

	for name, path := range map[string]string{
		"sway":   swayEnvFile,
		"wayvnc": wayvncEnvFile,
		"editor": editorEnvFile,
	} {
		var content string
		require.Eventually(t, func() bool {
			raw, rErr := os.ReadFile(path)
			if rErr != nil || len(raw) == 0 {
				return false
			}
			content = string(raw)
			return true
		}, 3*time.Second, 20*time.Millisecond, "expected %s env dump file", name)

		assert.NotContains(t, content, "SCION_HUB_TOKEN", "%s must not inherit SCION_HUB_TOKEN", name)
		assert.NotContains(t, content, "GITHUB_TOKEN", "%s must not inherit GITHUB_TOKEN", name)
		assert.NotContains(t, content, "AWS_SECRET_ACCESS_KEY", "%s must not inherit AWS_SECRET_ACCESS_KEY", name)
		assert.Contains(t, content, "LANG=C.UTF-8", "%s should inherit allowlisted LANG", name)
		assert.Contains(t, content, "XDG_RUNTIME_DIR=", "%s must receive isolated XDG_RUNTIME_DIR", name)
	}
}

func TestLinuxWaylandSession_PartialFailureCleanup_WayVNCExits(t *testing.T) {
	cfg, swayPIDFile, _, _, runtimeDirFile := helperSessionConfig(t, "sway", "wayvnc-fail", "editor")
	factory := NewLinuxWaylandSourceFactory(cfg)

	src, err := factory(context.Background(), "desktop-fail", "alloc-fail")
	require.Error(t, err)
	assert.Nil(t, src)
	assert.Contains(t, err.Error(), "wayvnc")

	swayPID := readPIDFile(t, swayPIDFile)
	assertProcessGone(t, swayPID, "sway")

	rawRuntimeDir, err := os.ReadFile(runtimeDirFile)
	require.NoError(t, err)
	runtimeDir := strings.TrimSpace(string(rawRuntimeDir))
	_, statErr := os.Stat(runtimeDir)
	assert.True(t, os.IsNotExist(statErr), "expected XDG_RUNTIME_DIR %s to be removed on partial startup failure", runtimeDir)
}

func TestLinuxWaylandSession_PartialFailureCleanup_EditorSpawnFails(t *testing.T) {
	cfg, swayPIDFile, wayvncPIDFile, _, runtimeDirFile := helperSessionConfig(t, "sway", "wayvnc", "")
	cfg.EditorBin = filepath.Join(t.TempDir(), "nonexistent-editor-binary")
	factory := NewLinuxWaylandSourceFactory(cfg)

	src, err := factory(context.Background(), "desktop-editor-fail", "alloc-editor-fail")
	require.Error(t, err)
	assert.Nil(t, src)
	assert.Contains(t, err.Error(), "start desktop editor")

	swayPID := readPIDFile(t, swayPIDFile)
	wayvncPID := readPIDFile(t, wayvncPIDFile)
	assertProcessGone(t, swayPID, "sway")
	assertProcessGone(t, wayvncPID, "wayvnc")

	rawRuntimeDir, err := os.ReadFile(runtimeDirFile)
	require.NoError(t, err)
	runtimeDir := strings.TrimSpace(string(rawRuntimeDir))
	_, statErr := os.Stat(runtimeDir)
	assert.True(t, os.IsNotExist(statErr), "expected XDG_RUNTIME_DIR %s to be removed when editor spawn fails", runtimeDir)
}

func TestLinuxWaylandSession_SIGKILLEscalation(t *testing.T) {
	cfg, swayPIDFile, wayvncPIDFile, _, runtimeDirFile := helperSessionConfig(t, "sway-ignore-sigterm", "wayvnc", "")
	cfg.ShutdownGrace = 100 * time.Millisecond
	factory := NewLinuxWaylandSourceFactory(cfg)

	src, err := factory(context.Background(), "desktop-sigkill", "alloc-sigkill")
	require.NoError(t, err)

	swayPID := readPIDFile(t, swayPIDFile)
	wayvncPID := readPIDFile(t, wayvncPIDFile)
	rawRuntimeDir, err := os.ReadFile(runtimeDirFile)
	require.NoError(t, err)
	runtimeDir := strings.TrimSpace(string(rawRuntimeDir))

	require.NoError(t, src.Close())
	assertProcessGone(t, swayPID, "sway")
	assertProcessGone(t, wayvncPID, "wayvnc")
	_, statErr := os.Stat(runtimeDir)
	assert.True(t, os.IsNotExist(statErr), "expected XDG_RUNTIME_DIR %s to be removed after SIGKILL escalation", runtimeDir)
}

func TestBrokerDesktopManager_ShutdownCleansUpAllAllocations(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	baseDir := t.TempDir()
	rtBase, err := os.MkdirTemp("", "dt-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(rtBase) })

	var pidFiles []string
	var rtFiles []string
	cfg := LinuxWaylandSessionConfig{
		SwayBin:        exe,
		SwayArgs:       []string{"-test.run=^TestHelperLinuxWaylandProcess$", "--", "sway"},
		WayVNCBin:      exe,
		WayVNCArgs:     []string{"-test.run=^TestHelperLinuxWaylandProcess$", "--", "wayvnc"},
		EditorBin:      exe,
		EditorArgs:     []string{"-test.run=^TestHelperLinuxWaylandProcess$", "--", "editor"},
		StartupTimeout: 5 * time.Second,
		ShutdownGrace:  500 * time.Millisecond,
		BaseRuntimeDir: rtBase,
		ExtraEnv:       []string{"GO_WANT_HELPER_PROCESS=1"},
	}

	// Wrap factory to give each allocation its own PID/runtime-dir marker files.
	idx := 0
	factory := func(ctx context.Context, desktopID, allocationID string) (CaptureSource, error) {
		idx++
		perCfg := cfg
		swayPF := filepath.Join(baseDir, fmt.Sprintf("sway-%d.pid", idx))
		wayvncPF := filepath.Join(baseDir, fmt.Sprintf("wayvnc-%d.pid", idx))
		editorPF := filepath.Join(baseDir, fmt.Sprintf("editor-%d.pid", idx))
		rtPF := filepath.Join(baseDir, fmt.Sprintf("rt-%d.dir", idx))
		pidFiles = append(pidFiles, swayPF, wayvncPF, editorPF)
		rtFiles = append(rtFiles, rtPF)
		perCfg.ExtraEnv = append(append([]string(nil), cfg.ExtraEnv...),
			"SCION_TEST_SWAY_PID_FILE="+swayPF,
			"SCION_TEST_WAYVNC_PID_FILE="+wayvncPF,
			"SCION_TEST_EDITOR_PID_FILE="+editorPF,
			"SCION_TEST_RUNTIME_DIR_FILE="+rtPF,
		)
		return NewLinuxWaylandSourceFactory(perCfg)(ctx, desktopID, allocationID)
	}

	mgr := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-shutdown-test",
		TargetID:           "linux:broker-shutdown-test",
		SupportedWorkloads: []string{"agents", "desktops"},
		EnabledWorkloads:   []string{"agents", "desktops"},
		MaxDesktops:        4,
		SourceFactory:      factory,
	})

	alloc1, err := mgr.ReserveAndCreate(context.Background(), "proj-1", "d-1", "Desktop 1", 1, 1)
	require.NoError(t, err)
	require.NotNil(t, alloc1)
	alloc2, err := mgr.ReserveAndCreate(context.Background(), "proj-1", "d-2", "Desktop 2", 1, 1)
	require.NoError(t, err)
	require.NotNil(t, alloc2)

	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 2, used)
	assert.Equal(t, 0, releases)

	pids := make([]int, 0, len(pidFiles))
	for _, pf := range pidFiles {
		pids = append(pids, readPIDFile(t, pf))
	}
	rtDirs := make([]string, 0, len(rtFiles))
	for _, rf := range rtFiles {
		raw, rErr := os.ReadFile(rf)
		require.NoError(t, rErr)
		rtDirs = append(rtDirs, strings.TrimSpace(string(raw)))
	}

	// Host shutdown must tear down every active allocation cleanly.
	require.NoError(t, mgr.Shutdown())
	// Calling Shutdown a second time must be idempotent.
	require.NoError(t, mgr.Shutdown())

	used, _, releases = mgr.CapacitySnapshot()
	assert.Equal(t, 0, used)
	assert.Equal(t, 2, releases)

	for _, pid := range pids {
		assertProcessGone(t, pid, "session child")
	}
	for _, dir := range rtDirs {
		_, statErr := os.Stat(dir)
		assert.True(t, os.IsNotExist(statErr), "expected runtime dir %s to be removed on Shutdown", dir)
	}

	// New allocations must be refused after Shutdown.
	_, err = mgr.ReserveAndCreate(context.Background(), "proj-1", "d-3", "Desktop 3", 1, 1)
	assert.ErrorIs(t, err, ErrBrokerDesktopManagerClosed)
}

func TestLinuxWaylandSession_FenceReplacesFrozenWayVNCKeepsSwayAndEditor(t *testing.T) {
	cfg, swayPIDFile, wayvncPIDFile, editorPIDFile, _ := helperSessionConfig(t, "sway", "wayvnc", "editor")
	src, err := NewLinuxWaylandSourceFactory(cfg)(context.Background(), "desktop-1", "alloc-fence")
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })
	session, ok := src.(*linuxWaylandCaptureSource)
	require.True(t, ok)

	swayPID := readPIDFile(t, swayPIDFile)
	editorPID := readPIDFile(t, editorPIDFile)
	oldWayVNC := readPIDFile(t, wayvncPIDFile)

	// A stopped consumer cannot be asked to exit; SIGKILL still reaps it.
	require.NoError(t, syscall.Kill(oldWayVNC, syscall.SIGSTOP))
	require.NoError(t, session.fenceWayVNC(context.Background()))

	assertProcessGone(t, oldWayVNC, "frozen wayvnc")
	require.NoError(t, syscall.Kill(swayPID, 0), "sway must survive the consumer replacement")
	require.NoError(t, syscall.Kill(editorPID, 0), "editor must survive the consumer replacement")
	require.Eventually(t, func() bool { return readPIDFileOnce(wayvncPIDFile) != oldWayVNC }, 3*time.Second, 20*time.Millisecond)
	c, err := net.DialTimeout("unix", session.wayvncSock, time.Second)
	require.NoError(t, err, "replacement wayvnc must listen on the same private socket")
	_ = c.Close()
}

func readPIDFileOnce(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	v, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return v
}
