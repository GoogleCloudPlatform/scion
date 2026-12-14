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

//go:build unix

package cmd

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveTaskContent_RejectsFIFOWithoutBlocking verifies that a named pipe
// (FIFO) passed via a --config file:// task URI is refused by the pre-open
// regular-file check instead of blocking forever on open/read.
func TestResolveTaskContent_RejectsFIFOWithoutBlocking(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "task.fifo")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

	_, err := resolveTaskContent("file://"+fifoPath, "/tmp")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")
}

// TestApplyTaskFile_RejectsFIFOWithoutBlocking verifies that a named pipe
// (FIFO) passed to --task-file on start, create, or resume is refused before
// opening instead of blocking indefinitely.
func TestApplyTaskFile_RejectsFIFOWithoutBlocking(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "task.fifo")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

	_, err := applyTaskFile("", fifoPath, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--task-file")
	assert.Contains(t, err.Error(), "not a regular file")

	resetHubStartGlobals(t)
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"start", func() error { return RunAgent(startCmd, []string{"agent-x"}, false) }},
		{"create", func() error { return createCmd.RunE(createCmd, []string{"agent-x"}) }},
		{"resume", func() error { return RunAgent(resumeCmd, []string{"agent-x"}, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskFilePath, inlineConfigPath = fifoPath, ""
			err := tc.run()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not a regular file")
			var ue *usageError
			assert.True(t, errors.As(err, &ue), "want usageError, got %T: %v", err, err)
		})
	}
}
