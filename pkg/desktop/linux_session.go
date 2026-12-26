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

package desktop

import (
	"context"
	"time"
)

// Default Linux headless Wayland/WayVNC session parameters.
const (
	DefaultSwayBin        = "sway"
	DefaultWayVNCBin      = "wayvnc"
	DefaultEditorBin      = "mousepad"
	DefaultSessionWidth   = 1280
	DefaultSessionHeight  = 720
	DefaultStartupTimeout = 15 * time.Second
	DefaultShutdownGrace  = 3 * time.Second
)

// LinuxWaylandSessionConfig configures the Linux headless Wayland (sway) +
// wayvnc + optional GUI editor session launcher.
type LinuxWaylandSessionConfig struct {
	// SwayBin is the sway compositor executable name or path (default "sway").
	SwayBin string
	// WayVNCBin is the wayvnc RFB server executable name or path (default "wayvnc").
	WayVNCBin string
	// EditorBin is the optional GUI editor executable name or path launched
	// inside the session's WAYLAND_DISPLAY (default "mousepad" via
	// DefaultLinuxWaylandSessionConfig). Empty disables editor launch.
	EditorBin string

	// Optional extra arguments prepended before launcher-managed flags
	// (useful for testing with subprocess helpers).
	SwayArgs   []string
	WayVNCArgs []string
	EditorArgs []string

	// ExtraEnv appends additional KEY=VALUE environment entries to launched
	// session processes.
	ExtraEnv []string

	// Width and Height pin the headless virtual output resolution (default 1280x720).
	Width  int
	Height int

	// StartupTimeout bounds waiting for sway's WAYLAND_DISPLAY socket and
	// wayvnc's loopback TCP listener (default 15s).
	StartupTimeout time.Duration

	// ShutdownGrace bounds waiting for SIGTERM before escalating to SIGKILL
	// during session teardown (default 3s).
	ShutdownGrace time.Duration

	// BaseRuntimeDir is the parent directory under which per-allocation private
	// 0700 XDG_RUNTIME_DIR directories are created. Empty defaults to os.TempDir().
	BaseRuntimeDir string
}

// DefaultLinuxWaylandSessionConfig returns the production defaults for a
// headless Linux Wayland (sway) + wayvnc + mousepad desktop session.
func DefaultLinuxWaylandSessionConfig() LinuxWaylandSessionConfig {
	return LinuxWaylandSessionConfig{
		SwayBin:        DefaultSwayBin,
		WayVNCBin:      DefaultWayVNCBin,
		EditorBin:      DefaultEditorBin,
		Width:          DefaultSessionWidth,
		Height:         DefaultSessionHeight,
		StartupTimeout: DefaultStartupTimeout,
		ShutdownGrace:  DefaultShutdownGrace,
	}
}

func (c LinuxWaylandSessionConfig) normalized() LinuxWaylandSessionConfig {
	if c.SwayBin == "" {
		c.SwayBin = DefaultSwayBin
	}
	if c.WayVNCBin == "" {
		c.WayVNCBin = DefaultWayVNCBin
	}
	if c.Width <= 0 {
		c.Width = DefaultSessionWidth
	}
	if c.Height <= 0 {
		c.Height = DefaultSessionHeight
	}
	if c.StartupTimeout <= 0 {
		c.StartupTimeout = DefaultStartupTimeout
	}
	if c.ShutdownGrace <= 0 {
		c.ShutdownGrace = DefaultShutdownGrace
	}
	return c
}

// NewLinuxWaylandSourceFactory returns a SourceFactory that provisions an
// isolated headless Wayland (sway) + loopback-only wayvnc (+ optional GUI
// editor) session per desktop allocation and connects a single RFBCaptureSource
// to it. On non-Linux platforms the returned factory fails closed with
// errors.ErrUnsupported.
func NewLinuxWaylandSourceFactory(cfg LinuxWaylandSessionConfig) SourceFactory {
	norm := cfg.normalized()
	return func(ctx context.Context, desktopID, allocationID string) (CaptureSource, error) {
		return startLinuxWaylandSession(ctx, norm, desktopID, allocationID)
	}
}
