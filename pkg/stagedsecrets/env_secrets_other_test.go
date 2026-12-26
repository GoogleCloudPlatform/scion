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

package stagedsecrets

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEnvSecretsOther_FailClosed(t *testing.T) {
	dir := t.TempDir()

	if verifyHostEnvSecretsDirForRemoval(dir, false) {
		t.Fatal("verifyHostEnvSecretsDirForRemoval(false) = true, want false on non-unix")
	}
	if verifyHostEnvSecretsDirForRemoval(dir, true) {
		t.Fatal("verifyHostEnvSecretsDirForRemoval(true) = true, want false on non-unix")
	}

	// RemoveHostEnvSecretsDir must fail closed and leave an otherwise matching directory intact.
	outer := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("TMPDIR", outer)
	t.Setenv("TEMP", outer)
	t.Setenv("TMP", outer)
	candidate := filepath.Join(outer, HostEnvSecretsDirPrefix+"keep")
	if err := os.Mkdir(candidate, 0o700); err != nil {
		t.Fatal(err)
	}
	RemoveHostEnvSecretsDir(candidate)
	if _, err := os.Stat(candidate); err != nil {
		t.Fatalf("RemoveHostEnvSecretsDir removed directory on non-unix: %v", err)
	}

	// writeEnvSecretsFileBytes and WriteEnvSecretsFile must fail closed with errors.ErrUnsupported
	// and create no file.
	if err := writeEnvSecretsFileBytes(dir, []byte(`{"env":{"API_KEY":"x"}}`)); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("writeEnvSecretsFileBytes = %v, want errors.ErrUnsupported", err)
	}
	if err := WriteEnvSecretsFile(dir, map[string]string{"API_KEY": "x"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("WriteEnvSecretsFile = %v, want errors.ErrUnsupported", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !os.IsNotExist(err) {
		t.Fatalf("WriteEnvSecretsFile created %s on non-unix: %v", EnvSecretsFile, err)
	}

	// StageHostEnvSecretsDir must fail closed with errors.ErrUnsupported and leave no staging dir behind.
	stagedDir, err := StageHostEnvSecretsDir(map[string]string{"API_KEY": "x"})
	if !errors.Is(err, errors.ErrUnsupported) || stagedDir != "" {
		t.Fatalf("StageHostEnvSecretsDir = (%q, %v), want (\"\", errors.ErrUnsupported)", stagedDir, err)
	}
	entries, err := os.ReadDir(outer)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(candidate) {
		t.Fatalf("unexpected entries left in temp root after StageHostEnvSecretsDir refusal: %v", entries)
	}
}
