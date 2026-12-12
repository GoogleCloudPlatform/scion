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

package runtimebroker

import (
	"context"
	"fmt"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// dockerSandboxExperimentRefusal refuses, with 412 experiment_disabled, a
// dispatch that resolved to the docker-sandbox runtime unless the hub sent
// the broker.docker_sandbox_runtime experiment with it: start and restart
// attach the hub defaults to ctx, create carries them in its request config.
// runtimeType is the dispatch's resolved runtime type and rt the runtime it
// resolved to; either naming docker-sandbox applies the gate.
func dockerSandboxExperimentRefusal(ctx context.Context, in startContextInputs, runtimeType string, rt scionrt.Runtime) *startContextError {
	if runtimeType != dockerSandboxRuntimeName && (rt == nil || rt.Name() != dockerSandboxRuntimeName) {
		return nil
	}
	if api.HubAgentDefaultsFromContext(ctx).ExperimentEnabled(experiments.DockerSandboxRuntime) ||
		(in.Config != nil && in.Config.HubAgentDefaults.ExperimentEnabled(experiments.DockerSandboxRuntime)) {
		return nil
	}
	return &startContextError{
		Status:  http.StatusPreconditionFailed,
		Code:    "experiment_disabled",
		Message: fmt.Sprintf("agent %q runs on the docker-sandbox runtime, but the hub did not enable experiment %s for this dispatch; it cannot start until the experiment is on", in.Name, experiments.DockerSandboxRuntime),
		Details: map[string]interface{}{"experiment": experiments.DockerSandboxRuntime},
	}
}
