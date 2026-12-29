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

package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	hubpacks "github.com/GoogleCloudPlatform/scion/pkg/hub/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestArtifactBuildPacks_IsolationConcurrentAndCascade_Postgres verifies
// dual-scope same-ID isolation, concurrent install serialization (Hub NULL
// project_id + project-private FOR UPDATE row lock), and both hard-delete
// cascade paths (ProjectDeletionService.Delete and purgeFixtureProject) against
// a real PostgreSQL database (registered in HUB_INTEGRATION_POSTGRES_TESTS).
func TestArtifactBuildPacks_IsolationConcurrentAndCascade_Postgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires -tags integration and SCION_TEST_POSTGRES_URL")
	}

	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	srv, st := testServerWithStore(t, cs)
	enableArtifactBuildPacksForTest(t, srv)

	hubAdmin := &store.User{ID: uuid.NewString(), Email: "pg-ha@example.com", DisplayName: "PG HA", Role: store.UserRoleAdmin, Status: "active"}
	ownerA := &store.User{ID: uuid.NewString(), Email: "pg-oa@example.com", DisplayName: "PG OA", Role: store.UserRoleMember, Status: "active"}
	ownerB := &store.User{ID: uuid.NewString(), Email: "pg-ob@example.com", DisplayName: "PG OB", Role: store.UserRoleMember, Status: "active"}
	for _, u := range []*store.User{hubAdmin, ownerA, ownerB} {
		require.NoError(t, st.CreateUser(ctx, u))
	}
	bindHubAdminRole(t, st, hubAdmin.ID)

	projA := &store.Project{ID: uuid.NewString(), Name: "PG-Alpha", Slug: "pga-" + uuid.NewString()[:8], OwnerID: ownerA.ID}
	projB := &store.Project{ID: uuid.NewString(), Name: "PG-Beta", Slug: "pgb-" + uuid.NewString()[:8], OwnerID: ownerB.ID}
	fixtureRootID := uuid.NewString()
	projFixture := &store.Project{
		ID:      uuid.NewString(),
		Name:    "PG-Fixture",
		Slug:    "pgf-" + uuid.NewString()[:8],
		OwnerID: fixtureRootID,
		Fixture: store.FixtureProvenance{RootID: fixtureRootID, IssuerID: hubAdmin.ID},
	}
	for _, p := range []*store.Project{projA, projB, projFixture} {
		require.NoError(t, st.CreateProject(ctx, p))
	}

	ownerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	for _, b := range []struct {
		uid string
		pid string
	}{
		{ownerA.ID, projA.ID},
		{ownerB.ID, projB.ID},
		{hubAdmin.ID, projA.ID},
	} {
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID: uuid.NewString(), PrincipalType: "user", PrincipalID: b.uid,
			RoleDefinitionID: ownerRole.ID, ScopeType: store.RoleScopeProject, ScopeID: b.pid,
		})
		require.NoError(t, err)
	}

	hubArch, hubParsed := buildTestReviewPackArchive(t, "review-report", "1.0.0", "PG Hub Report", "PG-HUB")
	projAArch, projAParsed := buildTestReviewPackArchive(t, "review-report", "1.0.0", "PG Alpha Report", "PG-ALPHA")
	projFixArch, projFixParsed := buildTestReviewPackArchive(t, "review-report", "1.0.0", "PG Fixture Report", "PG-FIX")

	// 1. Concurrent install race on Hub-wide catalog (NULL project_id uniqueness on Postgres).
	const workers = 6
	var hub201, hub200, hubOther atomic.Int32
	startHub := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startHub
			rec := doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", hubArch, map[string]string{
				hubpacks.HeaderPackDigest:      hubParsed.Digest,
				hubpacks.HeaderPackAcknowledge: "install",
			}, withInteractiveSession(hubAdmin))
			switch rec.Code {
			case http.StatusCreated:
				hub201.Add(1)
			case http.StatusOK:
				hub200.Add(1)
			default:
				hubOther.Add(1)
			}
		}()
	}
	close(startHub)
	wg.Wait()
	require.Equal(t, int32(1), hub201.Load(), "expected exactly one 201 Created on concurrent Hub install")
	require.Equal(t, int32(workers-1), hub200.Load(), "expected remaining concurrent Hub installs to be 200 idempotent")
	require.Equal(t, int32(0), hubOther.Load())

	// 2. Concurrent install race on Project Alpha (FOR UPDATE live project lock + same-ID isolation).
	var p201, p200, pOther atomic.Int32
	startProj := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startProj
			rec := doRawPackRequest(srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/admin/artifact-build-packs/install", projAArch, map[string]string{
				hubpacks.HeaderPackDigest:      projAParsed.Digest,
				hubpacks.HeaderPackAcknowledge: "install",
			}, withInteractiveSession(ownerA))
			switch rec.Code {
			case http.StatusCreated:
				p201.Add(1)
			case http.StatusOK:
				p200.Add(1)
			default:
				pOther.Add(1)
			}
		}()
	}
	close(startProj)
	wg.Wait()
	require.Equal(t, int32(1), p201.Load(), "expected exactly one 201 Created on concurrent project install")
	require.Equal(t, int32(workers-1), p200.Load())
	require.Equal(t, int32(0), pOther.Load())

	// Verify same-ID isolation: Alpha sees Hub + Alpha; Beta sees only Hub.
	recBeta := doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projB.ID+"/artifact-build-packs", nil, nil, withInteractiveSession(ownerB))
	require.Equal(t, http.StatusOK, recBeta.Code)
	var betaList hubpacks.ConsumerListResponse
	require.NoError(t, json.Unmarshal(recBeta.Body.Bytes(), &betaList))
	require.Len(t, betaList.Packs, 1)
	require.Equal(t, "hub", betaList.Packs[0].Scope)
	require.Equal(t, hubParsed.Digest, betaList.Packs[0].Digest)

	// Install same-ID pack in Fixture project directly via store.
	packStore, ok := st.(store.ArtifactBuildPackStore)
	require.True(t, ok)
	projAScope, err := store.ArtifactBuildPackScopeKey(projA.ID)
	require.NoError(t, err)
	projFixScope, err := store.ArtifactBuildPackScopeKey(projFixture.ID)
	require.NoError(t, err)
	_, _, err = packStore.InstallArtifactBuildPack(ctx, &store.ArtifactBuildPackVersion{
		ScopeKey: projFixScope, ProjectID: projFixture.ID, PackID: "review-report", Version: "1.0.0",
		Title: projFixParsed.Manifest.Title, Kind: string(projFixParsed.Manifest.Kind), Entry: projFixParsed.Manifest.Entry,
		Digest: projFixParsed.Digest, CanonicalDescriptor: string(projFixParsed.CanonicalManifest), ArchiveBytes: projFixArch,
	})
	require.NoError(t, err)

	// 3. Cascade via ProjectDeletionService.Delete on Postgres.
	delSvc := NewProjectDeletionService(st, srv.authzService, slog.Default())
	delCtx := withInteractiveSession(hubAdmin)(ctx)
	delActor := NewAuthenticatedUser(hubAdmin.ID, hubAdmin.Email, hubAdmin.DisplayName, hubAdmin.Role, string(ClientTypeWeb))
	res, dec := delSvc.Delete(delCtx, ProjectDeleteRequest{
		ProjectID: projA.ID,
		Actor:     delActor,
		Force:     true,
	})
	require.Nil(t, dec, "unexpected deletion denial: %+v", dec)
	require.NotNil(t, res)

	_, err = packStore.GetArtifactBuildPackMeta(ctx, projAScope, "review-report", "1.0.0")
	require.ErrorIs(t, err, store.ErrNotFound, "Postgres ProjectDeletionService.Delete must cascade project-private packs")

	// 4. Cascade via purgeFixtureProject on Postgres.
	outcome, err := delSvc.purgeFixtureProject(ctx, projFixture.ID, fixturePurgeBasis{
		RootID:   fixtureRootID,
		IssuerID: hubAdmin.ID,
		Basis:    "test_identity_purge",
		RunID:    uuid.NewString(),
		Trigger:  "test_identity_purge",
	})
	require.NoError(t, err)
	require.True(t, outcome.Deleted)

	_, err = packStore.GetArtifactBuildPackMeta(ctx, projFixScope, "review-report", "1.0.0")
	require.ErrorIs(t, err, store.ErrNotFound, "Postgres purgeFixtureProject must cascade project-private packs")

	// 5. Same-ID Hub-wide pack MUST survive both Postgres deletions with intact archive bytes!
	hubStill, err := packStore.GetArtifactBuildPackDownload(ctx, store.ArtifactBuildPackScopeHub, "review-report", "1.0.0", true)
	require.NoError(t, err)
	require.Equal(t, hubParsed.Digest, hubStill.Digest)
	require.Equal(t, hubArch, hubStill.ArchiveBytes)
}
