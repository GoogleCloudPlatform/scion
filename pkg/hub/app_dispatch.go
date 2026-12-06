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
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var (
	errBrokerLacksAppSnapshots = errors.New("runtime broker does not support application snapshots")
	errAppApplyIncomplete      = errors.New("project application upgrade is incomplete")
)

type brokerLacksAppSnapshotsError struct {
	broker string
}

func (e *brokerLacksAppSnapshotsError) Error() string {
	if e.broker != "" {
		return fmt.Sprintf("runtime broker %q does not support Scion Application snapshots; upgrade the broker", e.broker)
	}
	return "runtime broker does not support Scion Application snapshots; upgrade the broker"
}

func (e *brokerLacksAppSnapshotsError) Unwrap() error { return errBrokerLacksAppSnapshots }

type appApplyIncompleteError struct {
	state string
}

func (e *appApplyIncompleteError) Error() string {
	return fmt.Sprintf("project application binding is in state %q; retry upgrade or rollback before starting agents", e.state)
}

func (e *appApplyIncompleteError) Unwrap() error { return errAppApplyIncomplete }

// writeAppDispatchError writes the typed HTTP error for application dispatch
// refusals (412 app_broker_unsupported or 409 app_apply_incomplete) and reports
// whether it handled err.
func writeAppDispatchError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, errBrokerLacksAppSnapshots) {
		writeError(w, http.StatusPreconditionFailed, ErrCodeAppBrokerUnsupported, err.Error(), nil)
		return true
	}
	if errors.Is(err, errAppApplyIncomplete) {
		writeError(w, http.StatusConflict, ErrCodeAppApplyIncomplete, err.Error(), nil)
		return true
	}
	return false
}

// checkAppBrokerCapability fails closed when a project has a bound Scion
// Application (while project.applications is enabled) and either:
//   - the binding's apply_state != ok (409 app_apply_incomplete), or
//   - the target broker does not advertise BrokerCapabilities.AppSnapshots (412 app_broker_unsupported).
func (d *HTTPAgentDispatcher) checkAppBrokerCapability(ctx context.Context, projectID string, broker *store.RuntimeBroker) error {
	if !d.applicationsEnabled() || projectID == "" {
		return nil
	}
	binding, err := d.store.GetProjectAppBinding(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("failed to load project app binding: %w", err)
	}
	if binding.ApplyState != store.AppApplyStateOK {
		return &appApplyIncompleteError{state: binding.ApplyState}
	}
	if broker != nil && (broker.Capabilities == nil || !broker.Capabilities.AppSnapshots) {
		name := broker.Name
		if name == "" {
			name = broker.ID
		}
		return &brokerLacksAppSnapshotsError{broker: name}
	}
	return nil
}

// resolveAppSnapshotForDispatch resolves the current project app binding at
// agent create/start/restart time, records AppliedConfig.AppDigest, and logs
// an upgrade notice if the agent's digest changed since its previous start
// (design §4.6). Returns nil when project.applications is off or the project
// has no binding.
func (d *HTTPAgentDispatcher) resolveAppSnapshotForDispatch(ctx context.Context, agent *store.Agent) (*api.AppSnapshotMount, error) {
	if !d.applicationsEnabled() || agent == nil || agent.ProjectID == "" {
		return nil, nil
	}
	binding, err := d.store.GetProjectAppBinding(ctx, agent.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to load project app binding: %w", err)
	}
	if binding.ApplyState != store.AppApplyStateOK {
		return nil, &appApplyIncompleteError{state: binding.ApplyState}
	}

	if agent.AppliedConfig == nil {
		agent.AppliedConfig = &store.AgentAppliedConfig{}
	}
	prevDigest := agent.AppliedConfig.AppDigest
	if prevDigest != binding.Digest {
		agent.AppliedConfig.AppDigest = binding.Digest
		if prevDigest != "" {
			slog.InfoContext(ctx, "app upgraded on agent start/restart",
				"agent_id", agent.ID,
				"project_id", agent.ProjectID,
				"app_name", binding.Name,
				"old_digest", prevDigest,
				"new_digest", binding.Digest,
			)
		}
		// Best-effort persist updated AppDigest on the agent row.
		if updateErr := d.store.UpdateAgent(ctx, agent); updateErr != nil {
			slog.WarnContext(ctx, "failed to persist updated AppliedConfig.AppDigest",
				"agent_id", agent.ID, "digest", binding.Digest, "error", updateErr)
		}
	}

	return &api.AppSnapshotMount{
		Name:       binding.Name,
		Version:    binding.Version,
		Commit:     binding.Commit,
		MountName:  binding.MountName,
		Digest:     binding.Digest,
		PathOnPATH: binding.PathOnPATH,
	}, nil
}
