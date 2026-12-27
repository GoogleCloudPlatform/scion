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
	"fmt"
)

// verifyHostEnvSecretsDirForRemoval fails closed on non-Unix platforms: safe
// removal requires O_DIRECTORY|O_NOFOLLOW and POSIX mode/ownership checks; see
// env_secrets_unix.go.
func verifyHostEnvSecretsDirForRemoval(clean string, requireTmpfs bool) bool {
	return false
}

// writeEnvSecretsFileBytes always fails with errors.ErrUnsupported: staging
// environment secrets requires O_DIRECTORY|O_NOFOLLOW and O_CREAT|O_EXCL via
// dirfd; see env_secrets_unix.go.
func writeEnvSecretsFileBytes(dir string, data []byte) error {
	return fmt.Errorf("write staged environment secrets in %s: %w on this platform", dir, errors.ErrUnsupported)
}
