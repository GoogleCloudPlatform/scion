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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validProjectGitRemoteEnvelopeFixture(t *testing.T) EnvelopeV1 {
	t.Helper()
	installID := int64(42)
	event, err := BuildProjectGitRemoteUpdateEvent(context.Background(), ProjectGitRemoteUpdateInput{
		ProjectID:             "proj-1",
		Principal:             IdentityRef{Kind: IdentityUser, ID: "user-1"},
		OldRemote:             "github.com/acme/old",
		NewRemote:             "gitlab.com/acme/new",
		ChangeKind:            "provider_changed",
		GitHubUnbound:         true,
		GitHubInstallationID:  &installID,
		ReconciledAgentsCount: 3,
	})
	require.NoError(t, err)
	return event
}

func TestBuildProjectGitRemoteUpdateEvent(t *testing.T) {
	t.Parallel()

	event := validProjectGitRemoteEnvelopeFixture(t)
	assert.Equal(t, ProjectFamily, event.Family)
	assert.Equal(t, ProjectActionGitRemoteUpdate, event.Action)
	assert.Equal(t, PhaseCommit, event.Phase)
	assert.Equal(t, OutcomeSucceeded, event.Outcome)
	require.NotNil(t, event.Resource)
	assert.Equal(t, ProjectResourceKind, event.Resource.Kind)
	assert.Equal(t, "proj-1", event.Resource.ID)
	assert.Equal(t, "proj-1", event.Resource.ProjectID)

	rendered, err := Render(event)
	require.NoError(t, err)
	assert.Contains(t, string(rendered), `"old_remote":"github.com/acme/old"`)
	assert.Contains(t, string(rendered), `"new_remote":"gitlab.com/acme/new"`)
	assert.Contains(t, string(rendered), `"change_kind":"provider_changed"`)
	assert.Contains(t, string(rendered), `"github_unbound":"true"`)
	assert.Contains(t, string(rendered), `"reconciled_agents":3`)
}
