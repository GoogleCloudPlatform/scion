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
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyScionBinary(t *testing.T) {
	t.Run("version matches", func(t *testing.T) {
		// Create a script that outputs the expected JSON.
		tmpDir := t.TempDir()
		scriptPath := filepath.Join(tmpDir, "scion")
		script := "#!/bin/sh\necho '{\"version\":\"v1.2.0\",\"commit\":\"abc123\",\"buildTime\":\"2026-01-01\",\"short\":\"v1.2.0\"}'\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}

		var logBuf bytes.Buffer
		err := VerifyScionBinary(context.Background(), scriptPath, "v1.2.0", &logBuf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("version mismatch", func(t *testing.T) {
		tmpDir := t.TempDir()
		scriptPath := filepath.Join(tmpDir, "scion")
		script := `#!/bin/sh
echo '{"version":"v1.0.0","commit":"abc123","buildTime":"2026-01-01","short":"v1.0.0"}'
`
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}

		var logBuf bytes.Buffer
		err := VerifyScionBinary(context.Background(), scriptPath, "v1.2.0", &logBuf)
		if err == nil {
			t.Fatal("expected error for version mismatch")
		}
		if !bytes.Contains([]byte(err.Error()), []byte("version mismatch")) {
			t.Errorf("error = %q, want to contain 'version mismatch'", err)
		}
	})

	t.Run("binary fails to execute", func(t *testing.T) {
		tmpDir := t.TempDir()
		scriptPath := filepath.Join(tmpDir, "scion")
		if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 1"), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}

		var logBuf bytes.Buffer
		err := VerifyScionBinary(context.Background(), scriptPath, "v1.2.0", &logBuf)
		if err == nil {
			t.Fatal("expected error when binary fails to execute")
		}
	})

	t.Run("invalid JSON output", func(t *testing.T) {
		tmpDir := t.TempDir()
		scriptPath := filepath.Join(tmpDir, "scion")
		if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho 'not json'"), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}

		var logBuf bytes.Buffer
		err := VerifyScionBinary(context.Background(), scriptPath, "v1.2.0", &logBuf)
		if err == nil {
			t.Fatal("expected error for invalid JSON output")
		}
	})
}
