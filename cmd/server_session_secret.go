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

package cmd

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/filelock"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// Workstation persisted web session secret (ptone/scion#12848).
//
// Stored in a private file inside the global Scion directory alongside
// dev-token, used solely for web session cookie signing/encryption in
// workstation mode when no explicit session secret or keyring is configured.
// It is deliberately NOT wired into resolveSessionSecret / SharedSigningSecret /
// serverValueCipher so existing workstation hubs, their SQLite-persisted JWT
// signing keys, and the startup encryption audit are unaffected.
const (
	workstationSessionSecretFileName = "session-secret"
	workstationSessionSecretLockName = ".session-secret.lock"
	workstationSessionSecretBytes    = 32
	workstationSessionSecretMaxBytes = 4096
	workstationSessionSecretLockWait = 5 * time.Second
)

// ensureWorkstationSessionSecret loads the persisted workstation web session
// secret from <globalDir>/session-secret, generating and atomically writing it
// with private permissions on first start. Concurrent starts serialize on
// <globalDir>/.session-secret.lock so the first writer wins without overwrite
// races. Unreadable, non-private, symlinked, or corrupt files fail closed
// without overwriting or echoing file contents.
func ensureWorkstationSessionSecret(globalDir string) (string, error) {
	if globalDir == "" {
		return "", errors.New("workstation session secret requires a non-empty global directory")
	}

	secretPath := filepath.Join(globalDir, workstationSessionSecretFileName)
	tree, err := privatefs.OpenTree(globalDir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return "", fmt.Errorf("opening global directory for workstation session secret: %w", err)
	}
	defer func() { _ = tree.Close() }()

	if data, err := tree.ReadPrivate(workstationSessionSecretFileName, workstationSessionSecretMaxBytes); err == nil {
		return parseWorkstationSessionSecret(data, secretPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("reading workstation session secret %s: %w", secretPath, err)
	}

	lockPath := filepath.Join(globalDir, workstationSessionSecretLockName)
	lock, err := filelock.Acquire(lockPath, 0o600, workstationSessionSecretLockWait)
	if err != nil {
		return "", fmt.Errorf("acquiring workstation session secret lock %s: %w", lockPath, err)
	}
	defer lock.Unlock()

	if data, err := tree.ReadPrivate(workstationSessionSecretFileName, workstationSessionSecretMaxBytes); err == nil {
		return parseWorkstationSessionSecret(data, secretPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("reading workstation session secret %s: %w", secretPath, err)
	}

	raw := make([]byte, workstationSessionSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generating workstation session secret: %w", err)
	}
	secret := hex.EncodeToString(raw)

	if err := tree.WriteFile(workstationSessionSecretFileName, []byte(secret+"\n"), privatefs.Private); err != nil {
		return "", fmt.Errorf("writing workstation session secret %s: %w", secretPath, err)
	}
	return secret, nil
}

// parseWorkstationSessionSecret validates the persisted secret format without
// ever including file contents in returned errors.
func parseWorkstationSessionSecret(data []byte, path string) (string, error) {
	if len(data) >= workstationSessionSecretMaxBytes {
		return "", fmt.Errorf("workstation session secret %s exceeds maximum size; remove it and restart to regenerate", path)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return "", fmt.Errorf("workstation session secret %s is empty; remove it and restart to regenerate", path)
	}
	decoded, err := hex.DecodeString(trimmed)
	if err != nil || len(decoded) < workstationSessionSecretBytes {
		return "", fmt.Errorf("workstation session secret %s is corrupt or invalid; remove it and restart to regenerate", path)
	}
	return trimmed, nil
}
