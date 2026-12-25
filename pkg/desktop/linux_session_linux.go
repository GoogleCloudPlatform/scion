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
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	sessionPollInterval     = 20 * time.Millisecond
	sessionDialProbeTimeout = 200 * time.Millisecond
	sessionKillWaitCap      = 5 * time.Second
	sessionMaxStderrBytes   = 4096
)

// limitedBuffer keeps up to limit bytes written to it so long-lived child
// processes cannot accumulate unbounded stderr in memory while startup
// failures still surface useful diagnostics.
type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

type managedChild struct {
	name   string
	reaped chan struct{}
}

// linuxWaylandCaptureSource wraps a single RFBCaptureSource backed by an
// isolated headless sway + wayvnc (+ optional editor) process group and
// private XDG_RUNTIME_DIR.
type linuxWaylandCaptureSource struct {
	rfb           *RFBCaptureSource
	runtimeDir    string
	pgid          int
	shutdownGrace time.Duration

	mu        sync.Mutex
	children  []managedChild
	closeOnce sync.Once
}

func (s *linuxWaylandCaptureSource) Start(ctx context.Context, onFrame func(*Framebuffer)) error {
	return s.rfb.Start(ctx, onFrame)
}

func (s *linuxWaylandCaptureSource) LatestFrame() *Framebuffer {
	return s.rfb.LatestFrame()
}

func (s *linuxWaylandCaptureSource) InjectInput(ev InputEvent) error {
	return s.rfb.InjectInput(ev)
}

func (s *linuxWaylandCaptureSource) SetLivenessCallbacks(onLiveness, onStalled func()) {
	s.rfb.SetLivenessCallbacks(onLiveness, onStalled)
}

func (s *linuxWaylandCaptureSource) addChild(name string, cmd *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	reaped := make(chan struct{})
	s.mu.Lock()
	s.children = append(s.children, managedChild{name: name, reaped: reaped})
	s.mu.Unlock()
	go func() {
		defer close(reaped)
		done <- cmd.Wait()
		close(done)
	}()
	return done
}

func (s *linuxWaylandCaptureSource) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		if s.rfb != nil {
			if err := s.rfb.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				closeErr = err
			}
		}
		s.terminateProcessGroup()
		if s.runtimeDir != "" {
			if err := os.RemoveAll(s.runtimeDir); err != nil && closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}

func (s *linuxWaylandCaptureSource) terminateProcessGroup() {
	s.mu.Lock()
	children := append([]managedChild(nil), s.children...)
	pgid := s.pgid
	grace := s.shutdownGrace
	s.mu.Unlock()

	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	}
	if waitAllChildren(children, grace) {
		return
	}
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	_ = waitAllChildren(children, sessionKillWaitCap)
}

func waitAllChildren(children []managedChild, timeout time.Duration) bool {
	if len(children) == 0 {
		return true
	}
	allDone := make(chan struct{})
	go func() {
		for _, ch := range children {
			<-ch.reaped
		}
		close(allDone)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-allDone:
		return true
	case <-timer.C:
		return false
	}
}

func startLinuxWaylandSession(ctx context.Context, cfg LinuxWaylandSessionConfig, desktopID, allocationID string) (CaptureSource, error) {
	startCtx, startCancel := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer startCancel()

	// 1. Create isolated private 0700 XDG_RUNTIME_DIR for this allocation.
	baseDir := cfg.BaseRuntimeDir
	if baseDir != "" {
		if err := os.MkdirAll(baseDir, 0o700); err != nil {
			return nil, fmt.Errorf("create base runtime dir: %w", err)
		}
	}
	runtimeDir, err := os.MkdirTemp(baseDir, "scion-dt-")
	if err != nil {
		return nil, fmt.Errorf("create private XDG_RUNTIME_DIR: %w", err)
	}
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		_ = os.RemoveAll(runtimeDir)
		return nil, fmt.Errorf("chmod private XDG_RUNTIME_DIR: %w", err)
	}

	session := &linuxWaylandCaptureSource{
		runtimeDir:    runtimeDir,
		shutdownGrace: cfg.ShutdownGrace,
	}
	cleanupNeeded := true
	defer func() {
		if cleanupNeeded {
			_ = session.Close()
		}
	}()

	// 2. Reserve an ephemeral loopback TCP port strictly on 127.0.0.1.
	port, err := allocateLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("allocate loopback RFB port: %w", err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	// 3. Write minimal headless sway config (pinned virtual output resolution,
	// no screen lock or idle blanking).
	swayConfPath := filepath.Join(runtimeDir, "sway.conf")
	swayConf := fmt.Sprintf(
		"output HEADLESS-1 resolution %dx%d\noutput * bg #203040 solid_color\ndefault_border normal\n",
		cfg.Width, cfg.Height,
	)
	if err := os.WriteFile(swayConfPath, []byte(swayConf), 0o600); err != nil {
		return nil, fmt.Errorf("write headless sway config: %w", err)
	}

	// 4. Launch sway in its own process group.
	swayArgs := make([]string, 0, len(cfg.SwayArgs)+2)
	swayArgs = append(swayArgs, cfg.SwayArgs...)
	swayArgs = append(swayArgs, "-c", swayConfPath)
	swayCmd := exec.Command(cfg.SwayBin, swayArgs...)
	swayCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	swayStderr := &limitedBuffer{limit: sessionMaxStderrBytes}
	swayCmd.Stderr = swayStderr
	swayEnvOverrides := map[string]string{
		"XDG_RUNTIME_DIR":         runtimeDir,
		"SWAYSOCK":                filepath.Join(runtimeDir, "sway-ipc.sock"),
		"WLR_BACKENDS":            "headless",
		"WLR_LIBINPUT_NO_DEVICES": "1",
		"SCION_DESKTOP_ID":        desktopID,
		"SCION_ALLOCATION_ID":     allocationID,
	}
	if !envHasKey(os.Environ(), "WLR_RENDERER") && !envHasKey(cfg.ExtraEnv, "WLR_RENDERER") {
		swayEnvOverrides["WLR_RENDERER"] = "pixman"
	}
	swayCmd.Env = buildSessionEnv(os.Environ(), swayEnvOverrides, cfg.ExtraEnv)

	if err := swayCmd.Start(); err != nil {
		return nil, fmt.Errorf("start sway (%s): %w", cfg.SwayBin, err)
	}
	session.pgid = swayCmd.Process.Pid
	swayDone := session.addChild("sway", swayCmd)

	waylandDisplay, err := waitForWaylandSocket(startCtx, runtimeDir, swayDone, swayStderr)
	if err != nil {
		return nil, err
	}

	// 5. Launch wayvnc attached to WAYLAND_DISPLAY bound strictly to 127.0.0.1:<port>.
	wayvncArgs := make([]string, 0, len(cfg.WayVNCArgs)+2)
	wayvncArgs = append(wayvncArgs, cfg.WayVNCArgs...)
	wayvncArgs = append(wayvncArgs, "127.0.0.1", strconv.Itoa(port))
	wayvncCmd := exec.Command(cfg.WayVNCBin, wayvncArgs...)
	wayvncCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: session.pgid}
	wayvncStderr := &limitedBuffer{limit: sessionMaxStderrBytes}
	wayvncCmd.Stderr = wayvncStderr
	wayvncCmd.Env = buildSessionEnv(os.Environ(), map[string]string{
		"XDG_RUNTIME_DIR":     runtimeDir,
		"WAYLAND_DISPLAY":     waylandDisplay,
		"SCION_DESKTOP_ID":    desktopID,
		"SCION_ALLOCATION_ID": allocationID,
	}, cfg.ExtraEnv)

	if err := wayvncCmd.Start(); err != nil {
		return nil, fmt.Errorf("start wayvnc (%s): %w", cfg.WayVNCBin, err)
	}
	wayvncDone := session.addChild("wayvnc", wayvncCmd)

	if err := waitForLoopbackTCP(startCtx, addr, swayDone, swayStderr, wayvncDone, wayvncStderr); err != nil {
		return nil, err
	}

	// 6. Optionally launch configured GUI editor inside WAYLAND_DISPLAY.
	if cfg.EditorBin != "" {
		editorCmd := exec.Command(cfg.EditorBin, cfg.EditorArgs...)
		editorCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: session.pgid}
		editorStderr := &limitedBuffer{limit: sessionMaxStderrBytes}
		editorCmd.Stderr = editorStderr
		editorCmd.Env = buildSessionEnv(os.Environ(), map[string]string{
			"XDG_RUNTIME_DIR":     runtimeDir,
			"WAYLAND_DISPLAY":     waylandDisplay,
			"GDK_BACKEND":         "wayland",
			"QT_QPA_PLATFORM":     "wayland",
			"SDL_VIDEODRIVER":     "wayland",
			"SCION_DESKTOP_ID":    desktopID,
			"SCION_ALLOCATION_ID": allocationID,
		}, cfg.ExtraEnv)
		if err := editorCmd.Start(); err != nil {
			return nil, fmt.Errorf("start desktop editor (%s): %w", cfg.EditorBin, err)
		}
		_ = session.addChild("editor", editorCmd)
	}

	// 7. Create the single RFBCaptureSource bound to 127.0.0.1:<port>.
	session.rfb = NewRFBCaptureSource(addr, 1)
	cleanupNeeded = false
	return session, nil
}

func allocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	_ = ln.Close()
	if !ok || tcpAddr.Port <= 0 {
		return 0, errors.New("failed to determine ephemeral loopback port")
	}
	return tcpAddr.Port, nil
}

func waitForWaylandSocket(ctx context.Context, runtimeDir string, swayDone <-chan error, swayStderr *limitedBuffer) (string, error) {
	ticker := time.NewTicker(sessionPollInterval)
	defer ticker.Stop()
	for {
		if sockName, ok := findWaylandSocket(runtimeDir); ok {
			return sockName, nil
		}
		select {
		case err := <-swayDone:
			return "", fmt.Errorf("sway exited before creating WAYLAND_DISPLAY socket (err=%v, stderr=%q)", err, swayStderr.String())
		case <-ctx.Done():
			return "", fmt.Errorf("timed out waiting for sway WAYLAND_DISPLAY socket in %s: %w (stderr=%q)", runtimeDir, ctx.Err(), swayStderr.String())
		case <-ticker.C:
		}
	}
}

func findWaylandSocket(runtimeDir string) (string, bool) {
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "wayland-") || strings.HasSuffix(name, ".lock") {
			continue
		}
		fi, err := os.Stat(filepath.Join(runtimeDir, name))
		if err == nil && fi.Mode()&os.ModeSocket != 0 {
			return name, true
		}
	}
	return "", false
}

func waitForLoopbackTCP(
	ctx context.Context,
	addr string,
	swayDone <-chan error,
	swayStderr *limitedBuffer,
	wayvncDone <-chan error,
	wayvncStderr *limitedBuffer,
) error {
	dialer := &net.Dialer{Timeout: sessionDialProbeTimeout}
	ticker := time.NewTicker(sessionPollInterval)
	defer ticker.Stop()
	for {
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case exitErr := <-wayvncDone:
			return fmt.Errorf("wayvnc exited before listening on %s (err=%v, stderr=%q)", addr, exitErr, wayvncStderr.String())
		case exitErr := <-swayDone:
			return fmt.Errorf("sway exited while waiting for wayvnc on %s (err=%v, stderr=%q)", addr, exitErr, swayStderr.String())
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for wayvnc on %s: %w (stderr=%q)", addr, ctx.Err(), wayvncStderr.String())
		case <-ticker.C:
		}
	}
}

func envHasKey(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// buildSessionEnv filters inherited display/session variables so the isolated
// Wayland session never leaks into a host display, then applies overrides and
// optional extra entries.
func buildSessionEnv(base []string, overrides map[string]string, extra []string) []string {
	stripped := map[string]bool{
		"DISPLAY":                 true,
		"WAYLAND_DISPLAY":         true,
		"XDG_RUNTIME_DIR":         true,
		"SWAYSOCK":                true,
		"WLR_BACKENDS":            true,
		"WLR_LIBINPUT_NO_DEVICES": true,
	}
	out := make([]string, 0, len(base)+len(overrides)+len(extra))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if stripped[k] {
			continue
		}
		if _, overridden := overrides[k]; overridden {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	out = append(out, extra...)
	return out
}
