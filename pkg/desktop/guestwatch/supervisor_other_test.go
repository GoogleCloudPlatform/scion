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
	"testing"
	"time"
)

func TestSupervisorUnsupportedPlatformFailsClosed(t *testing.T) {
	reg := NewCaptureRegistry()
	sup, err := NewSupervisor(SupervisorConfig{
		Registry:               reg,
		RootDir:                "/run/guestwatch",
		ChildExitRetireTimeout: time.Second,
		Spawn: func(context.Context, ChildLaunchSpec) (*SpawnedChild, error) {
			return nil, ErrCaptureUnsupported
		},
	})
	if sup != nil || !errors.Is(err, ErrCaptureUnsupported) {
		t.Fatalf("NewSupervisor on non-linux = (%v, %v), want (nil, ErrCaptureUnsupported)", sup, err)
	}

	var stub Supervisor
	if stub.ContainmentState() != ContainmentUnknown {
		t.Fatalf("ContainmentState = %v, want ContainmentUnknown", stub.ContainmentState())
	}
	if _, ok := stub.ActiveGeneration(); ok {
		t.Fatal("ActiveGeneration should report false on non-linux")
	}
	if _, ok := stub.BlockedEvidence(); ok {
		t.Fatal("BlockedEvidence should report false on non-linux")
	}
	if _, err := stub.StartGeneration(context.Background()); !errors.Is(err, ErrCaptureUnsupported) {
		t.Fatalf("StartGeneration = %v, want ErrCaptureUnsupported", err)
	}
	if err := stub.RetireActive(context.Background()); !errors.Is(err, ErrCaptureUnsupported) {
		t.Fatalf("RetireActive = %v, want ErrCaptureUnsupported", err)
	}
	if err := stub.Recover(context.Background()); !errors.Is(err, ErrCaptureUnsupported) {
		t.Fatalf("Recover = %v, want ErrCaptureUnsupported", err)
	}
	if err := stub.RecoverUnknown(context.Background(), RecoveryAttestation{
		IndependentContainmentVerified: true,
		Reason:                         "test",
	}); !errors.Is(err, ErrCaptureUnsupported) {
		t.Fatalf("RecoverUnknown = %v, want ErrCaptureUnsupported", err)
	}
}
