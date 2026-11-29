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

//go:build !unix

package telemetry

import (
	"errors"
	"testing"
)

// holdOutboxLock fails closed on platforms without flock(2), matching
// analytics_outbox_other.go.
func holdOutboxLock(t *testing.T, _ string) func() {
	t.Helper()
	t.Fatalf("analytics outbox: locking: %v on this platform", errors.ErrUnsupported)
	return func() {}
}
