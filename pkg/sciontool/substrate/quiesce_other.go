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

package substrate

import (
	"context"
	"fmt"
)

// DefaultQuiesceWorkload stops the detached tmux server running as the scion
// workload user. Linux builds (quiesce_linux.go) additionally scan /proc and
// terminate all remaining scion-UID workload processes.
func DefaultQuiesceWorkload(ctx context.Context) error {
	resp := runExec(ctx, "scion", []string{"tmux", "kill-server"}, nil, defaultQuiesceTimeout)
	switch resp.ExitCode {
	case 0, 1, 127:
		return nil
	default:
		return fmt.Errorf("quiesce workload tmux server failed with exit code %d", resp.ExitCode)
	}
}
