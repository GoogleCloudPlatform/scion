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

package commands

import (
	"errors"
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
)

// takeStagedEnvSecrets reads and immediately unlinks the environment-type
// secrets file staged by local container runtimes (Docker, Podman, Apple
// Container) in dir (the path from stagedsecrets.EnvSecretsDirEnv). Reserved
// and invalid names are dropped via stagedsecrets.ExportableResolvedAuthEnv so
// a staged entry can never set an init-owned or runtime-owned variable. When
// dir is set but the staging file is absent (e.g. a manual container restart
// after first-boot unlink), a clear warning is logged and nil is returned.
// Only counts and conditions are logged, never a secret name or value.
func takeStagedEnvSecrets(dir string) (map[string]string, error) {
	if dir == "" {
		return nil, nil
	}
	env, err := stagedsecrets.TakeEnvSecrets(dir)
	if errors.Is(err, os.ErrNotExist) {
		log.Warn("Staged environment secrets file is absent (already consumed on an earlier start or not mounted); continuing without staged environment secrets")
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(env) == 0 {
		return nil, nil
	}
	kept, dropped := stagedsecrets.ExportableResolvedAuthEnv(env)
	if dropped > 0 {
		log.Error("Dropped %d staged environment secret(s) with a reserved or invalid name", dropped)
	}
	if len(kept) == 0 {
		return nil, nil
	}
	log.Info("Staged environment secrets for the harness: %d entr(ies)", len(kept))
	return kept, nil
}
