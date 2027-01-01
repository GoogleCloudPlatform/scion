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
)

func TestCaptureUnixUnsupportedPlatformFailsClosed(t *testing.T) {
	reg := NewCaptureRegistry()
	exitCh := make(chan struct{})
	defer close(exitCh)

	if err := reg.Publish(1, CaptureEndpoint{
		SocketPath: "/var/run/capture.sock",
		PeerUID:    1000,
		PeerPID:    42,
		ExitCh:     exitCh,
	}); !errors.Is(err, ErrCaptureUnsupported) {
		t.Fatalf("Publish on non-linux = %v, want ErrCaptureUnsupported", err)
	}

	if _, _, err := reg.Acquire(context.Background()); !errors.Is(err, ErrCaptureUnsupported) {
		t.Fatalf("Acquire on non-linux = %v, want ErrCaptureUnsupported", err)
	}

	if _, err := dialCaptureUnix(context.Background(), CaptureEndpoint{
		SocketPath: "/var/run/capture.sock",
		PeerUID:    1000,
		PeerPID:    42,
		ExitCh:     exitCh,
	}, nil); !errors.Is(err, ErrCaptureUnsupported) {
		t.Fatalf("dialCaptureUnix on non-linux = %v, want ErrCaptureUnsupported", err)
	}
}
