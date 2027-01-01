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

//go:build !linux

package guestwatch

import (
	"context"
	"errors"
	"time"
)

// Fixed safe sentinel errors matching supervisor_linux.go.
var (
	ErrSupervisorInvalidConfig      = errors.New("guestwatch: invalid supervisor configuration")
	ErrSupervisorContainmentBlocked = errors.New("guestwatch: capture listener containment blocked")
	ErrSupervisorContainmentUnknown = errors.New("guestwatch: capture listener containment unknown")
	ErrSupervisorShutdownTimeout    = errors.New("guestwatch: supervisor shutdown timed out")
	ErrSupervisorStartupFailed      = errors.New("guestwatch: capture child startup failed")
	ErrSupervisorActiveGeneration   = errors.New("guestwatch: capture generation already active")
	ErrSupervisorNoActiveGeneration = errors.New("guestwatch: no active capture generation")
	ErrSupervisorRecoveryRequired   = errors.New("guestwatch: explicit supervisor recovery required")
)

// ContainmentState reports the supervisor's current listener containment state.
type ContainmentState uint8

const (
	ContainmentClear ContainmentState = iota
	ContainmentBlocked
	ContainmentUnknown
)

// ChildLaunchSpec describes the per-attempt directory and socket paths.
type ChildLaunchSpec struct {
	AttemptID         uint64
	AttemptDir        string
	CaptureSocketPath string
	ControlSocketPath string
}

// SpawnedChild represents a live capture child process.
type SpawnedChild struct {
	PID       int
	Terminate func() error
	Kill      func() error
	Wait      func() error
	Ready     func(ctx context.Context) error
}

// ChildSpawner creates and starts a capture child process for spec. The passed
// ctx bounds the spawn call only; implementations must not bind the spawned
// child process's lifetime to ctx (for example, do not use exec.CommandContext).
type ChildSpawner func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error)

// SupervisorConfig configures a guest capture Supervisor.
type SupervisorConfig struct {
	Registry               *CaptureRegistry
	RootDir                string
	ChildExitRetireTimeout time.Duration
	ShutdownTimeout        time.Duration
	StartupTimeout         time.Duration
	Spawn                  ChildSpawner
	PeerUID                *uint32
}

// GenerationRecord is an immutable snapshot of one generation or startup
// attempt's ownership and kernel-listener evidence.
type GenerationRecord struct {
	AttemptID         uint64
	PublishedID       uint64
	Published         bool
	ChildPID          int
	PeerUID           uint32
	AttemptDir        string
	CaptureSocketPath string
	ControlSocketPath string
	CaptureInode      uint64
	ControlInode      uint64
}

// RecoveryAttestation records an independently established external recovery.
type RecoveryAttestation struct {
	IndependentContainmentVerified bool
	Reason                         string
}

// Supervisor is unsupported on non-Linux platforms and always fails closed.
type Supervisor struct{}

// NewSupervisor always fails closed with ErrCaptureUnsupported on non-Linux
// platforms.
func NewSupervisor(SupervisorConfig) (*Supervisor, error) {
	return nil, ErrCaptureUnsupported
}

func (*Supervisor) ContainmentState() ContainmentState { return ContainmentUnknown }

func (*Supervisor) ActiveGeneration() (GenerationRecord, bool) { return GenerationRecord{}, false }

func (*Supervisor) BlockedEvidence() (GenerationRecord, bool) { return GenerationRecord{}, false }

func (*Supervisor) StartGeneration(context.Context) (uint64, error) {
	return 0, ErrCaptureUnsupported
}

func (*Supervisor) RetireActive(context.Context) error {
	return ErrCaptureUnsupported
}

func (*Supervisor) Recover(context.Context) error {
	return ErrCaptureUnsupported
}

func (*Supervisor) RecoverUnknown(context.Context, RecoveryAttestation) error {
	return ErrCaptureUnsupported
}
