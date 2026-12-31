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

// Package dockermgmt implements desktop.ManagementProvider against the Docker
// Engine HTTP API over a Unix socket (zero host subprocess execution, zero media or
// capture plumbing, immutable image ID pin, daemon-serialized deterministic
// container naming, and exact mapped-process verification).
package dockermgmt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
)

const (
	// Label keys attached to every container managed by dockermgmt.
	LabelManaged      = "scion.desktop.managed"
	LabelRunID        = "scion.desktop.run_id"
	LabelProjectID    = "scion.desktop.project_id"
	LabelDesktopID    = "scion.desktop.desktop_id"
	LabelAllocationID = "scion.desktop.allocation_id"
	LabelOperationID  = "scion.desktop.operation_id"
	LabelIncarnation  = "scion.desktop.incarnation"
	LabelName         = "scion.desktop.name"

	defaultInventoryTimeout    = 10 * time.Second
	defaultInspectTimeout      = 10 * time.Second
	defaultCreateTimeout       = 30 * time.Second
	defaultDestroyTimeout      = 15 * time.Second
	defaultServiceReadyTimeout = 15 * time.Second
	defaultAppMapTimeout       = 10 * time.Second
	defaultPollInterval        = 100 * time.Millisecond
)

var (
	validRunIDPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	validImageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	unsafeNameChars     = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// Config configures a Docker Engine API ManagementProvider.
type Config struct {
	// RunID scopes all containers created and inventoried by this provider.
	// Required; must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$.
	RunID string
	// ImageID is the pinned immutable Docker image ID ("sha256:<64 hex>").
	// Mutable tags or non-sha256 references are rejected.
	ImageID string
	// SocketPath is the Docker Engine Unix socket path (default /var/run/docker.sock).
	// Ignored when HTTPClient is provided.
	SocketPath string
	// HTTPClient optionally overrides the HTTP client (for mock-Engine tests).
	HTTPClient *http.Client
	// BaseURL optionally overrides the Docker Engine API base URL.
	BaseURL string
	// APIVersion optionally overrides the Docker Engine API version prefix.
	APIVersion string

	// Bounded per-call timeouts. Zero or negative values use conservative defaults.
	InventoryTimeout    time.Duration
	InspectTimeout      time.Duration
	CreateTimeout       time.Duration
	DestroyTimeout      time.Duration
	ServiceReadyTimeout time.Duration
	AppMapTimeout       time.Duration
	PollInterval        time.Duration

	// Optional deterministic hooks for tests (nil in normal use).
	OnContainerCreated func(containerID string)
	BeforeAppDispatch  func(ctx context.Context, containerID string, req desktop.ManagementCreateRequest) error
	AfterAppDispatch   func(ctx context.Context, containerID string, req desktop.ManagementCreateRequest) error
}

// ValidateImageID verifies that id is a full immutable Docker image ID
// ("sha256:" followed by 64 lowercase hex characters).
func ValidateImageID(id string) error {
	if !validImageIDPattern.MatchString(id) {
		return fmt.Errorf("image ID must be an immutable sha256:<64-hex> digest, got %q", id)
	}
	return nil
}

// ContainerName returns the unique, deterministic container name for
// (runID, allocationID). Stable across manager/provider restarts; ownership is
// NEVER inferred from this name alone.
func ContainerName(runID, allocationID string) string {
	h := sha256.Sum256([]byte(runID + "\x00" + allocationID))
	suffix := hex.EncodeToString(h[:6])
	cleanRun := sanitizeNameSegment(runID, 24)
	cleanAlloc := sanitizeNameSegment(allocationID, 32)
	return fmt.Sprintf("scion-desktop-%s-%s-%s", cleanRun, cleanAlloc, suffix)
}

func sanitizeNameSegment(s string, maxLen int) string {
	cleaned := unsafeNameChars.ReplaceAllString(s, "-")
	cleaned = strings.Trim(cleaned, ".-_")
	if cleaned == "" {
		cleaned = "x"
	}
	if len(cleaned) > maxLen {
		cleaned = cleaned[:maxLen]
		cleaned = strings.TrimRight(cleaned, ".-_")
		if cleaned == "" {
			cleaned = "x"
		}
	}
	return cleaned
}

// Provider is a concrete desktop.ManagementProvider backed by the Docker
// Engine HTTP API.
type Provider struct {
	cfg    Config
	client *engineClient
}

var _ desktop.ManagementProvider = (*Provider)(nil)

// New constructs a validated Docker Engine ManagementProvider.
func New(cfg Config) (*Provider, error) {
	if !validRunIDPattern.MatchString(cfg.RunID) {
		return nil, fmt.Errorf("dockermgmt: invalid RunID %q", cfg.RunID)
	}
	if err := ValidateImageID(cfg.ImageID); err != nil {
		return nil, fmt.Errorf("dockermgmt: %w", err)
	}
	if cfg.InventoryTimeout <= 0 {
		cfg.InventoryTimeout = defaultInventoryTimeout
	}
	if cfg.InspectTimeout <= 0 {
		cfg.InspectTimeout = defaultInspectTimeout
	}
	if cfg.CreateTimeout <= 0 {
		cfg.CreateTimeout = defaultCreateTimeout
	}
	if cfg.DestroyTimeout <= 0 {
		cfg.DestroyTimeout = defaultDestroyTimeout
	}
	if cfg.ServiceReadyTimeout <= 0 {
		cfg.ServiceReadyTimeout = defaultServiceReadyTimeout
	}
	if cfg.ServiceReadyTimeout > cfg.CreateTimeout {
		cfg.ServiceReadyTimeout = cfg.CreateTimeout
	}
	if cfg.AppMapTimeout <= 0 {
		cfg.AppMapTimeout = defaultAppMapTimeout
	}
	if cfg.AppMapTimeout > cfg.CreateTimeout {
		cfg.AppMapTimeout = cfg.CreateTimeout
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	return &Provider{
		cfg:    cfg,
		client: newEngineClient(cfg.SocketPath, cfg.BaseURL, cfg.APIVersion, cfg.HTTPClient),
	}, nil
}

// Inventory returns lightweight accounting rows for every container scoped to
// this provider's RunID. It never starts an app and never runs container exec.
func (p *Provider) Inventory(ctx context.Context) ([]desktop.ManagementInventoryEntry, error) {
	invCtx, cancel := context.WithTimeout(ctx, p.cfg.InventoryTimeout)
	defer cancel()

	containers, err := p.client.listContainersByLabels(invCtx, []string{
		LabelManaged + "=true",
		LabelRunID + "=" + p.cfg.RunID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]desktop.ManagementInventoryEntry, 0, len(containers))
	for _, c := range containers {
		inc, _ := strconv.ParseInt(c.Labels[LabelIncarnation], 10, 64)
		out = append(out, desktop.ManagementInventoryEntry{
			InstanceID:   c.ID,
			AllocationID: c.Labels[LabelAllocationID],
			DesktopID:    c.Labels[LabelDesktopID],
			ProjectID:    c.Labels[LabelProjectID],
			Incarnation:  inc,
			OperationID:  c.Labels[LabelOperationID],
			Name:         c.Labels[LabelName],
			Running:      c.State == "running",
		})
	}
	return out, nil
}

type containerLifecycleState int

const (
	containerStateInvalid containerLifecycleState = iota
	containerStateCreated
	containerStateRunning
	containerStateStopped
)

func classifyContainerState(status string, running bool) containerLifecycleState {
	switch status {
	case "created":
		if !running {
			return containerStateCreated
		}
		return containerStateInvalid
	case "running":
		if running {
			return containerStateRunning
		}
		return containerStateInvalid
	case "exited", "dead":
		if !running {
			return containerStateStopped
		}
		return containerStateInvalid
	default:
		return containerStateInvalid
	}
}

func (p *Provider) buildBaseStatus(info *containerInspect, state containerLifecycleState) desktop.ManagementInstanceStatus {
	inc, _ := strconv.ParseInt(info.Config.Labels[LabelIncarnation], 10, 64)
	return desktop.ManagementInstanceStatus{
		InstanceID:   info.ID,
		AllocationID: info.Config.Labels[LabelAllocationID],
		DesktopID:    info.Config.Labels[LabelDesktopID],
		ProjectID:    info.Config.Labels[LabelProjectID],
		Incarnation:  inc,
		OperationID:  info.Config.Labels[LabelOperationID],
		Name:         info.Config.Labels[LabelName],
		Present:      true,
		Running:      state == containerStateRunning,
	}
}

func (p *Provider) matchesCreateIdentity(info *containerInspect, expectedID string, req desktop.ManagementCreateRequest) bool {
	if info == nil || info.ID == "" {
		return false
	}
	if expectedID != "" && info.ID != expectedID {
		return false
	}
	inc, err := strconv.ParseInt(info.Config.Labels[LabelIncarnation], 10, 64)
	if err != nil {
		return false
	}
	return info.Image == p.cfg.ImageID &&
		info.Config.Labels[LabelManaged] == "true" &&
		info.Config.Labels[LabelRunID] == p.cfg.RunID &&
		info.Config.Labels[LabelProjectID] == req.ProjectID &&
		info.Config.Labels[LabelDesktopID] == req.DesktopID &&
		info.Config.Labels[LabelAllocationID] == req.AllocationID &&
		info.Config.Labels[LabelOperationID] == req.OperationID &&
		inc == req.Incarnation
}

func (p *Provider) probeRunningReadiness(ctx context.Context, instanceID string, st *desktop.ManagementInstanceStatus) error {
	// Read-only exec 1 as 10002:10002: verify display alias + Sway tree + /proc/<pid>/status.
	svcOut, _, svcExit, err := p.client.runExecAttached(ctx, instanceID, execCreateRequest{
		User: serviceUserSpec,
		Env: []string{
			"HOME=/home/scion-capture",
			"XDG_RUNTIME_DIR=/run/user/10002",
		},
		Cmd: []string{"/usr/bin/python3", "-c", serviceInspectScript},
	})
	if err != nil {
		return fmt.Errorf("service inspect exec: %w", err)
	}
	if svcExit != 0 {
		return fmt.Errorf("service inspect exec exited with status %d", svcExit)
	}
	svcRes, err := parseServiceInspect(svcOut)
	if err != nil {
		return err
	}

	// Collect candidate mapped PIDs for read-only exec 2 as 10001:10003.
	var procRes appProcInspectResult
	if svcRes.DisplayReady && svcRes.SwayIPCOK && len(svcRes.Nodes) > 0 {
		pidStrs := make([]string, 0, len(svcRes.Nodes))
		seen := make(map[int]struct{}, len(svcRes.Nodes))
		for _, n := range svcRes.Nodes {
			if n.PID > 0 {
				if _, ok := seen[n.PID]; !ok {
					seen[n.PID] = struct{}{}
					pidStrs = append(pidStrs, strconv.Itoa(n.PID))
				}
			}
		}
		if len(pidStrs) > 0 {
			appOut, _, appExit, err := p.client.runExecAttached(ctx, instanceID, execCreateRequest{
				User: appUserSpec,
				Env: []string{
					"HOME=/home/desktop",
					"XDG_RUNTIME_DIR=/run/user/10001",
				},
				Cmd: []string{"/usr/bin/python3", "-c", appProcInspectScript, strings.Join(pidStrs, ",")},
			})
			if err != nil {
				return fmt.Errorf("app proc inspect exec: %w", err)
			}
			if appExit != 0 {
				return fmt.Errorf("app proc inspect exec exited with status %d", appExit)
			}
			procRes, err = parseAppProcInspect(appOut)
			if err != nil {
				return err
			}
		}
	}

	st.ProtectedDisplayReady, st.NonRootApp, st.InteractiveAppRunning, st.ReasonCode = evaluateInspection(svcRes, procRes)
	return nil
}

// Inspect performs an exact-instance observation of instanceID: verifies the
// exact container ID, pinned immutable image ID, identity labels, protected
// Wayland display alias, Sway window tree, and live non-root UID 10001
// /usr/bin/foot process bound to the protected display.
func (p *Provider) Inspect(ctx context.Context, instanceID string) (desktop.ManagementInstanceStatus, error) {
	if instanceID == "" {
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("dockermgmt: empty instance ID")
	}
	inspCtx, cancel := context.WithTimeout(ctx, p.cfg.InspectTimeout)
	defer cancel()

	info, err := p.client.inspectContainer(inspCtx, instanceID)
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			return desktop.ManagementInstanceStatus{
				InstanceID: instanceID,
				Present:    false,
				ReasonCode: desktop.ReasonInstanceAbsent,
			}, nil
		}
		return desktop.ManagementInstanceStatus{}, err
	}

	state := classifyContainerState(info.State.Status, info.State.Running)
	st := p.buildBaseStatus(info, state)

	// Verify exact immutable ID, managed marker, run scope, and pinned immutable image ID.
	if info.ID != instanceID ||
		info.Config.Labels[LabelManaged] != "true" ||
		info.Config.Labels[LabelRunID] != p.cfg.RunID ||
		info.Image != p.cfg.ImageID {
		st.ReasonCode = desktop.ReasonIdentityMismatch
		return st, nil
	}
	if state != containerStateRunning {
		st.ReasonCode = desktop.ReasonInstanceNotRunning
		return st, nil
	}

	if err := p.probeRunningReadiness(inspCtx, instanceID, &st); err != nil {
		return desktop.ManagementInstanceStatus{}, err
	}
	return st, nil
}

// Create serializes container admission at the Docker daemon via a unique
// deterministic container name per scoped allocation. Only the winning
// container creator starts the container and dispatches ONE fixed non-root
// interactive /usr/bin/foot exec; a name-conflict observer inspects ONLY and
// never dispatches an app launch.
func (p *Provider) Create(ctx context.Context, req desktop.ManagementCreateRequest) (desktop.ManagementInstanceStatus, error) {
	if req.OperationID == "" || req.AllocationID == "" || req.ProjectID == "" || req.DesktopID == "" || req.Incarnation <= 0 {
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: incomplete create request", desktop.ErrCreateRefusedBeforeStart)
	}
	createCtx, cancel := context.WithTimeout(ctx, p.cfg.CreateTimeout)
	defer cancel()

	name := ContainerName(p.cfg.RunID, req.AllocationID)
	createReq := containerCreateRequest{
		Image: p.cfg.ImageID,
		User:  serviceUserSpec,
		Env: []string{
			"HOME=/home/scion-capture",
			"XDG_RUNTIME_DIR=/run/user/10002",
		},
		Cmd: []string{"service"},
		Labels: map[string]string{
			LabelManaged:      "true",
			LabelRunID:        p.cfg.RunID,
			LabelProjectID:    req.ProjectID,
			LabelDesktopID:    req.DesktopID,
			LabelAllocationID: req.AllocationID,
			LabelOperationID:  req.OperationID,
			LabelIncarnation:  strconv.FormatInt(req.Incarnation, 10),
			LabelName:         req.Name,
		},
		HostConfig: containerHostConfig{
			NetworkMode: "none",
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges:true"},
			GroupAdd:    []string{strconv.Itoa(displayGroupGID)},
			Privileged:  false,
		},
	}

	containerID, err := p.client.createContainer(createCtx, name, createReq)
	if err != nil {
		if isStatus(err, http.StatusConflict) {
			// Name-conflict observer: NEVER start an app or retry exec.
			return p.observeConflictingContainer(createCtx, name, req)
		}
		if isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusBadRequest) {
			return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: %v", desktop.ErrCreateRefusedBeforeStart, err)
		}
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: create container: %v", desktop.ErrProviderUnconfirmed, err)
	}
	if containerID == "" {
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: docker create returned empty container ID", desktop.ErrProviderUnconfirmed)
	}
	if p.cfg.OnContainerCreated != nil {
		p.cfg.OnContainerCreated(containerID)
	}

	// Winning creator: start container, wait for protected display, dispatch
	// ONE fixed non-root /usr/bin/foot exec, and wait for mapped readiness.
	if err := p.client.startContainer(createCtx, containerID); err != nil {
		return desktop.ManagementInstanceStatus{InstanceID: containerID}, fmt.Errorf("%w: start container: %v", desktop.ErrProviderUnconfirmed, err)
	}

	if err := p.waitForProtectedDisplay(createCtx, containerID); err != nil {
		return desktop.ManagementInstanceStatus{InstanceID: containerID}, fmt.Errorf("%w: %v", desktop.ErrProviderUnconfirmed, err)
	}

	if p.cfg.BeforeAppDispatch != nil {
		if err := p.cfg.BeforeAppDispatch(createCtx, containerID, req); err != nil {
			return desktop.ManagementInstanceStatus{InstanceID: containerID}, fmt.Errorf("%w: %v", desktop.ErrProviderUnconfirmed, err)
		}
	}

	// Single fixed non-root interactive app launch by exact immutable container ID.
	// Once dispatched, NEVER retry exec; only inspection may recover it.
	execID, err := p.client.createExec(createCtx, containerID, execCreateRequest{
		User:         appUserSpec,
		AttachStdin:  false,
		AttachStdout: false,
		AttachStderr: false,
		Tty:          false,
		Env: []string{
			"HOME=/home/desktop",
			"XDG_RUNTIME_DIR=/run/user/10001",
			"WAYLAND_DISPLAY=" + protectedDisplayAlias,
		},
		Cmd: []string{expectedAppExecutable, "/bin/sh"},
	})
	if err != nil {
		return desktop.ManagementInstanceStatus{InstanceID: containerID}, fmt.Errorf("%w: create app exec: %v", desktop.ErrProviderUnconfirmed, err)
	}
	if err := p.client.startExecDetached(createCtx, execID); err != nil {
		return desktop.ManagementInstanceStatus{InstanceID: containerID}, fmt.Errorf("%w: start app exec: %v", desktop.ErrProviderUnconfirmed, err)
	}

	if p.cfg.AfterAppDispatch != nil {
		if err := p.cfg.AfterAppDispatch(createCtx, containerID, req); err != nil {
			return desktop.ManagementInstanceStatus{InstanceID: containerID}, fmt.Errorf("%w: %v", desktop.ErrProviderUnconfirmed, err)
		}
	}

	return p.waitForMappedApp(createCtx, containerID, req, false)
}

func (p *Provider) observeConflictingContainer(ctx context.Context, name string, req desktop.ManagementCreateRequest) (desktop.ManagementInstanceStatus, error) {
	// Conservatively reject multiple containers matching this allocation.
	entries, err := p.Inventory(ctx)
	if err != nil {
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: inventory after name conflict: %v", desktop.ErrProviderUnconfirmed, err)
	}
	var matchedEntry *desktop.ManagementInventoryEntry
	matches := 0
	for i := range entries {
		if entries[i].AllocationID == req.AllocationID {
			matches++
			matchedEntry = &entries[i]
		}
	}
	if matches > 1 {
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: multiple containers found for allocation %s", desktop.ErrProviderUnconfirmed, req.AllocationID)
	}

	info, err := p.client.inspectContainer(ctx, name)
	if err != nil {
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: inspect conflicting container: %v", desktop.ErrProviderUnconfirmed, err)
	}
	if !p.matchesCreateIdentity(info, "", req) {
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: conflicting container %s has mismatched identity or image", desktop.ErrProviderUnconfirmed, info.ID)
	}
	if matchedEntry != nil && matchedEntry.InstanceID != info.ID {
		return desktop.ManagementInstanceStatus{}, fmt.Errorf("%w: conflicting container ID changed from inventory %s to name inspect %s", desktop.ErrProviderUnconfirmed, matchedEntry.InstanceID, info.ID)
	}

	initState := classifyContainerState(info.State.Status, info.State.Running)
	st := p.buildBaseStatus(info, initState)
	switch initState {
	case containerStateCreated:
		if matchedEntry != nil && matchedEntry.Running {
			st.ReasonCode = desktop.ReasonInstanceNotRunning
			return st, fmt.Errorf("%w: conflicting container %s regressed from running to created (%s)", desktop.ErrProviderUnconfirmed, info.ID, st.ReasonCode)
		}
		// Inspection ONLY: never start the container or launch an app on a conflicting container.
		return p.waitForMappedApp(ctx, info.ID, req, true)
	case containerStateRunning:
		// Inspection ONLY: already observed running, so created is never permitted hereafter.
		return p.waitForMappedApp(ctx, info.ID, req, false)
	default:
		st.ReasonCode = desktop.ReasonInstanceNotRunning
		return st, fmt.Errorf("%w: conflicting container %s is not running (%s)", desktop.ErrProviderUnconfirmed, info.ID, st.ReasonCode)
	}
}

func (p *Provider) waitForProtectedDisplay(ctx context.Context, containerID string) error {
	waitCtx, cancel := context.WithTimeout(ctx, p.cfg.ServiceReadyTimeout)
	defer cancel()

	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()

	for {
		info, err := p.client.inspectContainer(waitCtx, containerID)
		if err != nil {
			if waitCtx.Err() != nil {
				return fmt.Errorf("protected display wait timed out: %w", waitCtx.Err())
			}
		} else if classifyContainerState(info.State.Status, info.State.Running) != containerStateRunning {
			return fmt.Errorf("container %s exited before protected display became ready", containerID)
		} else {
			svcOut, _, exitCode, execErr := p.client.runExecAttached(waitCtx, containerID, execCreateRequest{
				User: serviceUserSpec,
				Env: []string{
					"HOME=/home/scion-capture",
					"XDG_RUNTIME_DIR=/run/user/10002",
				},
				Cmd: []string{"/usr/bin/python3", "-c", serviceInspectScript},
			})
			if execErr == nil && exitCode == 0 {
				if svcRes, perr := parseServiceInspect(svcOut); perr == nil && svcRes.DisplayReady && svcRes.SwayIPCOK {
					return nil
				}
			}
		}

		select {
		case <-waitCtx.Done():
			return fmt.Errorf("protected display not ready: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (p *Provider) waitForMappedApp(ctx context.Context, containerID string, req desktop.ManagementCreateRequest, allowPendingCreated bool) (desktop.ManagementInstanceStatus, error) {
	waitCtx, cancel := context.WithTimeout(ctx, p.cfg.AppMapTimeout)
	defer cancel()

	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()

	seenRunning := !allowPendingCreated
	var lastStatus desktop.ManagementInstanceStatus
	lastStatus.InstanceID = containerID
	var lastErr error

	for {
		inspCtx, inspCancel := context.WithTimeout(waitCtx, p.cfg.InspectTimeout)
		info, err := p.client.inspectContainer(inspCtx, containerID)
		if err != nil {
			inspCancel()
			if isStatus(err, http.StatusNotFound) {
				st := desktop.ManagementInstanceStatus{
					InstanceID: containerID,
					Present:    false,
					ReasonCode: desktop.ReasonInstanceAbsent,
				}
				return st, fmt.Errorf("%w: container %s is not running (%s)", desktop.ErrProviderUnconfirmed, containerID, st.ReasonCode)
			}
			if waitCtx.Err() != nil {
				return lastStatus, fmt.Errorf("%w: interactive app not mapped for %s: %v", desktop.ErrProviderUnconfirmed, containerID, waitCtx.Err())
			}
			lastErr = err
		} else {
			state := classifyContainerState(info.State.Status, info.State.Running)
			st := p.buildBaseStatus(info, state)
			lastStatus = st

			// Validate exact requested identity before any readiness exec or state transition.
			if !p.matchesCreateIdentity(info, containerID, req) {
				inspCancel()
				st.ReasonCode = desktop.ReasonIdentityMismatch
				return st, fmt.Errorf("%w: container %s identity mismatch (%s)", desktop.ErrProviderUnconfirmed, containerID, st.ReasonCode)
			}

			switch state {
			case containerStateCreated:
				inspCancel()
				st.ReasonCode = desktop.ReasonInstanceNotRunning
				if !allowPendingCreated || seenRunning {
					return st, fmt.Errorf("%w: container %s is not running (%s)", desktop.ErrProviderUnconfirmed, containerID, st.ReasonCode)
				}
				lastStatus = st
				lastErr = fmt.Errorf("reason=%s", st.ReasonCode)

			case containerStateRunning:
				// Latch verified running state before readiness probes so a probe error
				// cannot forget that the container has already been observed running.
				seenRunning = true
				probeErr := p.probeRunningReadiness(inspCtx, containerID, &st)
				inspCancel()
				if probeErr != nil {
					if waitCtx.Err() != nil {
						return lastStatus, fmt.Errorf("%w: interactive app not mapped for %s: %v", desktop.ErrProviderUnconfirmed, containerID, waitCtx.Err())
					}
					lastErr = probeErr
				} else {
					lastStatus = st
					if st.Present && st.Running && st.NonRootApp && st.ProtectedDisplayReady && st.InteractiveAppRunning &&
						st.InstanceID == containerID &&
						st.ProjectID == req.ProjectID && st.DesktopID == req.DesktopID &&
						st.AllocationID == req.AllocationID && st.OperationID == req.OperationID &&
						st.Incarnation == req.Incarnation {
						return st, nil
					}
					lastErr = fmt.Errorf("reason=%s", st.ReasonCode)
				}

			default:
				inspCancel()
				st.ReasonCode = desktop.ReasonInstanceNotRunning
				return st, fmt.Errorf("%w: container %s is not running (%s)", desktop.ErrProviderUnconfirmed, containerID, st.ReasonCode)
			}
		}

		select {
		case <-waitCtx.Done():
			return lastStatus, fmt.Errorf("%w: interactive app not mapped for %s: %v", desktop.ErrProviderUnconfirmed, containerID, lastErr)
		case <-ticker.C:
		}
	}
}

// DestroyInstance conditionally destroys the exact immutable container
// instanceID after verifying its full ID, run scope, and identity labels match
// expected. It never looks up a victim by container name or allocation label
// at deletion time, and confirms absence after removal.
func (p *Provider) DestroyInstance(ctx context.Context, instanceID string, expected desktop.ManagementInstanceIdentity) error {
	if instanceID == "" || expected.InstanceID != instanceID ||
		expected.AllocationID == "" || expected.OperationID == "" {
		return fmt.Errorf("%w: invalid conditional destroy identity", desktop.ErrOperationMismatch)
	}
	destroyCtx, cancel := context.WithTimeout(ctx, p.cfg.DestroyTimeout)
	defer cancel()

	info, err := p.client.inspectContainer(destroyCtx, instanceID)
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil
		}
		return fmt.Errorf("inspect before destroy: %w", err)
	}
	inc, incErr := strconv.ParseInt(info.Config.Labels[LabelIncarnation], 10, 64)
	if incErr != nil ||
		info.ID != instanceID ||
		info.Config.Labels[LabelManaged] != "true" ||
		info.Config.Labels[LabelRunID] != p.cfg.RunID ||
		info.Config.Labels[LabelProjectID] != expected.ProjectID ||
		info.Config.Labels[LabelDesktopID] != expected.DesktopID ||
		info.Config.Labels[LabelAllocationID] != expected.AllocationID ||
		info.Config.Labels[LabelOperationID] != expected.OperationID ||
		inc != expected.Incarnation {
		return fmt.Errorf("%w: container %s identity does not match expected", desktop.ErrOperationMismatch, instanceID)
	}

	if err := p.client.removeContainerForce(destroyCtx, instanceID); err != nil && !isStatus(err, http.StatusNotFound) {
		return fmt.Errorf("remove container %s: %w", instanceID, err)
	}

	// Confirm absence of exact instanceID.
	_, err = p.client.inspectContainer(destroyCtx, instanceID)
	if err == nil {
		return fmt.Errorf("%w: container %s still present after delete", desktop.ErrProviderUnconfirmed, instanceID)
	}
	if !isStatus(err, http.StatusNotFound) {
		return fmt.Errorf("%w: verify absence of %s: %v", desktop.ErrProviderUnconfirmed, instanceID, err)
	}
	return nil
}
