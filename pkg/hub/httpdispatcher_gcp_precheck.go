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

package hub

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// gcpIdentityPrecheck runs the hub's GCP identity checks before a
// dispatch (create, create with gather, finalize env, provision, start and
// restart), before any token, run or broker call:
//
//   - the Cloud Run checks (cloudRunIdentityPrecheck), only while the
//     hub.cloudrun_native_identity experiment is on;
//   - the Kubernetes mapping check (kubernetesIdentityPrecheck);
//   - the native decision (markCloudRunNative), recorded on the agent and
//     returned on the context the request builders read.
//
// It returns the first refusal or failure, with the ctx it was given.
func (d *HTTPAgentDispatcher) gcpIdentityPrecheck(ctx context.Context, agent *store.Agent) (context.Context, error) {
	if err := d.cloudRunIdentityPrecheck(ctx, agent); err != nil {
		return ctx, err
	}
	if err := d.kubernetesIdentityPrecheck(ctx, agent); err != nil {
		return ctx, err
	}
	return d.markCloudRunNative(ctx, agent)
}

// kubernetesIdentityPrecheck delegates to the package-level Kubernetes
// identity precheck with this dispatcher's store, logger, and KSA-creation
// eligibility check.
func (d *HTTPAgentDispatcher) kubernetesIdentityPrecheck(ctx context.Context, agent *store.Agent) error {
	return kubernetesIdentityPrecheck(ctx, d.store, d.log, agent, func() bool {
		return d.shouldCreateKSA(ctx, agent, d.dispatchExperiments())
	})
}

// cloudRunIdentityPrecheck delegates to the package-level Cloud Run identity
// precheck with this dispatcher's store, logger, and active dispatch
// experiments.
func (d *HTTPAgentDispatcher) cloudRunIdentityPrecheck(ctx context.Context, agent *store.Agent) error {
	return cloudRunIdentityPrecheck(ctx, d.store, d.log, agent, d.dispatchExperiments())
}
