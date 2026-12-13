// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package auditevent

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ProjectFamily is the audit family for project-level control-plane mutations.
const ProjectFamily = "project"

// ProjectActionGitRemoteUpdate is the declared action for updating a project's git remote.
const ProjectActionGitRemoteUpdate = "git_remote_update"

// ProjectResourceKind is the resource kind for project-scoped audit events.
const ProjectResourceKind = "project"

// ProjectGitRemotePayload is the typed v1 payload for project.git_remote_update.
type ProjectGitRemotePayload struct {
	OldRemote             string
	NewRemote             string
	ChangeKind            string
	GitHubUnbound         bool
	GitHubInstallationID  *int64
	ReconciledAgentsCount int64
}

func (p ProjectGitRemotePayload) auditPayloadLeaves() map[string]any {
	unbound := "false"
	if p.GitHubUnbound {
		unbound = "true"
	}
	leaves := map[string]any{
		"old_remote":        p.OldRemote,
		"new_remote":        p.NewRemote,
		"change_kind":       p.ChangeKind,
		"github_unbound":    unbound,
		"reconciled_agents": p.ReconciledAgentsCount,
	}
	if p.GitHubInstallationID != nil {
		leaves["github_installation_id"] = *p.GitHubInstallationID
	}
	return leaves
}

// ProjectGitRemoteUpdateInput carries the structured fields for one
// project.git_remote_update audit event.
type ProjectGitRemoteUpdateInput struct {
	ProjectID             string
	Principal             IdentityRef
	OldRemote             string
	NewRemote             string
	ChangeKind            string
	GitHubUnbound         bool
	GitHubInstallationID  *int64
	ReconciledAgentsCount int64
	Request               *RequestRef
}

// BuildProjectGitRemoteUpdateEvent builds and validates one project.git_remote_update
// audit envelope. If ctx does not carry an operation context, a fresh correlation ID
// is generated from Request.ID (when non-empty) or a new UUID.
func BuildProjectGitRemoteUpdateEvent(ctx context.Context, input ProjectGitRemoteUpdateInput) (EnvelopeV1, error) {
	operation, ok := OperationFromContext(ctx)
	if !ok {
		corrID := ""
		if input.Request != nil && input.Request.ID != "" {
			corrID = input.Request.ID
		} else {
			corrID = uuid.NewString()
		}
		var err error
		operation, err = NewOperationContext(corrID)
		if err != nil {
			return EnvelopeV1{}, err
		}
	}

	principal := input.Principal
	resource := ResourceRef{
		Kind:      ProjectResourceKind,
		ID:        input.ProjectID,
		Scope:     ResourceScopeProject,
		ProjectID: input.ProjectID,
	}

	var installIDCopy *int64
	if input.GitHubInstallationID != nil {
		v := *input.GitHubInstallationID
		installIDCopy = &v
	}

	event := EnvelopeV1{
		SchemaVersion: SchemaVersion,
		EventID:       uuid.NewString(),
		OccurredAt:    time.Now().UTC(),
		Family:        ProjectFamily,
		Action:        ProjectActionGitRemoteUpdate,
		Phase:         PhaseCommit,
		Outcome:       OutcomeSucceeded,
		Severity:      SeverityInfo,
		CorrelationID: operation.CorrelationID,
		Request:       input.Request,
		Principal:     &principal,
		Resource:      &resource,
		Payload: ProjectGitRemotePayload{
			OldRemote:             input.OldRemote,
			NewRemote:             input.NewRemote,
			ChangeKind:            input.ChangeKind,
			GitHubUnbound:         input.GitHubUnbound,
			GitHubInstallationID:  installIDCopy,
			ReconciledAgentsCount: input.ReconciledAgentsCount,
		},
	}
	if err := Validate(event); err != nil {
		return EnvelopeV1{}, err
	}
	return event, nil
}
