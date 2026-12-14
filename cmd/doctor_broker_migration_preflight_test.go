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

//go:build !no_sqlite

package cmd

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubsetting"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrokerMigrationReadinessPreflight_CleanAndLegacy(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)

	// Clean Hub with only a flat Runtime Broker and pinned agent -> 0 findings.
	flatBrokerID := uuid.New()
	flatTargetID := "rt-flat-1"
	_, err := client.RuntimeBroker.Create().
		SetID(flatBrokerID).
		SetName("flat-broker").
		SetSlug("flat-broker").
		SetStatus(store.BrokerStatusOnline).
		SetRuntimeTargetID(flatTargetID).
		SetRuntimeTargetType("docker").
		Save(ctx)
	require.NoError(t, err)

	projID := uuid.New()
	_, err = client.Project.Create().
		SetID(projID).
		SetName("clean-proj").
		SetSlug("clean-proj").
		Save(ctx)
	require.NoError(t, err)

	_, err = client.Agent.Create().
		SetID(uuid.New()).
		SetName("pinned-agent").
		SetSlug("pinned-agent").
		SetProjectID(projID).
		SetRuntimeBrokerID(flatBrokerID.String()).
		SetPinnedRuntimeTargetID(flatTargetID).
		SetPinnedRuntimeTargetType("docker").
		SetPhase("running").
		Save(ctx)
	require.NoError(t, err)

	findings, err := runBrokerMigrationReadinessPreflight(ctx, client)
	require.NoError(t, err)
	assert.Empty(t, findings, "migrated Hub should produce no warnings")

	// Add legacy brokers (1 online, 1 offline), unpinned active agent,
	// legacy project annotations, and legacy hub_settings sections.
	legacyOnlineID := uuid.New()
	_, err = client.RuntimeBroker.Create().
		SetID(legacyOnlineID).
		SetName("legacy-on").
		SetSlug("legacy-on").
		SetStatus(store.BrokerStatusOnline).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RuntimeBroker.Create().
		SetID(uuid.New()).
		SetName("legacy-off").
		SetSlug("legacy-off").
		SetStatus(store.BrokerStatusOffline).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.Agent.Create().
		SetID(uuid.New()).
		SetName("active-legacy-agent").
		SetSlug("active-legacy-agent").
		SetProjectID(projID).
		SetRuntimeBrokerID(legacyOnlineID.String()).
		SetPhase("running").
		Save(ctx)
	require.NoError(t, err)

	_, err = client.Agent.Create().
		SetID(uuid.New()).
		SetName("stopped-legacy-agent").
		SetSlug("stopped-legacy-agent").
		SetProjectID(projID).
		SetRuntimeBrokerID(legacyOnlineID.String()).
		SetPhase("stopped").
		Save(ctx)
	require.NoError(t, err)

	_, err = client.Project.Create().
		SetID(uuid.New()).
		SetName("legacy-proj").
		SetSlug("legacy-proj").
		SetAnnotations(map[string]string{
			store.AnnotationProjectActiveProfile:                   "docker",
			store.AnnotationProjectDefaultGCPIdentitySAIDByProfile: `{"docker":"sa-1"}`,
		}).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.HubSetting.Create().
		SetSection("profiles").
		SetValue(json.RawMessage(`{"docker":{"runtime":"docker"}}`)).
		SetOrigin(hubsetting.OriginManaged).
		Save(ctx)
	require.NoError(t, err)

	findings, err = runBrokerMigrationReadinessPreflight(ctx, client)
	require.NoError(t, err)
	require.Len(t, findings, 4)

	byCode := make(map[string]preflight.Finding, len(findings))
	for _, f := range findings {
		assert.Equal(t, preflight.SeverityWarn, f.Severity, "Phase 3 preflight findings must be warn")
		byCode[f.Code] = f
	}

	assert.Contains(t, byCode[brokerMigrationPreflightCheckName+".legacy_brokers"].Message, "2 legacy Runtime Broker(s) remain without runtime_target_id (1 online, 1 offline)")
	assert.Contains(t, byCode[brokerMigrationPreflightCheckName+".unpinned_legacy_agents"].Message, "1 unpinned active agent(s)")
	assert.Equal(t, []string{"active-legacy-agent"}, byCode[brokerMigrationPreflightCheckName+".unpinned_legacy_agents"].Subjects)
	assert.Contains(t, byCode[brokerMigrationPreflightCheckName+".legacy_project_annotations"].Message, "1 project(s) carry residual legacy profile annotations")
	assert.Equal(t, []string{"profiles"}, byCode[brokerMigrationPreflightCheckName+".legacy_hub_settings"].Subjects)
}

func TestBrokerMigrationReadinessPreflight_NeverBlocksOnErrorsOrCancellation(t *testing.T) {
	t.Run("closed ent client emits warn unavailable and zero blocking", func(t *testing.T) {
		client := enttest.NewClient(t)
		require.NoError(t, client.Close())

		reg := preflight.NewRegistry()
		reg.Register(brokerMigrationReadinessPreflightCheck(client))
		rep := reg.RunAll(context.Background(), preflight.Env{})

		assert.Zero(t, rep.Blocking)
		assert.Equal(t, 1, rep.Warnings)
		require.Len(t, rep.Findings, 1)
		assert.Equal(t, brokerMigrationPreflightCheckName+".unavailable", rep.Findings[0].Code)
		assert.Equal(t, preflight.SeverityWarn, rep.Findings[0].Severity)
	})

	t.Run("cancelled context emits warn unavailable and zero blocking", func(t *testing.T) {
		client := enttest.NewClient(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		findings, err := brokerMigrationReadinessPreflightCheck(client).Run(ctx, preflight.Env{})
		require.NoError(t, err)
		require.Len(t, findings, 1)
		assert.Equal(t, brokerMigrationPreflightCheckName+".unavailable", findings[0].Code)
		assert.Equal(t, preflight.SeverityWarn, findings[0].Severity)
	})
}
