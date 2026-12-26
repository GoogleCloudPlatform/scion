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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func fixedEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestFixedConsoleForInstance(t *testing.T) {
	dir, err := os.MkdirTemp("", "fcc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, os.Chmod(dir, 0o700))
	pwFile := filepath.Join(dir, "pw")
	require.NoError(t, os.WriteFile(pwFile, []byte("viewonly\n"), 0o600))

	base := map[string]string{
		envFixedInstance:     "win",
		envFixedConsoleID:    "win-trial",
		envFixedProjectID:    "proj-1",
		envFixedAddr:         "127.0.0.1:5900",
		envFixedPasswordFile: pwFile,
		envFixedStateDir:     filepath.Join(dir, "state"),
	}

	// Not designated for this instance: ordinary Linux path, nothing configured.
	fc, configured, err := fixedConsoleForInstance("other", fixedEnv(base))
	require.NoError(t, err)
	require.False(t, configured)
	require.Nil(t, fc)

	fc, configured, err = fixedConsoleForInstance("win", fixedEnv(base))
	require.NoError(t, err)
	require.True(t, configured)
	require.Equal(t, "proj-1", fc.ProjectID())

	// Invalid configuration stays "configured" so the instance fails closed,
	// and the credential is never echoed.
	bad := map[string]string{}
	for k, v := range base {
		bad[k] = v
	}
	bad[envFixedAddr] = "10.0.0.5:5900"
	delete(bad, envFixedPasswordFile)
	bad[envFixedPassword] = "s3cretpw"
	_, configured, err = fixedConsoleForInstance("win", fixedEnv(bad))
	require.True(t, configured)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "s3cretpw")

	both := map[string]string{envFixedInstance: "win", envFixedAddr: "127.0.0.1:1", envFixedSocket: "/tmp/x"}
	_, configured, err = fixedConsoleForInstance("win", fixedEnv(both))
	require.True(t, configured)
	require.Error(t, err)
}
