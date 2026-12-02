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

package maintenance

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// versionScript writes an executable that prints the given version JSON.
func versionScript(t *testing.T, json string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "scion")
	script := "#!/bin/sh\ncat <<'EOF'\n" + json + "\nEOF\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestVerifyGitBuild(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, json, wantErr string
	}{
		{"commit matches", `{"version":"","commit":"` + testCommit + `"}`, ""},
		{"ldflags missing", `{"version":"","commit":""}`, "commit mismatch"},
		{"other commit", `{"version":"","commit":"ffffffffffffffffffffffffffffffffffffffff"}`, "commit mismatch"},
		{"release version set", `{"version":"v0.3.0","commit":"` + testCommit + `"}`, "must not carry a release version"},
		{"not json", `scion dev`, "failed to parse"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			err := VerifyGitBuild(ctx, versionScript(t, tc.json), testCommit, &log)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("VerifyGitBuild: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("VerifyGitBuild = %v, want %q", err, tc.wantErr)
			}
		})
	}

	t.Run("canceled during version check", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "verify-started")
		bin := filepath.Join(t.TempDir(), "scion")
		script := "#!/bin/sh\n: > '" + marker + "'\nexec sleep 30\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		verifyCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		defer close(done)
		go func() {
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					cancel()
					return
				}
				if time.Now().After(deadline) {
					cancel()
					return
				}
				select {
				case <-done:
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		}()

		var log bytes.Buffer
		err := VerifyGitBuild(verifyCtx, bin, testCommit, &log)
		if err == nil {
			t.Fatal("VerifyGitBuild = nil, want cancellation error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("VerifyGitBuild = %v, want error wrapping context.Canceled", err)
		}
		if !strings.Contains(err.Error(), "binary version check failed") {
			t.Fatalf("VerifyGitBuild = %v, want binary version check failed", err)
		}
	})
}
