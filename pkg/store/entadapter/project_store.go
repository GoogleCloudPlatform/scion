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

package entadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/brokerjointoken"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/brokersecret"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/brokersetting"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/brokertargetinventory"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectcontributor"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectsyncstate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/systemoneinstance"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// maxCASRetries bounds the optimistic-concurrency retry loop on runtime broker
// read-modify-write paths (heartbeat and full update). A handful of retries is
// ample: contention on a single broker row is low and each retry only re-reads
// the lock_version token.
const maxCASRetries = 5

// maxProjectListLimit caps the maximum number of projects returned per
// ListProjects call, preventing resource exhaustion from excessively large
// limit values. Mirrors maxAgentListLimit in the agent store.
const maxProjectListLimit = 1000

// ProjectStore implements store.ProjectStore, store.RuntimeBrokerStore,
// store.ProjectProviderStore and store.ProjectSyncStateStore using Ent ORM.
//
// These four interfaces form the project/broker domain (tables: projects,
// runtime_brokers, project_contributors, project_sync_state). They are grouped
// in one adapter because they are tightly coupled — projects reference brokers
// through contributors, and several computed fields on a project are derived
// from broker/contributor state.
type ProjectStore struct {
	client *ent.Client
	inTx   bool
}

// NewProjectStore creates a new Ent-backed ProjectStore.
func NewProjectStore(client *ent.Client) *ProjectStore {
	return &ProjectStore{client: client}
}

// =============================================================================
// JSON helpers
//
// Several columns are stored as raw JSON strings (matching the dual-write
// behavior of the legacy SQLite store) rather than typed Ent JSON fields, to
// keep the schema dialect-neutral and free of store/api type imports.
// =============================================================================

// marshalRawJSON marshals v to a JSON string. A nil pointer/slice/map marshals
// to "null", which unmarshalRawJSON treats as "leave the target untouched".
func marshalRawJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// unmarshalRawJSON unmarshals s into v, tolerating empty/"null" payloads.
func unmarshalRawJSON(s string, v any) {
	if s == "" || s == "null" {
		return
	}
	_ = json.Unmarshal([]byte(s), v)
}

// =============================================================================
// Project model mapping
// =============================================================================

// entProjectToStore converts an Ent Project entity to a store.Project model.
// Computed fields (AgentCount, ActiveBrokerCount, ProjectType, OwnerName) are
// not set here; callers that need them invoke populateProjectComputed.
func entProjectToStore(p *ent.Project) *store.Project {
	sp := &store.Project{
		ID:          p.ID.String(),
		Name:        p.Name,
		Slug:        p.Slug,
		Labels:      p.Labels,
		Annotations: p.Annotations,
		Created:     p.Created,
		Updated:     p.Updated,
		CreatedBy:   p.CreatedBy,
		OwnerID:     p.OwnerID,
		Fixture:     fixtureProvenanceFromColumns(p.FixtureRootID, p.FixtureIssuerID),
	}
	if p.GitRemote != nil {
		sp.GitRemote = *p.GitRemote
	}
	if p.DefaultRuntimeBrokerID != nil {
		sp.DefaultRuntimeBrokerID = *p.DefaultRuntimeBrokerID
	}
	if p.GithubInstallationID != nil {
		sp.GitHubInstallationID = p.GithubInstallationID
	}
	if p.SharedDirs != "" {
		var dirs []api.SharedDir
		unmarshalRawJSON(p.SharedDirs, &dirs)
		sp.SharedDirs = dirs
	}
	if p.GithubPermissions != "" {
		var perms store.GitHubTokenPermissions
		unmarshalRawJSON(p.GithubPermissions, &perms)
		if perms != (store.GitHubTokenPermissions{}) {
			sp.GitHubPermissions = &perms
		}
	}
	if p.GithubAppStatus != "" {
		sp.GitHubAppStatus = &store.GitHubAppProjectStatus{}
		unmarshalRawJSON(p.GithubAppStatus, sp.GitHubAppStatus)
	}
	if p.GithubExtraRepos != "" {
		var extraRepos []store.GitHubExtraRepo
		unmarshalRawJSON(p.GithubExtraRepos, &extraRepos)
		sp.GitHubExtraRepos = extraRepos
	}
	if p.GitIdentity != "" {
		sp.GitIdentity = &store.GitIdentityConfig{}
		unmarshalRawJSON(p.GitIdentity, sp.GitIdentity)
	}
	// Cross-project inbound policy
	sp.CrossProjectInbound = string(p.CrossProjectInbound)
	sp.CrossProjectInboundRevision = p.CrossProjectInboundRevision
	sp.SettingsRevision = p.SettingsRevision
	return sp
}

// CreateProject creates a new project record.
func (s *ProjectStore) CreateProject(ctx context.Context, p *store.Project) error {
	uid, err := parseUUID(p.ID)
	if err != nil {
		return err
	}

	fixtureRoot, fixtureIssuer, err := fixtureStampColumns(p.Fixture)
	if err != nil {
		return err
	}

	create := s.client.Project.Create().
		SetID(uid).
		SetNillableFixtureRootID(fixtureRoot).
		SetNillableFixtureIssuerID(fixtureIssuer).
		SetName(p.Name).
		SetSlug(p.Slug).
		SetCreatedBy(p.CreatedBy).
		SetOwnerID(p.OwnerID)

	if p.GitRemote != "" {
		create.SetGitRemote(p.GitRemote)
	}
	if p.DefaultRuntimeBrokerID != "" {
		create.SetDefaultRuntimeBrokerID(p.DefaultRuntimeBrokerID)
	}
	if p.Labels != nil {
		create.SetLabels(p.Labels)
	}
	if p.Annotations != nil {
		create.SetAnnotations(p.Annotations)
	}
	if len(p.SharedDirs) > 0 {
		create.SetSharedDirs(marshalRawJSON(p.SharedDirs))
	}
	if p.GitHubInstallationID != nil {
		create.SetGithubInstallationID(*p.GitHubInstallationID)
	}
	if p.GitHubPermissions != nil {
		create.SetGithubPermissions(marshalRawJSON(p.GitHubPermissions))
	}
	if p.GitHubAppStatus != nil {
		create.SetGithubAppStatus(marshalRawJSON(p.GitHubAppStatus))
	}
	if len(p.GitHubExtraRepos) > 0 {
		create.SetGithubExtraRepos(marshalRawJSON(p.GitHubExtraRepos))
	}
	if p.GitIdentity != nil {
		create.SetGitIdentity(marshalRawJSON(p.GitIdentity))
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}

	p.Created = created.Created
	p.Updated = created.Updated
	return nil
}

// GetProject retrieves a project by ID, including computed fields.
func (s *ProjectStore) GetProject(ctx context.Context, id string) (*store.Project, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}

	p, err := s.client.Project.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}

	sp := entProjectToStore(p)
	if err := s.populateProjectComputed(ctx, sp, uid); err != nil {
		return nil, err
	}
	return sp, nil
}

// LockProjectForMembership acquires a project-scoped serialization lock
// for membership mutations. On PostgreSQL this runs
//
//	SELECT id FROM projects WHERE id = $1 FOR UPDATE
//
// which takes a row-level write lock on the project row, serializing
// concurrent membership transactions for the same project under READ
// COMMITTED. On SQLite all writes are already database-serialized, so we
// issue a plain read instead (ForUpdate is a no-op in the SQLite driver).
func (s *ProjectStore) LockProjectForMembership(ctx context.Context, projectID string) error {
	uid, err := parseGetID(projectID)
	if err != nil {
		return err
	}

	q := s.client.Project.Query().Where(project.IDEQ(uid))

	// ForUpdate is only meaningful on PostgreSQL; the SQLite driver silently
	// ignores the clause and the database-level write lock provides the same
	// ordering guarantee.
	if s.client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}

	exists, err := q.Exist(ctx)
	if err != nil {
		return fmt.Errorf("lock project for membership: %w", mapError(err))
	}
	if !exists {
		return store.ErrNotFound
	}
	return nil
}

// LockProjectAgents locks every agent row of the project FOR UPDATE, in
// ascending agent-ID order, on PostgreSQL. On SQLite it is a plain read
// (writes are already database-serialized). See store.ProjectStore.
func (s *ProjectStore) LockProjectAgents(ctx context.Context, projectID string) error {
	uid, err := parseUUID(projectID)
	if err != nil {
		return err
	}
	_, err = lockProjectAgentIDs(ctx, s.client, uid)
	return err
}

// GetProjectForUpdate reads a project row under a FOR UPDATE row lock (on
// PostgreSQL; single-writer pool on SQLite).
func (s *ProjectStore) GetProjectForUpdate(ctx context.Context, id string) (*store.Project, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, err
	}
	row, err := lockProjectRow(ctx, s.client, uid)
	if err != nil {
		return nil, err
	}
	return entProjectToStore(row), nil
}

// lockProjectAgentIDs returns the IDs of the project's agents (soft-deleted
// ones included) in ascending ID order. On PostgreSQL the rows are locked
// FOR UPDATE, so the locks are taken in ID order: the order every agent
// hard-delete path (and the project delete) uses (DeleteAgent, DeleteProject,
// ProjectDeletionService via LockProjectAgents, PurgeDeletedAgents,
// finalize-hard), so they cannot deadlock (40P01) on overlapping agents.
// Shared by LockProjectAgents and CompositeStore.DeleteProject so both lock
// the same way.
func lockProjectAgentIDs(ctx context.Context, client *ent.Client, projectID uuid.UUID) ([]uuid.UUID, error) {
	q := client.Agent.Query().
		Where(agent.ProjectIDEQ(projectID)).
		Order(ent.Asc(agent.FieldID))
	if client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}
	return q.IDs(ctx)
}

// GetProjectBySlug retrieves a project by its exact (case-sensitive) slug.
func (s *ProjectStore) GetProjectBySlug(ctx context.Context, slug string) (*store.Project, error) {
	p, err := s.client.Project.Query().Where(project.SlugEQ(slug)).Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	sp := entProjectToStore(p)
	if err := s.populateProjectComputed(ctx, sp, p.ID); err != nil {
		return nil, err
	}
	return sp, nil
}

// GetProjectBySlugCaseInsensitive retrieves a project by slug, ignoring case.
func (s *ProjectStore) GetProjectBySlugCaseInsensitive(ctx context.Context, slug string) (*store.Project, error) {
	p, err := s.client.Project.Query().Where(project.SlugEqualFold(slug)).First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	sp := entProjectToStore(p)
	if err := s.populateProjectComputed(ctx, sp, p.ID); err != nil {
		return nil, err
	}
	return sp, nil
}

// GetProjectsByGitRemote returns all projects matching the git remote URL,
// ordered by creation time ascending. Returns an empty slice if none match.
func (s *ProjectStore) GetProjectsByGitRemote(ctx context.Context, gitRemote string) ([]*store.Project, error) {
	rows, err := s.client.Project.Query().
		Where(project.GitRemoteEQ(gitRemote)).
		Order(ent.Asc(project.FieldCreated)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	projects := make([]*store.Project, 0, len(rows))
	for _, p := range rows {
		sp := entProjectToStore(p)
		if err := s.populateProjectComputed(ctx, sp, p.ID); err != nil {
			return nil, err
		}
		projects = append(projects, sp)
	}
	return projects, nil
}

// NextAvailableSlug returns baseSlug if free, else baseSlug-1, baseSlug-2, ...
func (s *ProjectStore) NextAvailableSlug(ctx context.Context, baseSlug string) (string, error) {
	exists, err := s.client.Project.Query().Where(project.SlugEQ(baseSlug)).Exist(ctx)
	if err != nil {
		return "", err
	}
	if !exists {
		return baseSlug, nil
	}
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s-%d", baseSlug, i)
		exists, err := s.client.Project.Query().Where(project.SlugEQ(candidate)).Exist(ctx)
		if err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
	}
}

// UpdateProject updates an existing project. It never writes owner_id:
// SetProjectOwnerID is the only writer of that column (ptone/scion#2597).
// p.OwnerID is ignored on input and refreshed from the stored row on success.
func (s *ProjectStore) UpdateProject(ctx context.Context, p *store.Project) error {
	if p == nil {
		return fmt.Errorf("UpdateProject: nil project: %w", store.ErrInvalidInput)
	}
	uid, err := parseUUID(p.ID)
	if err != nil {
		return err
	}

	run := func(client *ent.Client) (*ent.Project, error) {
		if _, err := lockProjectRow(ctx, client, uid); err != nil {
			return nil, err
		}
		if err := checkNoActiveWorkspaceMigration(ctx, client, uid); err != nil {
			return nil, err
		}
		// Reject a stale full-row project snapshot loaded before a workspace
		// migration committed, so it cannot overwrite git_remote,
		// workspace-mode labels, or shared_dirs.
		if err := checkProjectNotStaleAcrossWorkspaceMigration(ctx, client, uid, p.Updated); err != nil {
			return nil, err
		}

		update := client.Project.UpdateOneID(uid).
			SetName(p.Name).
			SetSlug(p.Slug)

		if p.GitRemote != "" {
			update.SetGitRemote(p.GitRemote)
		} else {
			update.ClearGitRemote()
		}
		if p.DefaultRuntimeBrokerID != "" {
			update.SetDefaultRuntimeBrokerID(p.DefaultRuntimeBrokerID)
		} else {
			update.ClearDefaultRuntimeBrokerID()
		}
		if p.Labels != nil {
			update.SetLabels(p.Labels)
		} else {
			update.ClearLabels()
		}
		if p.Annotations != nil {
			update.SetAnnotations(p.Annotations)
		} else {
			update.ClearAnnotations()
		}
		if len(p.SharedDirs) > 0 {
			update.SetSharedDirs(marshalRawJSON(p.SharedDirs))
		} else {
			update.ClearSharedDirs()
		}
		if p.GitHubInstallationID != nil {
			update.SetGithubInstallationID(*p.GitHubInstallationID)
		} else {
			update.ClearGithubInstallationID()
		}
		if p.GitHubPermissions != nil {
			update.SetGithubPermissions(marshalRawJSON(p.GitHubPermissions))
		} else {
			update.ClearGithubPermissions()
		}
		if p.GitHubAppStatus != nil {
			update.SetGithubAppStatus(marshalRawJSON(p.GitHubAppStatus))
		} else {
			update.ClearGithubAppStatus()
		}
		if p.GitIdentity != nil {
			update.SetGitIdentity(marshalRawJSON(p.GitIdentity))
		} else {
			update.ClearGitIdentity()
		}

		updated, err := update.Save(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		return updated, nil
	}

	var updated *ent.Project
	if s.inTx {
		updated, err = run(s.client)
	} else {
		tx, txErr := s.client.Tx(ctx)
		if txErr != nil {
			return mapError(txErr)
		}
		defer func() { _ = tx.Rollback() }()
		updated, err = run(tx.Client())
		if err == nil {
			if commitErr := tx.Commit(); commitErr != nil {
				return mapError(commitErr)
			}
		}
	}
	if err != nil {
		return err
	}
	p.Updated = updated.Updated
	// owner_id and github_extra_repos are not written here, so report the
	// stored values rather than leaving the caller holding stale snapshots.
	p.OwnerID = updated.OwnerID
	p.GitHubExtraRepos = nil
	if updated.GithubExtraRepos != "" {
		var extraRepos []store.GitHubExtraRepo
		unmarshalRawJSON(updated.GithubExtraRepos, &extraRepos)
		p.GitHubExtraRepos = extraRepos
	}
	return nil
}

// SetProjectOwnerID updates only the owner_id column of a project.
func (s *ProjectStore) SetProjectOwnerID(ctx context.Context, projectID, ownerID string) error {
	uid, err := parseUUID(projectID)
	if err != nil {
		return err
	}
	if err := s.client.Project.UpdateOneID(uid).SetOwnerID(ownerID).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// UpdateProjectGitHubAppStatus updates only the github_app_status column of a
// project, leaving every other column untouched so concurrent admin unbinds or
// remote/permission changes are never reverted by a stale snapshot writer.
func (s *ProjectStore) UpdateProjectGitHubAppStatus(ctx context.Context, projectID string, status *store.GitHubAppProjectStatus) error {
	uid, err := parseUUID(projectID)
	if err != nil {
		return err
	}
	update := s.client.Project.UpdateOneID(uid)
	if status != nil {
		update.SetGithubAppStatus(marshalRawJSON(status))
	} else {
		update.ClearGithubAppStatus()
	}
	if err := update.Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// UpdateProjectGitHubExtraRepos is the sole full-list writer for
// github_extra_repos, using a compare-and-set on the SHA-256 hash of the
// previously stored list.
func (s *ProjectStore) UpdateProjectGitHubExtraRepos(ctx context.Context, projectID string, expectedVersion string, repos []store.GitHubExtraRepo) (string, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return "", err
	}

	run := func(client *ent.Client) (string, error) {
		q := client.Project.Query().Where(project.IDEQ(uid))
		if client.Driver().Dialect() == dialect.Postgres {
			q = q.ForUpdate()
		}
		row, err := q.Only(ctx)
		if err != nil {
			return "", mapError(err)
		}
		if err := checkNoActiveWorkspaceMigration(ctx, client, uid); err != nil {
			return "", err
		}

		var current []store.GitHubExtraRepo
		if row.GithubExtraRepos != "" {
			unmarshalRawJSON(row.GithubExtraRepos, &current)
		}
		if store.HashGitHubExtraRepos(current) != expectedVersion {
			return "", store.ErrVersionConflict
		}

		update := client.Project.UpdateOneID(uid)
		if len(repos) > 0 {
			update.SetGithubExtraRepos(marshalRawJSON(repos))
		} else {
			update.ClearGithubExtraRepos()
		}
		if err := update.Exec(ctx); err != nil {
			return "", mapError(err)
		}
		return store.HashGitHubExtraRepos(repos), nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return "", mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	ver, err := run(tx.Client())
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", mapError(err)
	}
	return ver, nil
}

// MarkProjectGitHubExtraReposRemoved sets RemovedFromInstallationAt on any
// stored extra-repo entry matching repos (case-insensitive) that is not
// already flagged, in a single-column read-modify-write transaction.
func (s *ProjectStore) MarkProjectGitHubExtraReposRemoved(ctx context.Context, projectID string, repos []string, removedAt time.Time) (int, error) {
	if len(repos) == 0 {
		return 0, nil
	}
	uid, err := parseUUID(projectID)
	if err != nil {
		return 0, err
	}

	removedSet := make(map[string]bool, len(repos))
	for _, r := range repos {
		if trimmed := strings.TrimSpace(r); trimmed != "" {
			removedSet[strings.ToLower(trimmed)] = true
		}
	}
	if len(removedSet) == 0 {
		return 0, nil
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	q := tx.Project.Query().Where(project.IDEQ(uid))
	if s.client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}
	row, err := q.Only(ctx)
	if err != nil {
		return 0, mapError(err)
	}

	var current []store.GitHubExtraRepo
	if row.GithubExtraRepos != "" {
		unmarshalRawJSON(row.GithubExtraRepos, &current)
	}
	if len(current) == 0 {
		return 0, nil
	}

	ts := removedAt.UTC().Truncate(time.Microsecond)
	flagged := 0
	for i := range current {
		if removedSet[strings.ToLower(current[i].Repo)] && current[i].RemovedFromInstallationAt == nil {
			t := ts
			current[i].RemovedFromInstallationAt = &t
			flagged++
		}
	}
	if flagged == 0 {
		return 0, nil
	}

	if err := tx.Project.UpdateOneID(uid).SetGithubExtraRepos(marshalRawJSON(current)).Exec(ctx); err != nil {
		return 0, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	return flagged, nil
}

// ClearProjectGitHubExtraReposRemoved clears RemovedFromInstallationAt on any
// stored extra-repo entry matching repos (case-insensitive) that is currently
// flagged, in a single-column read-modify-write transaction.
func (s *ProjectStore) ClearProjectGitHubExtraReposRemoved(ctx context.Context, projectID string, repos []string) (int, error) {
	if len(repos) == 0 {
		return 0, nil
	}
	uid, err := parseUUID(projectID)
	if err != nil {
		return 0, err
	}

	addedSet := make(map[string]bool, len(repos))
	for _, r := range repos {
		if trimmed := strings.TrimSpace(r); trimmed != "" {
			addedSet[strings.ToLower(trimmed)] = true
		}
	}
	if len(addedSet) == 0 {
		return 0, nil
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	q := tx.Project.Query().Where(project.IDEQ(uid))
	if s.client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}
	row, err := q.Only(ctx)
	if err != nil {
		return 0, mapError(err)
	}

	var current []store.GitHubExtraRepo
	if row.GithubExtraRepos != "" {
		unmarshalRawJSON(row.GithubExtraRepos, &current)
	}
	if len(current) == 0 {
		return 0, nil
	}

	cleared := 0
	for i := range current {
		if addedSet[strings.ToLower(current[i].Repo)] && current[i].RemovedFromInstallationAt != nil {
			current[i].RemovedFromInstallationAt = nil
			cleared++
		}
	}
	if cleared == 0 {
		return 0, nil
	}

	if err := tx.Project.UpdateOneID(uid).SetGithubExtraRepos(marshalRawJSON(current)).Exec(ctx); err != nil {
		return 0, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	return cleared, nil
}

// UpdateProjectMessagingPolicy atomically updates the cross-project inbound
// policy using optimistic concurrency on the revision counter. Returns the
// updated project or ErrRevisionConflict if expectedRevision does not match.
func (s *ProjectStore) UpdateProjectMessagingPolicy(ctx context.Context, projectID string, inbound string, expectedRevision int64) (*store.Project, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}

	// Validate the inbound value maps to a valid Ent enum.
	inboundEnum := project.CrossProjectInbound(inbound)
	if err := project.CrossProjectInboundValidator(inboundEnum); err != nil {
		return nil, store.ErrInvalidInput
	}

	// Optimistic concurrency: update only if the revision matches.
	n, err := s.client.Project.Update().
		Where(
			project.IDEQ(uid),
			project.CrossProjectInboundRevisionEQ(expectedRevision),
		).
		SetCrossProjectInbound(inboundEnum).
		SetCrossProjectInboundRevision(expectedRevision + 1).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		// No rows affected — either project doesn't exist or revision mismatch.
		// Check if the project exists to distinguish.
		exists, existErr := s.client.Project.Query().Where(project.IDEQ(uid)).Exist(ctx)
		if existErr != nil {
			return nil, mapError(existErr)
		}
		if !exists {
			return nil, store.ErrNotFound
		}
		return nil, store.ErrRevisionConflict
	}

	// Read back the updated project.
	p, err := s.client.Project.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	sp := entProjectToStore(p)
	if err := s.populateProjectComputed(ctx, sp, uid); err != nil {
		return nil, err
	}
	return sp, nil
}

// UpdateProjectSettings atomically updates a project's annotations and
// increments its settings_revision counter. When expectedRevision is non-nil,
// the update succeeds only if the stored settings_revision matches
// *expectedRevision; otherwise store.ErrRevisionConflict is returned.
func (s *ProjectStore) UpdateProjectSettings(ctx context.Context, projectID string, annotations map[string]string, expectedRevision *int64) (*store.Project, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}

	upd := s.client.Project.Update()
	if expectedRevision != nil {
		upd = upd.Where(
			project.IDEQ(uid),
			project.SettingsRevisionEQ(*expectedRevision),
		).SetSettingsRevision(*expectedRevision + 1)
	} else {
		upd = upd.Where(project.IDEQ(uid)).
			AddSettingsRevision(1)
	}
	if annotations != nil {
		upd = upd.SetAnnotations(annotations)
	} else {
		upd = upd.ClearAnnotations()
	}

	n, err := upd.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		exists, existErr := s.client.Project.Query().Where(project.IDEQ(uid)).Exist(ctx)
		if existErr != nil {
			return nil, mapError(existErr)
		}
		if !exists {
			return nil, store.ErrNotFound
		}
		return nil, store.ErrRevisionConflict
	}

	p, err := s.client.Project.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	sp := entProjectToStore(p)
	if err := s.populateProjectComputed(ctx, sp, uid); err != nil {
		return nil, err
	}
	return sp, nil
}

func normalizeSystemOneInstanceAllowlist(names []string) ([]string, error) {
	if len(names) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if !store.IsValidSystemOneInstanceName(name) {
			return nil, store.ErrInvalidInput
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) > store.MaxProjectSystemOneInstances {
		return nil, store.ErrSystemOneAllowlistLimitExceeded
	}
	sort.Strings(out)
	return out, nil
}

func cloneSortedStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	sort.Strings(out)
	return out
}

func (s *ProjectStore) lockProjectRowForUpdate(ctx context.Context, tx *ent.Tx, uid uuid.UUID) (*ent.Project, error) {
	q := tx.Project.Query().Where(project.IDEQ(uid))
	if s.client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}
	p, err := q.Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return p, nil
}

// GetProjectSystemOneInstances returns the sorted, deduplicated list of System
// One hub instance names allowed for projectID (empty by default).
func (s *ProjectStore) GetProjectSystemOneInstances(ctx context.Context, projectID string) ([]string, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	p, err := s.client.Project.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return cloneSortedStrings(p.SystemOneAllowedInstances), nil
}

// verifySystemOneInstancesExistTx locks and verifies that every instance name
// in sortedNames exists in system_one_instances inside tx. Locking
// system_one_instances (in sorted name order) BEFORE projects maintains the
// canonical lock order shared with DeleteSystemOneInstance so concurrent
// add/set and delete cannot deadlock or leave orphan allowlist entries.
func (s *ProjectStore) verifySystemOneInstancesExistTx(ctx context.Context, tx *ent.Tx, sortedNames []string) error {
	useLocks := s.client.Driver().Dialect() == dialect.Postgres
	for _, name := range sortedNames {
		q := tx.SystemOneInstance.Query().Where(systemoneinstance.NameEQ(name))
		if useLocks {
			q = q.ForUpdate()
		}
		if _, err := q.Only(ctx); err != nil {
			if ent.IsNotFound(err) {
				return fmt.Errorf("%w: %s", store.ErrSystemOneInstanceNotFound, name)
			}
			return mapError(err)
		}
	}
	return nil
}

// SetProjectSystemOneInstances atomically verifies that all named instances
// exist and replaces the project's System One instance allowlist with a
// validated, deduplicated, sorted list.
func (s *ProjectStore) SetProjectSystemOneInstances(ctx context.Context, projectID string, instances []string) ([]string, []string, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, nil, err
	}
	clean, err := normalizeSystemOneInstanceAllowlist(instances)
	if err != nil {
		return nil, nil, err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.verifySystemOneInstancesExistTx(ctx, tx, clean); err != nil {
		return nil, nil, err
	}

	p, err := s.lockProjectRowForUpdate(ctx, tx, uid)
	if err != nil {
		return nil, nil, err
	}
	before := cloneSortedStrings(p.SystemOneAllowedInstances)

	upd := tx.Project.UpdateOneID(uid)
	if len(clean) == 0 {
		upd.ClearSystemOneAllowedInstances()
	} else {
		upd.SetSystemOneAllowedInstances(clean)
	}
	if _, err := upd.Save(ctx); err != nil {
		return nil, nil, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, mapError(err)
	}
	return before, clean, nil
}

// AddProjectSystemOneInstance atomically verifies instanceName exists and adds
// it to the project's System One instance allowlist (idempotent).
func (s *ProjectStore) AddProjectSystemOneInstance(ctx context.Context, projectID string, instanceName string) ([]string, []string, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, nil, err
	}
	name := strings.TrimSpace(instanceName)
	if !store.IsValidSystemOneInstanceName(name) {
		return nil, nil, store.ErrInvalidInput
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.verifySystemOneInstancesExistTx(ctx, tx, []string{name}); err != nil {
		return nil, nil, err
	}

	p, err := s.lockProjectRowForUpdate(ctx, tx, uid)
	if err != nil {
		return nil, nil, err
	}
	before := cloneSortedStrings(p.SystemOneAllowedInstances)
	combined := append(append([]string(nil), p.SystemOneAllowedInstances...), name)
	clean, err := normalizeSystemOneInstanceAllowlist(combined)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.Project.UpdateOneID(uid).SetSystemOneAllowedInstances(clean).Save(ctx); err != nil {
		return nil, nil, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, mapError(err)
	}
	return before, clean, nil
}

// RemoveProjectSystemOneInstance atomically removes instanceName from the
// project's System One instance allowlist (idempotent).
func (s *ProjectStore) RemoveProjectSystemOneInstance(ctx context.Context, projectID string, instanceName string) ([]string, []string, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, nil, err
	}
	name := strings.TrimSpace(instanceName)
	if !store.IsValidSystemOneInstanceName(name) {
		return nil, nil, store.ErrInvalidInput
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	p, err := s.lockProjectRowForUpdate(ctx, tx, uid)
	if err != nil {
		return nil, nil, err
	}
	before := cloneSortedStrings(p.SystemOneAllowedInstances)
	filtered := make([]string, 0, len(p.SystemOneAllowedInstances))
	for _, existing := range p.SystemOneAllowedInstances {
		if existing != name {
			filtered = append(filtered, existing)
		}
	}
	sort.Strings(filtered)
	upd := tx.Project.UpdateOneID(uid)
	if len(filtered) == 0 {
		upd.ClearSystemOneAllowedInstances()
	} else {
		upd.SetSystemOneAllowedInstances(filtered)
	}
	if _, err := upd.Save(ctx); err != nil {
		return nil, nil, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, mapError(err)
	}
	return before, filtered, nil
}

// DeleteProject removes a project by ID.
func (s *ProjectStore) DeleteProject(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	run := func(client *ent.Client) error {
		if _, err := lockProjectRow(ctx, client, uid); err != nil {
			return err
		}
		if err := checkNoActiveWorkspaceMigration(ctx, client, uid); err != nil {
			return err
		}
		if err := client.Project.DeleteOneID(uid).Exec(ctx); err != nil {
			return mapError(err)
		}
		return nil
	}
	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx.Client()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return mapError(err)
	}
	return nil
}

// ListProjects returns projects matching the filter criteria.
func (s *ProjectStore) ListProjects(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error) {
	return s.listProjects(ctx, filter, opts, true)
}

// ListProjectSummaries returns the projects ListProjects would return for
// the same filter and options, without populateProjectComputed's
// per-project queries.
func (s *ProjectStore) ListProjectSummaries(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error) {
	return s.listProjects(ctx, filter, opts, false)
}

// listProjects implements ListProjects and ListProjectSummaries; computed
// selects whether each row is enriched by populateProjectComputed.
func (s *ProjectStore) listProjects(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions, computed bool) (*store.ListResult[store.Project], error) {
	query := s.client.Project.Query()

	// Membership / ownership filtering mirrors the SQLite precedence:
	// MemberOrOwnerIDs > MemberProjectIDs > OwnerID.
	switch {
	case len(filter.MemberOrOwnerIDs) > 0:
		ids, err := parseUUIDs(filter.MemberOrOwnerIDs)
		if err != nil {
			return nil, err
		}
		if filter.OwnerID != "" {
			query.Where(project.Or(project.IDIn(ids...), project.OwnerIDEQ(filter.OwnerID)))
		} else {
			query.Where(project.IDIn(ids...))
		}
	case len(filter.MemberProjectIDs) > 0:
		ids, err := parseUUIDs(filter.MemberProjectIDs)
		if err != nil {
			return nil, err
		}
		query.Where(project.IDIn(ids...))
	case filter.OwnerID != "":
		query.Where(project.OwnerIDEQ(filter.OwnerID))
	}

	if filter.ExcludeOwnerID != "" {
		query.Where(project.OwnerIDNEQ(filter.ExcludeOwnerID))
	}
	if filter.GitRemote != "" {
		query.Where(project.GitRemoteEQ(filter.GitRemote))
	} else if filter.GitRemotePrefix != "" {
		query.Where(project.GitRemoteHasPrefix(filter.GitRemotePrefix))
	}
	if filter.GitHubInstallationID != nil {
		query.Where(project.GithubInstallationIDEQ(*filter.GitHubInstallationID))
	}
	if filter.BrokerID != "" {
		brokerUID, err := parseUUID(filter.BrokerID)
		if err != nil {
			return nil, err
		}
		projectIDs, err := s.client.ProjectContributor.Query().
			Where(projectcontributor.BrokerIDEQ(brokerUID)).
			Select(projectcontributor.FieldProjectID).
			Strings(ctx)
		if err != nil {
			return nil, err
		}
		ids, err := parseUUIDs(projectIDs)
		if err != nil {
			return nil, err
		}
		query.Where(project.IDIn(ids...))
	}
	if filter.Name != "" {
		query.Where(project.NameEqualFold(filter.Name))
	}
	if filter.Slug != "" {
		query.Where(project.SlugEqualFold(filter.Slug))
	}
	if filter.Search != "" {
		query.Where(project.Or(
			project.NameContainsFold(filter.Search),
			project.SlugContainsFold(filter.Search),
		))
	}
	if filter.IsTemplate != nil {
		if *filter.IsTemplate {
			query.Where(projectLabelContains(store.LabelTemplate, "true"))
		} else {
			query.Where(projectLabelNotContains(store.LabelTemplate, "true"))
		}
	}

	// AuthorizedProjectIDs: scope-aware authorization filter applied at the SQL
	// level so pagination and totals reflect only the authorized set.
	// Fail-closed: if all IDs fail UUID parsing, match nothing rather than
	// passing an empty set to IDIn (which may produce invalid SQL or no filter).
	if filter.AuthorizedProjectIDs != nil {
		if len(filter.AuthorizedProjectIDs) == 0 {
			// Empty authorized set: no projects visible.
			query.Where(project.IDEQ(uuid.Nil))
		} else {
			ids, err := parseUUIDs(filter.AuthorizedProjectIDs)
			if err != nil {
				return nil, err
			}
			if len(ids) > 0 {
				query.Where(project.IDIn(ids...))
			} else {
				// All IDs failed UUID parsing: fail closed — no projects visible.
				query.Where(project.IDEQ(uuid.Nil))
			}
		}
	}

	// RS2: ExcludedProjectIDs — exclude specific projects from an All scope
	// when project-scoped constraints block the list permission. Fail-closed:
	// malformed exclusion IDs are an authorization predicate error (they
	// represent constraint scope data that cannot be applied, which would
	// silently widen access if skipped).
	if len(filter.ExcludedProjectIDs) > 0 {
		excludeIDs, err := parseUUIDsStrict(filter.ExcludedProjectIDs)
		if err != nil {
			return nil, fmt.Errorf("invalid authorization predicate: ExcludedProjectIDs: %w", err)
		}
		query.Where(project.IDNotIn(excludeIDs...))
	}

	totalCount := 0
	if !opts.SkipTotalCount {
		var err error
		totalCount, err = query.Clone().Count(ctx)
		if err != nil {
			return nil, err
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 500
	}
	if limit > maxProjectListLimit {
		limit = maxProjectListLimit
	}

	if opts.Cursor != "" {
		cursorCreated, cursorID, err := decodeListCursor(opts.Cursor, opts.CursorBinding)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		query.Where(projectBeforeCursor(cursorCreated, cursorID))
	}

	rows, err := query.
		Order(ent.Desc(project.FieldCreated), ent.Desc(project.FieldID)).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]store.Project, 0, len(rows))
	for _, p := range rows {
		sp := entProjectToStore(p)
		if computed {
			if err := s.populateProjectComputed(ctx, sp, p.ID); err != nil {
				return nil, err
			}
		}
		items = append(items, *sp)
	}

	result := &store.ListResult[store.Project]{TotalCount: totalCount}
	if len(items) > limit {
		result.Items = items[:limit]
		last := result.Items[len(result.Items)-1]
		result.NextCursor = encodeListCursor(last.Created, last.ID, opts.CursorBinding)
	} else {
		result.Items = items
	}
	return result, nil
}

// projectBeforeCursor returns a predicate for keyset pagination after the given cursor.
func projectBeforeCursor(cursorCreated time.Time, cursorID uuid.UUID) predicate.Project {
	return keysetBeforeCursor(project.FieldCreated, project.FieldID, cursorCreated, cursorID)
}

// populateProjectComputed fills the computed (non-persisted) fields on a project:
// AgentCount, ActiveBrokerCount and ProjectType. This mirrors the derivations
// performed by the legacy SQLite store on read.
func (s *ProjectStore) populateProjectComputed(ctx context.Context, p *store.Project, uid uuid.UUID) error {
	agentCount, err := s.client.Agent.Query().Where(agent.ProjectIDEQ(uid)).Count(ctx)
	if err != nil {
		return err
	}
	p.AgentCount = agentCount

	contribs, err := s.client.ProjectContributor.Query().
		Where(projectcontributor.ProjectIDEQ(uid)).
		All(ctx)
	if err != nil {
		return err
	}

	onlineContrib := 0
	contribBrokerIDs := make([]uuid.UUID, 0, len(contribs))
	linked := false
	for _, c := range contribs {
		contribBrokerIDs = append(contribBrokerIDs, c.BrokerID)
		if c.Status == store.BrokerStatusOnline {
			onlineContrib++
		}
		// A contributor with a local path outside ~/.scion/projects/ indicates a
		// pre-existing local project that was linked to the hub.
		if c.LocalPath != "" && !strings.Contains(c.LocalPath, "/.scion/projects/") {
			linked = true
		}
	}

	autoQuery := s.client.RuntimeBroker.Query().Where(
		runtimebroker.AutoProvide(true),
		runtimebroker.StatusEQ(store.BrokerStatusOnline),
	)
	if len(contribBrokerIDs) > 0 {
		autoQuery = autoQuery.Where(runtimebroker.IDNotIn(contribBrokerIDs...))
	}
	autoOnline, err := autoQuery.Count(ctx)
	if err != nil {
		return err
	}
	p.ActiveBrokerCount = onlineContrib + autoOnline

	if linked {
		p.ProjectType = store.ProjectTypeLinked
	} else {
		p.ProjectType = store.ProjectTypeHubManaged
	}
	return nil
}

// parseUUIDsStrict parses a slice of string UUIDs and returns an error if any
// fail to parse. Used for authorization predicates where silently skipping a
// malformed ID would widen access (e.g., ExcludedProjectIDs).
func parseUUIDsStrict(ids []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		uid, err := uuid.Parse(id)
		if err != nil {
			return nil, fmt.Errorf("malformed UUID %q: %w", id, err)
		}
		out = append(out, uid)
	}
	return out, nil
}

// parseUUIDs parses a slice of string UUIDs, skipping any that fail to parse.
func parseUUIDs(ids []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		uid, err := uuid.Parse(id)
		if err != nil {
			continue
		}
		out = append(out, uid)
	}
	return out, nil
}

// =============================================================================
// RuntimeBroker operations
// =============================================================================

// entBrokerToStore converts an Ent RuntimeBroker entity to a store model.
func entBrokerToStore(b *ent.RuntimeBroker) *store.RuntimeBroker {
	sb := &store.RuntimeBroker{
		ID:              b.ID.String(),
		Name:            b.Name,
		Slug:            b.Slug,
		Version:         b.Version,
		HostOS:          b.HostOs,
		Status:          b.Status,
		ConnectionState: b.ConnectionState,
		Endpoint:        b.Endpoint,
		AutoProvide:     b.AutoProvide,
		AdminManaged:    b.AdminManaged,
		Created:         b.Created,
		Updated:         b.Updated,
		CreatedBy:       b.CreatedBy,
	}
	if b.LastHeartbeat != nil {
		sb.LastHeartbeat = *b.LastHeartbeat
	}
	sb.ConnectedHubID = b.ConnectedHubID
	sb.ConnectedSessionID = b.ConnectedSessionID
	sb.ConnectedAt = b.ConnectedAt
	if b.GcpHostServiceAccountEmail != nil {
		sb.GCPHostServiceAccountEmail = *b.GcpHostServiceAccountEmail
	}
	if b.GcpHostProjectID != nil {
		sb.GCPHostProjectID = *b.GcpHostProjectID
	}
	sb.GCPHostSource = b.GcpHostSource
	if b.HostIdentityObservation != nil && *b.HostIdentityObservation != "" {
		obs := &store.HostIdentityObservation{Outcome: *b.HostIdentityObservation}
		if b.HostIdentityObservedEmail != nil {
			obs.Email = *b.HostIdentityObservedEmail
		}
		if b.HostIdentityObservedAt != nil {
			obs.ObservedAt = *b.HostIdentityObservedAt
		}
		sb.HostObservation = obs
	}
	unmarshalRawJSON(b.Capabilities, &sb.Capabilities)
	// Profiles are persisted in the "runtimes" column (legacy naming).
	unmarshalRawJSON(b.Runtimes, &sb.Profiles)
	sb.DefaultProfile = b.DefaultProfile
	unmarshalRawJSON(b.WorkspaceStorage, &sb.WorkspaceStorage)
	unmarshalRawJSON(b.Health, &sb.Health)
	unmarshalRawJSON(b.WorkloadIdentityTargets, &sb.WorkloadIdentityTargets)
	sb.Labels = b.Labels
	if sb.Labels == nil {
		sb.Labels = make(map[string]string)
	}
	sb.Annotations = b.Annotations
	if sb.Annotations == nil {
		sb.Annotations = make(map[string]string)
	}
	if b.RuntimeTargetID != nil && *b.RuntimeTargetID != "" {
		sb.RuntimeTarget = &api.RuntimeTargetDescriptor{
			ID:          *b.RuntimeTargetID,
			Type:        b.RuntimeTargetType,
			DisplayName: b.RuntimeTargetDisplayName,
		}
	}
	unmarshalRawJSON(b.RuntimeTargetPresentation, &sb.RuntimeTargetPresentation)
	sb.RuntimeTargetPresentationHash = b.RuntimeTargetPresentationHash
	sb.RuntimeTargetPresentationObservedAt = b.PresentationObservedAt
	unmarshalRawJSON(b.ConversionPlanPresentation, &sb.ConversionPlanPresentation)
	sb.ConversionPlanHash = b.ConversionPlanPresentationHash
	sb.ConversionPlanObservedAt = b.ConversionPlanObservedAt
	sb.PresentationEpoch = b.PresentationEpoch
	sb.PresentationSeq = b.PresentationSeq
	sb.PresentationFencedAt = b.PresentationFencedAt
	return sb
}

// CreateRuntimeBroker creates a new runtime broker record.
func (s *ProjectStore) CreateRuntimeBroker(ctx context.Context, b *store.RuntimeBroker) error {
	uid, err := parseUUID(b.ID)
	if err != nil {
		return err
	}
	return createRuntimeBroker(ctx, s.client, uid, b)
}

// CreateRuntimeBrokerClearingCredentials creates a new runtime broker record
// and, in the same transaction (the caller's, when called inside
// store.WithTx), deletes any broker secret and join token stored for its ID
// (broker_secrets and broker_join_tokens have no FK to runtime_brokers). A
// row created with an ID that an earlier row had then starts without that
// row's credential.
func (s *ProjectStore) CreateRuntimeBrokerClearingCredentials(ctx context.Context, b *store.RuntimeBroker) error {
	uid, err := parseUUID(b.ID)
	if err != nil {
		return err
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		if !errors.Is(err, ent.ErrTxStarted) {
			return fmt.Errorf("create runtime broker: begin tx: %w", err)
		}
		// Already inside store.WithTx: run on the caller's transaction.
		return createRuntimeBrokerClearingCredentials(ctx, s.client, uid, b)
	}
	defer func() { _ = tx.Rollback() }()
	if err := createRuntimeBrokerClearingCredentials(ctx, tx.Client(), uid, b); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create runtime broker: commit: %w", err)
	}
	return nil
}

func createRuntimeBrokerClearingCredentials(ctx context.Context, client *ent.Client, uid uuid.UUID, b *store.RuntimeBroker) error {
	if err := createRuntimeBroker(ctx, client, uid, b); err != nil {
		return err
	}
	if _, err := client.BrokerSecret.Delete().Where(brokersecret.IDEQ(uid)).Exec(ctx); err != nil {
		return fmt.Errorf("create runtime broker: delete broker secret: %w", err)
	}
	if _, err := client.BrokerJoinToken.Delete().Where(brokerjointoken.IDEQ(uid)).Exec(ctx); err != nil {
		return fmt.Errorf("create runtime broker: delete join token: %w", err)
	}
	return nil
}

func createRuntimeBroker(ctx context.Context, client *ent.Client, uid uuid.UUID, b *store.RuntimeBroker) error {

	profiles, defaultProfile := b.Profiles, b.DefaultProfile
	if b.IsFlat() {
		// Profiles never persist on a flat Runtime Broker row.
		profiles, defaultProfile = nil, ""
	}
	create := client.RuntimeBroker.Create().
		SetID(uid).
		SetName(b.Name).
		SetSlug(b.Slug).
		SetEndpoint(b.Endpoint).
		SetAutoProvide(b.AutoProvide).
		SetAdminManaged(b.AdminManaged).
		SetCapabilities(marshalRawJSON(b.Capabilities)).
		SetRuntimes(marshalRawJSON(profiles)).
		SetDefaultProfile(defaultProfile).
		SetWorkspaceStorage(marshalRawJSON(b.WorkspaceStorage)).
		SetHealth(marshalRawJSON(b.Health)).
		SetWorkloadIdentityTargets(marshalRawJSON(b.WorkloadIdentityTargets)).
		SetLabels(b.Labels).
		SetAnnotations(b.Annotations)
	// The six presentation columns are never written at creation; only
	// SetRuntimeBrokerPresentation writes them.
	if b.IsFlat() {
		create.SetRuntimeTargetID(b.RuntimeTarget.ID).
			SetRuntimeTargetType(b.RuntimeTarget.Type).
			SetRuntimeTargetDisplayName(b.RuntimeTarget.DisplayName)
	}

	if b.Version != "" {
		create.SetVersion(b.Version)
	}
	if b.HostOS != "" {
		create.SetHostOs(b.HostOS)
	}
	if b.Status != "" {
		create.SetStatus(b.Status)
	}
	if b.ConnectionState != "" {
		create.SetConnectionState(b.ConnectionState)
	}
	if !b.LastHeartbeat.IsZero() {
		create.SetLastHeartbeat(b.LastHeartbeat)
	}
	if b.CreatedBy != "" {
		create.SetCreatedBy(b.CreatedBy)
	}
	if b.ConnectedHubID != nil {
		create.SetConnectedHubID(*b.ConnectedHubID)
	}
	if b.ConnectedSessionID != nil {
		create.SetConnectedSessionID(*b.ConnectedSessionID)
	}
	if b.ConnectedAt != nil {
		create.SetConnectedAt(*b.ConnectedAt)
	}
	if b.GCPHostServiceAccountEmail != "" {
		create.SetGcpHostServiceAccountEmail(b.GCPHostServiceAccountEmail)
	}
	if b.GCPHostProjectID != "" {
		create.SetGcpHostProjectID(b.GCPHostProjectID)
	}
	if b.GCPHostSource != "" {
		create.SetGcpHostSource(b.GCPHostSource)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	b.Created = created.Created
	b.Updated = created.Updated
	if b.Status == "" {
		b.Status = created.Status
	}
	if b.ConnectionState == "" {
		b.ConnectionState = created.ConnectionState
	}
	return nil
}

// GetRuntimeBroker retrieves a runtime broker by ID.
func (s *ProjectStore) GetRuntimeBroker(ctx context.Context, id string) (*store.RuntimeBroker, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	b, err := s.client.RuntimeBroker.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entBrokerToStore(b), nil
}

// GetRuntimeBrokerByName retrieves a runtime broker by name (case-insensitive).
func (s *ProjectStore) GetRuntimeBrokerByName(ctx context.Context, name string) (*store.RuntimeBroker, error) {
	b, err := s.client.RuntimeBroker.Query().
		Where(runtimebroker.NameEqualFold(name)).
		First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entBrokerToStore(b), nil
}

// UpdateRuntimeBroker updates an existing runtime broker using an optimistic
// concurrency (version-CAS) loop on the internal lock_version token so that
// concurrent writers cannot silently clobber one another. This is portable
// across SQLite (tests) and Postgres (production) without SELECT ... FOR UPDATE.
func (s *ProjectStore) UpdateRuntimeBroker(ctx context.Context, b *store.RuntimeBroker) error {
	uid, err := parseUUID(b.ID)
	if err != nil {
		return err
	}

	now := time.Now()
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}

		// On a flat row (stored runtime target), profiles never persist:
		// strip rather than reject, so a leftover written by an older binary
		// cannot make later read-modify-writes fail. The runtime_target_*
		// columns are never written here, and neither are the six
		// presentation columns (runtime_target_presentation, its hash,
		// presentation_epoch, presentation_seq, presentation_fenced_at,
		// presentation_observed_at): only SetRuntimeBrokerPresentation
		// writes them, so a write-back of a copy read before a presentation
		// write cannot roll it back. Do not add them to this list. The
		// same holds for the three conversion plan columns, written only
		// by SetRuntimeBrokerConversionPlan.
		profiles, defaultProfile := b.Profiles, b.DefaultProfile
		if cur.RuntimeTargetID != nil && *cur.RuntimeTargetID != "" {
			if len(profiles) > 0 || defaultProfile != "" {
				slog.Warn(store.FlatRuntimeBrokerProfilesDroppedMessage,
					"broker_id", b.ID, "profiles", len(profiles), "default_profile", defaultProfile)
			}
			profiles, defaultProfile = nil, ""
		}

		update := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			SetName(b.Name).
			SetSlug(b.Slug).
			SetVersion(b.Version).
			SetHostOs(b.HostOS).
			SetStatus(b.Status).
			SetConnectionState(b.ConnectionState).
			SetLastHeartbeat(b.LastHeartbeat).
			SetCapabilities(marshalRawJSON(b.Capabilities)).
			SetRuntimes(marshalRawJSON(profiles)).
			SetDefaultProfile(defaultProfile).
			SetWorkspaceStorage(marshalRawJSON(b.WorkspaceStorage)).
			SetHealth(marshalRawJSON(b.Health)).
			SetWorkloadIdentityTargets(marshalRawJSON(b.WorkloadIdentityTargets)).
			SetLabels(b.Labels).
			SetAnnotations(b.Annotations).
			SetEndpoint(b.Endpoint).
			SetAutoProvide(b.AutoProvide).
			SetUpdated(now).
			AddLockVersion(1)
		if b.ConnectedHubID != nil {
			update.SetConnectedHubID(*b.ConnectedHubID)
		} else {
			update.ClearConnectedHubID()
		}
		if b.ConnectedSessionID != nil {
			update.SetConnectedSessionID(*b.ConnectedSessionID)
		} else {
			update.ClearConnectedSessionID()
		}
		if b.ConnectedAt != nil {
			update.SetConnectedAt(*b.ConnectedAt)
		} else {
			update.ClearConnectedAt()
		}
		// admin_managed is never written here; see SetRuntimeBrokerAdminManaged.
		// The GCP host pair and its source are never written here; see
		// SetRuntimeBrokerGCPHost*.
		affected, err := update.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if affected == 1 {
			b.Updated = now
			return nil
		}
		// affected == 0: another writer advanced lock_version between our read
		// and write — retry with the fresh value.
	}
	return store.ErrVersionConflict
}

// PatchRuntimeBroker applies a column-scoped update to an existing runtime
// broker inside a lock_version compare-and-set loop so concurrent writers
// (such as re-registration or heartbeat refreshes) are never overwritten by
// a stale full-row snapshot (ptone/scion#5848).
func (s *ProjectStore) PatchRuntimeBroker(ctx context.Context, id string, patch store.RuntimeBrokerFieldUpdate) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}
	if patch.Name == nil &&
		patch.Slug == nil &&
		patch.Version == nil &&
		patch.Status == nil &&
		patch.ConnectionState == nil &&
		patch.Capabilities == nil &&
		!patch.SetProfiles &&
		patch.AutoProvide == nil &&
		patch.MergeLabels == nil {
		return nil
	}
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		now := time.Now()
		update := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			SetUpdated(now).
			AddLockVersion(1)
		if patch.Name != nil {
			update.SetName(*patch.Name)
		}
		if patch.Slug != nil {
			update.SetSlug(*patch.Slug)
		}
		if patch.Version != nil {
			update.SetVersion(*patch.Version)
		}
		if patch.Status != nil {
			update.SetStatus(*patch.Status)
		}
		if patch.ConnectionState != nil {
			update.SetConnectionState(*patch.ConnectionState)
		}
		if patch.Capabilities != nil {
			update.SetCapabilities(marshalRawJSON(patch.Capabilities))
		}
		if patch.SetProfiles {
			profiles := patch.Profiles
			if cur.RuntimeTargetID != nil && *cur.RuntimeTargetID != "" {
				if len(profiles) > 0 {
					slog.Warn(store.FlatRuntimeBrokerProfilesDroppedMessage,
						"broker_id", id, "profiles", len(profiles), "default_profile", "")
				}
				profiles = nil
			}
			update.SetRuntimes(marshalRawJSON(profiles))
		}
		if patch.AutoProvide != nil {
			update.SetAutoProvide(*patch.AutoProvide)
		}
		if patch.MergeLabels != nil {
			curLabels := make(map[string]string, len(cur.Labels))
			for k, v := range cur.Labels {
				curLabels[k] = v
			}
			update.SetLabels(patch.MergeLabels(curLabels))
		}
		affected, err := update.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if affected == 1 {
			return nil
		}
	}
	return store.ErrVersionConflict
}

// RefreshRuntimeBrokerState applies refresh to a fresh read of the broker
// and writes back only the heartbeat-refreshed columns, conditioned on the
// lock_version it read. Unlike UpdateRuntimeBroker, which writes the
// caller's whole copy, a concurrent re-registration is never overwritten:
// its write advances lock_version, the UPDATE matches no row, and refresh
// is re-applied to the row the re-registration stored.
func (s *ProjectStore) RefreshRuntimeBrokerState(ctx context.Context, id string, refresh func(b *store.RuntimeBroker) bool) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		b := entBrokerToStore(cur)
		if !refresh(b) {
			return nil
		}
		profiles, defaultProfile := b.Profiles, b.DefaultProfile
		if cur.RuntimeTargetID != nil && *cur.RuntimeTargetID != "" {
			// Profiles never persist on a flat row (see UpdateRuntimeBroker).
			if len(profiles) > 0 || defaultProfile != "" {
				slog.Warn(store.FlatRuntimeBrokerProfilesDroppedMessage,
					"broker_id", b.ID, "profiles", len(profiles), "default_profile", defaultProfile)
			}
			profiles, defaultProfile = nil, ""
		}
		affected, err := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			SetCapabilities(marshalRawJSON(b.Capabilities)).
			SetWorkspaceStorage(marshalRawJSON(b.WorkspaceStorage)).
			SetDefaultProfile(defaultProfile).
			SetHealth(marshalRawJSON(b.Health)).
			SetWorkloadIdentityTargets(marshalRawJSON(b.WorkloadIdentityTargets)).
			SetRuntimes(marshalRawJSON(profiles)).
			SetVersion(b.Version).
			SetHostOs(b.HostOS).
			SetUpdated(time.Now()).
			AddLockVersion(1).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if affected == 1 {
			return nil
		}
	}
	return store.ErrVersionConflict
}

// SetRuntimeBrokerCreatedByIfEmpty atomically sets created_by on a runtime
// broker, but only if it is currently empty. It is a plain conditional
// update guarded by an empty-created_by precondition, rather than the
// lock_version CAS loop UpdateRuntimeBroker uses: the only precondition that
// matters here is "still unset", not "unchanged since last read", so a
// single statement is sufficient and race-safe across concurrent
// writers/nodes.
//
// "Empty" matches both an empty string and SQL NULL: created_by is an
// Optional (not Nillable) ent field, so an unset value round-trips through
// Go as "" but may be stored as NULL — a plain CreatedByEQ("") predicate
// would silently match zero rows for NULL-backed columns and turn every
// attribution into a no-op.
func (s *ProjectStore) SetRuntimeBrokerCreatedByIfEmpty(ctx context.Context, id, createdBy string) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	affected, err := s.client.RuntimeBroker.Update().
		Where(
			runtimebroker.IDEQ(uid),
			runtimebroker.Or(runtimebroker.CreatedByIsNil(), runtimebroker.CreatedByEQ("")),
		).
		SetCreatedBy(createdBy).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return affected == 1, nil
}

// SetRuntimeBrokerAdminManaged sets admin_managed on a runtime broker as a
// compare-and-set on lock_version and returns the value it replaced.
func (s *ProjectStore) SetRuntimeBrokerAdminManaged(ctx context.Context, id string, adminManaged bool) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return false, mapError(err)
		}
		affected, err := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			SetAdminManaged(adminManaged).
			SetUpdated(time.Now()).
			AddLockVersion(1).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if affected == 1 {
			return cur.AdminManaged, nil
		}
	}
	return false, store.ErrVersionConflict
}

// gcpHostEmailUnset and the other predicates below match both an empty
// string and SQL NULL: the GCP host columns are Nillable and the source
// column predates rows written before it existed, so a plain EQ("")
// predicate would miss NULL-backed rows.
func gcpHostEmailUnset() predicate.RuntimeBroker {
	return runtimebroker.Or(runtimebroker.GcpHostServiceAccountEmailIsNil(), runtimebroker.GcpHostServiceAccountEmailEQ(""))
}

func gcpHostProjectUnset() predicate.RuntimeBroker {
	return runtimebroker.Or(runtimebroker.GcpHostProjectIDIsNil(), runtimebroker.GcpHostProjectIDEQ(""))
}

func gcpHostNotAdmin() predicate.RuntimeBroker {
	return runtimebroker.Or(runtimebroker.GcpHostSourceIsNil(), runtimebroker.GcpHostSourceNEQ(store.GCPHostSourceAdmin))
}

func gcpHostSourceUnset() predicate.RuntimeBroker {
	return runtimebroker.Or(runtimebroker.GcpHostSourceIsNil(), runtimebroker.GcpHostSourceEQ(""))
}

// setGCPHostPair adds the GCP host pair to an update: empty values clear.
func setGCPHostPair(u *ent.RuntimeBrokerUpdate, email, project string) *ent.RuntimeBrokerUpdate {
	if email != "" {
		u.SetGcpHostServiceAccountEmail(email)
	} else {
		u.ClearGcpHostServiceAccountEmail()
	}
	if project != "" {
		u.SetGcpHostProjectID(project)
	} else {
		u.ClearGcpHostProjectID()
	}
	return u
}

// SetRuntimeBrokerGCPHostIfUnset writes the GCP host pair, with source, in
// one conditional UPDATE: only while the stored email and project are both
// empty and the source is not admin. The condition is evaluated by the
// database, so a concurrent update-API write is never overwritten.
func (s *ProjectStore) SetRuntimeBrokerGCPHostIfUnset(ctx context.Context, id, email, project, source string) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	u := s.client.RuntimeBroker.Update().
		Where(runtimebroker.IDEQ(uid), gcpHostEmailUnset(), gcpHostProjectUnset(), gcpHostNotAdmin()).
		SetGcpHostSource(source).
		SetUpdated(time.Now()).
		AddLockVersion(1)
	affected, err := setGCPHostPair(u, email, project).Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return affected == 1, nil
}

// SetRuntimeBrokerGCPHostDetected writes the GCP host pair with source
// detected, in one conditional UPDATE, unless the stored source is admin.
func (s *ProjectStore) SetRuntimeBrokerGCPHostDetected(ctx context.Context, id, email, project string) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	u := s.client.RuntimeBroker.Update().
		Where(runtimebroker.IDEQ(uid), gcpHostNotAdmin()).
		SetGcpHostSource(store.GCPHostSourceDetected).
		SetUpdated(time.Now()).
		AddLockVersion(1)
	affected, err := setGCPHostPair(u, email, project).Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return affected == 1, nil
}

// gcpHostSettingOf returns the stored GCP host pair and source of b.
func gcpHostSettingOf(b *ent.RuntimeBroker) store.GCPHostSetting {
	prev := store.GCPHostSetting{Source: b.GcpHostSource}
	if b.GcpHostServiceAccountEmail != nil {
		prev.Email = *b.GcpHostServiceAccountEmail
	}
	if b.GcpHostProjectID != nil {
		prev.Project = *b.GcpHostProjectID
	}
	return prev
}

// casGCPHostWrite applies apply to the row as a compare-and-set on
// lock_version (every writer of the row advances it) and returns the GCP
// host values it replaced. A concurrent write between the read and the
// UPDATE makes the UPDATE match no row, and the loop retries with a fresh
// read, so the returned values are exactly the ones overwritten.
func (s *ProjectStore) casGCPHostWrite(ctx context.Context, id string, apply func(u *ent.RuntimeBrokerUpdate)) (store.GCPHostSetting, error) {
	prev, _, err := s.casGCPHostWriteIf(ctx, id, nil, apply)
	return prev, err
}

// casGCPHostWriteIf is casGCPHostWrite with an optional precondition on the
// stored values. cond is evaluated on each read; when it returns false the
// row is not written and the stored values are returned with applied=false.
// Because the UPDATE is conditioned on the lock_version that was read, the
// values cond accepted are the values the write replaces.
func (s *ProjectStore) casGCPHostWriteIf(ctx context.Context, id string, cond func(store.GCPHostSetting) bool, apply func(u *ent.RuntimeBrokerUpdate)) (store.GCPHostSetting, bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return store.GCPHostSetting{}, false, err
	}
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return store.GCPHostSetting{}, false, mapError(err)
		}
		stored := gcpHostSettingOf(cur)
		if cond != nil && !cond(stored) {
			return stored, false, nil
		}
		u := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			SetUpdated(time.Now()).
			AddLockVersion(1)
		apply(u)
		affected, err := u.Save(ctx)
		if err != nil {
			return store.GCPHostSetting{}, false, mapError(err)
		}
		if affected == 1 {
			return stored, true, nil
		}
	}
	return store.GCPHostSetting{}, false, store.ErrVersionConflict
}

// SetRuntimeBrokerGCPHost writes the GCP host pair unconditionally with
// source admin, as a compare-and-set on lock_version, and returns the
// values it replaced. For test fixtures and maintenance only; request paths
// use SetRuntimeBrokerGCPHostIfPrior or SetRuntimeBrokerGCPHostIfUnset.
func (s *ProjectStore) SetRuntimeBrokerGCPHost(ctx context.Context, id, email, project string) (store.GCPHostSetting, error) {
	return s.casGCPHostWrite(ctx, id, func(u *ent.RuntimeBrokerUpdate) {
		setGCPHostPair(u.SetGcpHostSource(store.GCPHostSourceAdmin), email, project)
	})
}

// SetRuntimeBrokerGCPHostIfPrior writes the GCP host pair with source admin
// only while the stored pair is priorEmail/priorProject (email compared
// ignoring letter case), in the same compare-and-set as the write.
func (s *ProjectStore) SetRuntimeBrokerGCPHostIfPrior(ctx context.Context, id, priorEmail, priorProject, email, project string) (store.GCPHostSetting, bool, error) {
	matches := func(stored store.GCPHostSetting) bool {
		return strings.EqualFold(stored.Email, priorEmail) && stored.Project == priorProject
	}
	return s.casGCPHostWriteIf(ctx, id, matches, func(u *ent.RuntimeBrokerUpdate) {
		setGCPHostPair(u.SetGcpHostSource(store.GCPHostSourceAdmin), email, project)
	})
}

// SetRuntimeBrokerGCPHostSource sets only the GCP host source, as a
// compare-and-set on lock_version, and returns the values it replaced.
func (s *ProjectStore) SetRuntimeBrokerGCPHostSource(ctx context.Context, id, source string) (store.GCPHostSetting, error) {
	return s.casGCPHostWrite(ctx, id, func(u *ent.RuntimeBrokerUpdate) {
		u.SetGcpHostSource(source)
	})
}

// RecordRuntimeBrokerHostObservation stores the latest host identity
// observation. It writes only the host_identity_* columns.
func (s *ProjectStore) RecordRuntimeBrokerHostObservation(ctx context.Context, id string, obs store.HostIdentityObservation) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	at := obs.ObservedAt
	if at.IsZero() {
		at = time.Now()
	}
	u := s.client.RuntimeBroker.Update().
		Where(runtimebroker.IDEQ(uid)).
		SetHostIdentityObservation(obs.Outcome).
		SetHostIdentityObservedAt(at)
	if obs.Email != "" {
		u.SetHostIdentityObservedEmail(strings.ToLower(obs.Email))
	} else {
		u.ClearHostIdentityObservedEmail()
	}
	affected, err := u.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		return store.ErrNotFound
	}
	return nil
}

// DeleteRuntimeBroker removes a runtime broker by ID. runtime_brokers has no
// edge to broker_settings (design.md §5.1), so the settings row, if any, is
// deleted explicitly rather than relying on an FK cascade
// (ptone/scion#2061 P2, AC-P2-4). Both deletes run in one transaction so a
// failure partway through never orphans a settings row for an ID that no
// longer has a broker (ptone/scion#2061 P2 review round 1, F10).
//
// The broker's HMAC secret and any unconsumed join token (broker_secrets and
// broker_join_tokens, keyed by the broker ID with no FK) are deleted in the
// same transaction: once the row is gone, no credential for its ID is left
// that a later row with the same ID could inherit.
func (s *ProjectStore) DeleteRuntimeBroker(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("delete runtime broker: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.RuntimeBroker.DeleteOneID(uid).Exec(ctx); err != nil {
		return mapError(err)
	}
	// Key off uid.String() (the canonical form), not the raw id parameter:
	// PutBrokerSettings/GetBrokerSettings always store/read under the
	// canonical broker ID (pkg/hub/broker_settings_handlers.go), so
	// deleting by the raw, possibly non-canonical id here would silently
	// miss the row for any caller that used an uppercase/braced/urn UUID
	// form (AC-P2-4, ptone/scion#2061 P2 review round 2, R3).
	if _, err := tx.BrokerSetting.Delete().Where(brokersetting.BrokerIDEQ(uid.String())).Exec(ctx); err != nil {
		return fmt.Errorf("delete runtime broker: delete broker settings: %w", err)
	}
	// broker_target_inventory has no FK to runtime_brokers either.
	if _, err := tx.BrokerTargetInventory.Delete().Where(brokertargetinventory.BrokerIDEQ(uid.String())).Exec(ctx); err != nil {
		return fmt.Errorf("delete runtime broker: delete target inventory: %w", err)
	}
	if _, err := tx.BrokerSecret.Delete().Where(brokersecret.IDEQ(uid)).Exec(ctx); err != nil {
		return fmt.Errorf("delete runtime broker: delete broker secret: %w", err)
	}
	if _, err := tx.BrokerJoinToken.Delete().Where(brokerjointoken.IDEQ(uid)).Exec(ctx); err != nil {
		return fmt.Errorf("delete runtime broker: delete join token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete runtime broker: commit: %w", err)
	}
	return nil
}

// ListRuntimeBrokers returns runtime brokers matching the filter criteria.
func (s *ProjectStore) ListRuntimeBrokers(ctx context.Context, filter store.RuntimeBrokerFilter, opts store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
	query := s.client.RuntimeBroker.Query()

	if filter.Status != "" {
		query.Where(runtimebroker.StatusEQ(filter.Status))
	}
	if filter.ProjectID != "" {
		projectUID, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		brokerIDStrs, err := s.client.ProjectContributor.Query().
			Where(projectcontributor.ProjectIDEQ(projectUID)).
			Select(projectcontributor.FieldBrokerID).
			Strings(ctx)
		if err != nil {
			return nil, err
		}
		brokerIDs, err := parseUUIDs(brokerIDStrs)
		if err != nil {
			return nil, err
		}
		// A broker provides for a project if it is an explicit contributor OR it
		// is configured to auto-provide for all projects.
		if len(brokerIDs) > 0 {
			query.Where(runtimebroker.Or(
				runtimebroker.IDIn(brokerIDs...),
				runtimebroker.AutoProvide(true),
			))
		} else {
			query.Where(runtimebroker.AutoProvide(true))
		}
	}
	if filter.Name != "" {
		query.Where(runtimebroker.NameEqualFold(filter.Name))
	}
	if filter.AutoProvide != nil {
		query.Where(runtimebroker.AutoProvide(*filter.AutoProvide))
	}

	totalCount, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}

	// Keyset pagination, mirroring ListProjects exactly (Order DESC on
	// (created, id), Limit(limit+1), trim and derive NextCursor from the
	// last row on overflow). Without this, opts.Cursor was silently
	// ignored and NextCursor was never set: any caller that paginates
	// through more than one page only ever sees the first `limit` newest
	// brokers and then stops, believing the list is exhausted. Ordering
	// stays DESC so every caller's first page is unchanged: the only
	// caller that forwards a client cursor is the runtime-brokers list API
	// (listOptionsFromQuery), where it previously had no effect — a
	// client-supplied cursor is now honored there instead of being
	// silently dropped, and its first page (no cursor) is unchanged apart
	// from the id tiebreak on rows sharing a Created timestamp.
	if opts.Cursor != "" {
		cursorCreated, cursorID, err := decodeListCursor(opts.Cursor, opts.CursorBinding)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		query.Where(runtimeBrokerBeforeCursor(cursorCreated, cursorID))
	}

	rows, err := query.
		Order(ent.Desc(runtimebroker.FieldCreated), ent.Desc(runtimebroker.FieldID)).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]store.RuntimeBroker, 0, len(rows))
	for _, b := range rows {
		items = append(items, *entBrokerToStore(b))
	}

	result := &store.ListResult[store.RuntimeBroker]{TotalCount: totalCount}
	if len(items) > limit {
		result.Items = items[:limit]
		last := result.Items[len(result.Items)-1]
		result.NextCursor = encodeListCursor(last.Created, last.ID, opts.CursorBinding)
	} else {
		result.Items = items
	}
	return result, nil
}

// runtimeBrokerBeforeCursor returns a predicate for keyset pagination after
// the given cursor, mirroring projectBeforeCursor/templateBeforeCursor.
func runtimeBrokerBeforeCursor(cursorCreated time.Time, cursorID uuid.UUID) predicate.RuntimeBroker {
	return keysetBeforeCursor(runtimebroker.FieldCreated, runtimebroker.FieldID, cursorCreated, cursorID)
}

// FindEmbeddedBroker returns the single embedded broker if exactly one exists,
// or nil if zero or multiple embedded brokers are found. "Embedded" means the
// broker's labels JSON contains {"scion.io/broker-role": "embedded"}.
// Used to recover the legacy broker ID from the DB when settings are lost, so
// only legacy rows (no stored runtime target) are candidates: a flat Runtime
// Broker row is never recovered as the legacy identity. Only Hub-managed rows
// (no recorded owner) are candidates.
func (s *ProjectStore) FindEmbeddedBroker(ctx context.Context) (*store.RuntimeBroker, error) {
	brokers, err := s.client.RuntimeBroker.Query().
		Where(
			brokerLabelContains(store.BrokerRoleLabel, store.BrokerRoleEmbedded),
			runtimebroker.RuntimeTargetIDIsNil(),
			runtimebroker.Or(runtimebroker.CreatedByIsNil(), runtimebroker.CreatedByEQ("")),
		).
		Limit(2). // Only need to know if there's exactly one
		All(ctx)
	if err != nil {
		return nil, err
	}
	if len(brokers) != 1 {
		return nil, nil // Zero or ambiguous — caller should generate a new ID
	}
	return entBrokerToStore(brokers[0]), nil
}

// brokerLabelContains returns an Ent predicate restricting results to runtime
// brokers whose `labels` JSON object contains the given key-value pair.
// This is the RuntimeBroker equivalent of the agent labelContains in dialect.go.
func brokerLabelContains(key, value string) predicate.RuntimeBroker {
	return func(s *entsql.Selector) {
		col := s.C(runtimebroker.FieldLabels)
		switch s.Dialect() {
		case dialect.Postgres:
			s.Where(entsql.P(func(b *entsql.Builder) {
				b.WriteString(col).
					WriteString(" @> ").
					Arg(fmt.Sprintf(`{%q:%q}`, key, value)).
					WriteString("::jsonb")
			}))
		default: // SQLite
			s.Where(entsql.P(func(b *entsql.Builder) {
				escapedKey := strings.ReplaceAll(key, `"`, `\"`)
				b.WriteString("json_extract(").
					WriteString(col).
					WriteString(", ").
					Arg(fmt.Sprintf(`$."%s"`, escapedKey)).
					WriteString(") = ").
					Arg(value)
			}))
		}
	}
}

// UpdateRuntimeBrokerHeartbeat updates the broker's status and last-heartbeat
// timestamp. It uses the same version-CAS loop as UpdateRuntimeBroker so that a
// high-frequency heartbeat cannot lose an interleaved write; the bump on
// lock_version serializes concurrent heartbeats on both SQLite and Postgres.
func (s *ProjectStore) UpdateRuntimeBrokerHeartbeat(ctx context.Context, id string, status string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}

	now := time.Now()
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		upd := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			SetStatus(status).
			SetLastHeartbeat(now).
			SetUpdated(now).
			AddLockVersion(1)
		switch status {
		case store.BrokerStatusOnline:
			upd.SetConnectionState("connected")
		case store.BrokerStatusOffline:
			upd.SetConnectionState("disconnected")
		}
		affected, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if affected == 1 {
			return nil
		}
	}
	return store.ErrVersionConflict
}

// ClaimRuntimeBrokerConnection records this hub instance as the owner of the
// broker's live control-channel socket. The newest connection wins
// (unconditional claim — mirrors a fresh socket replacing an old one): it sets
// the affinity columns and, in the same CAS write, bumps status to online and
// refreshes last_heartbeat. Uses the lock_version optimistic-concurrency loop,
// like UpdateRuntimeBrokerHeartbeat.
func (s *ProjectStore) ClaimRuntimeBrokerConnection(ctx context.Context, brokerID, hubInstanceID, sessionID string) error {
	uid, err := parseUUID(brokerID)
	if err != nil {
		return err
	}

	now := time.Now()
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		affected, err := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			SetConnectedHubID(hubInstanceID).
			SetConnectedSessionID(sessionID).
			SetConnectedAt(now).
			SetStatus(store.BrokerStatusOnline).
			SetConnectionState("connected").
			SetLastHeartbeat(now).
			SetUpdated(now).
			AddLockVersion(1).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if affected == 1 {
			return nil
		}
	}
	return store.ErrVersionConflict
}

// ReleaseRuntimeBrokerConnection clears the broker's affinity ONLY IF it still
// names (hubInstanceID, sessionID) — a compare-and-clear that fixes the
// disconnect-race: a delayed disconnect from a stale owner/session must not
// clobber a live owner. Returns cleared=true when this caller owned the
// affinity and it was cleared; cleared=false (no-op) when affinity has already
// moved (or was already clear). Does not change status — the caller decides
// whether to stamp offline based on cleared.
func (s *ProjectStore) ReleaseRuntimeBrokerConnection(ctx context.Context, brokerID, hubInstanceID, sessionID string) (bool, error) {
	uid, err := parseUUID(brokerID)
	if err != nil {
		return false, err
	}

	now := time.Now()
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return false, mapError(err)
		}
		// Compare: only clear if affinity still names this exact (hub, session).
		if cur.ConnectedHubID == nil || *cur.ConnectedHubID != hubInstanceID ||
			cur.ConnectedSessionID == nil || *cur.ConnectedSessionID != sessionID {
			return false, nil
		}
		affected, err := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			ClearConnectedHubID().
			ClearConnectedSessionID().
			ClearConnectedAt().
			SetUpdated(now).
			AddLockVersion(1).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if affected == 1 {
			return true, nil
		}
		// affected==0: lock_version moved under us; re-read and re-evaluate the
		// compare on the next iteration (affinity may have moved away).
	}
	return false, store.ErrVersionConflict
}

// ReleaseAndMarkBrokerOffline atomically clears broker affinity AND stamps
// status=offline in a single CAS write, ONLY IF affinity still names
// (hubInstanceID, sessionID). This eliminates the TOCTOU race between a
// separate release and a separate offline stamp: if a concurrent reconnect
// has already claimed the broker with a new session, the compare fails and
// this is a no-op — the new connection's online status is not clobbered.
func (s *ProjectStore) ReleaseAndMarkBrokerOffline(ctx context.Context, brokerID, hubInstanceID, sessionID string) (bool, error) {
	uid, err := parseUUID(brokerID)
	if err != nil {
		return false, err
	}

	now := time.Now()
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur, err := s.client.RuntimeBroker.Get(ctx, uid)
		if err != nil {
			return false, mapError(err)
		}
		if cur.ConnectedHubID == nil || *cur.ConnectedHubID != hubInstanceID ||
			cur.ConnectedSessionID == nil || *cur.ConnectedSessionID != sessionID {
			return false, nil
		}
		affected, err := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			ClearConnectedHubID().
			ClearConnectedSessionID().
			ClearConnectedAt().
			SetStatus(store.BrokerStatusOffline).
			SetConnectionState("disconnected").
			SetLastHeartbeat(now).
			SetUpdated(now).
			AddLockVersion(1).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if affected == 1 {
			return true, nil
		}
	}
	return false, store.ErrVersionConflict
}

// MarkBrokerOffline sets a broker's status to offline and marks its project
// contributor records offline atomically. Used during startup repair to ensure
// stale broker records that were never properly shut down are explicitly marked
// offline. Uses the version-CAS loop for safe concurrency.
// Returns ErrNotFound if the broker doesn't exist.
func (s *ProjectStore) MarkBrokerOffline(ctx context.Context, brokerID string) error {
	uid, err := parseUUID(brokerID)
	if err != nil {
		return err
	}

	now := time.Now()
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		done, err := s.markBrokerOfflineAttempt(ctx, uid, now)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
	return store.ErrVersionConflict
}

func (s *ProjectStore) markBrokerOfflineAttempt(ctx context.Context, uid uuid.UUID, now time.Time) (bool, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		if !errors.Is(err, ent.ErrTxStarted) {
			return false, mapError(err)
		}
		// Already inside store.WithTx: run on the caller's transaction.
		return markBrokerOfflineOnClient(ctx, s.client, uid, now)
	}
	defer func() { _ = tx.Rollback() }()
	done, err := markBrokerOfflineOnClient(ctx, tx.Client(), uid, now)
	if err != nil || !done {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, mapError(err)
	}
	return true, nil
}

func markBrokerOfflineOnClient(ctx context.Context, client *ent.Client, uid uuid.UUID, now time.Time) (bool, error) {
	cur, err := client.RuntimeBroker.Get(ctx, uid)
	if err != nil {
		return false, mapError(err)
	}
	alreadyOffline := cur.Status == store.BrokerStatusOffline && cur.ConnectionState == "disconnected" &&
		cur.ConnectedHubID == nil && cur.ConnectedSessionID == nil && cur.ConnectedAt == nil
	if !alreadyOffline {
		affected, err := client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(uid), runtimebroker.LockVersionEQ(cur.LockVersion)).
			SetStatus(store.BrokerStatusOffline).
			SetConnectionState("disconnected").
			ClearConnectedHubID().
			ClearConnectedSessionID().
			ClearConnectedAt().
			SetUpdated(now).
			AddLockVersion(1).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if affected != 1 {
			return false, nil
		}
	}
	if _, err := client.ProjectContributor.Update().
		Where(
			projectcontributor.BrokerIDEQ(uid),
			projectcontributor.StatusNEQ(store.BrokerStatusOffline),
		).
		SetStatus(store.BrokerStatusOffline).
		SetLastSeen(now).
		Save(ctx); err != nil {
		return false, mapError(err)
	}
	return true, nil
}

// ReapStaleBrokerAffinity clears affinity (connected_hub_id/connected_session_id/
// connected_at) for brokers that still claim affinity but whose last_heartbeat
// is older than staleBefore. Does not change broker status.
func (s *ProjectStore) ReapStaleBrokerAffinity(ctx context.Context, staleBefore time.Time) (int, error) {
	affected, err := s.client.RuntimeBroker.Update().
		Where(
			runtimebroker.ConnectedHubIDNotNil(),
			runtimebroker.LastHeartbeatLT(staleBefore),
		).
		ClearConnectedHubID().
		ClearConnectedSessionID().
		ClearConnectedAt().
		SetUpdated(time.Now()).
		Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return affected, nil
}

// MarkStaleBrokersOffline sets status=offline for brokers whose last_heartbeat
// is older than threshold and whose status is not already offline. Returns the
// IDs of affected brokers so the caller can publish SSE events.
func (s *ProjectStore) MarkStaleBrokersOffline(ctx context.Context, threshold time.Time) ([]string, error) {
	// Find candidate brokers — not offline, heartbeat older than threshold.
	candidates, err := s.client.RuntimeBroker.Query().
		Where(
			runtimebroker.StatusNEQ(store.BrokerStatusOffline),
			runtimebroker.LastHeartbeatLT(threshold),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	now := time.Now()
	var ids []string
	for _, b := range candidates {
		affected, err := s.client.RuntimeBroker.Update().
			Where(runtimebroker.IDEQ(b.ID), runtimebroker.LockVersionEQ(b.LockVersion)).
			SetStatus(store.BrokerStatusOffline).
			SetConnectionState("disconnected").
			ClearConnectedHubID().
			ClearConnectedSessionID().
			ClearConnectedAt().
			SetUpdated(now).
			AddLockVersion(1).
			Save(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if affected == 1 {
			ids = append(ids, b.ID.String())
			// Mirror the WebSocket disconnect handler: mark this broker's
			// project contributor records offline so populateProjectComputed
			// reports correct active-broker counts.
			_, err = s.client.ProjectContributor.Update().
				Where(projectcontributor.BrokerIDEQ(b.ID)).
				SetStatus(store.BrokerStatusOffline).
				SetLastSeen(now).
				Save(ctx)
			if err != nil {
				return nil, mapError(err)
			}
		}
		// affected==0 means another writer raced us — skip this broker.
	}
	return ids, nil
}

// =============================================================================
// ProjectProvider (project_contributors) operations
// =============================================================================

// entContributorToStore converts an Ent ProjectContributor to a store model.
func entContributorToStore(c *ent.ProjectContributor) store.ProjectProvider {
	pp := store.ProjectProvider{
		ProjectID:  c.ProjectID.String(),
		BrokerID:   c.BrokerID.String(),
		BrokerName: c.BrokerName,
		LocalPath:  c.LocalPath,
		Status:     c.Status,
		LinkedBy:   c.LinkedBy,
	}
	if c.LastSeen != nil {
		pp.LastSeen = *c.LastSeen
	}
	if c.LinkedAt != nil {
		pp.LinkedAt = *c.LinkedAt
	}
	return pp
}

// AddProjectProvider adds (or replaces) a broker as a provider to a project.
// Mirrors the legacy INSERT OR REPLACE via Ent's OnConflict upsert keyed on the
// (project_id, broker_id) unique index.
func (s *ProjectStore) AddProjectProvider(ctx context.Context, provider *store.ProjectProvider) error {
	projectUID, err := parseUUID(provider.ProjectID)
	if err != nil {
		return err
	}
	brokerUID, err := parseUUID(provider.BrokerID)
	if err != nil {
		return err
	}

	if provider.LinkedAt.IsZero() && provider.LinkedBy != "" {
		provider.LinkedAt = time.Now()
	}

	status := provider.Status
	if status == "" {
		status = store.BrokerStatusOffline
	}

	create := s.client.ProjectContributor.Create().
		SetProjectID(projectUID).
		SetBrokerID(brokerUID).
		SetBrokerName(provider.BrokerName).
		SetLocalPath(provider.LocalPath).
		SetStatus(status)
	if !provider.LastSeen.IsZero() {
		create.SetLastSeen(provider.LastSeen)
	}
	if provider.LinkedBy != "" {
		create.SetLinkedBy(provider.LinkedBy)
	}
	if !provider.LinkedAt.IsZero() {
		create.SetLinkedAt(provider.LinkedAt)
	}

	return create.
		OnConflictColumns(projectcontributor.FieldProjectID, projectcontributor.FieldBrokerID).
		UpdateNewValues().
		Exec(ctx)
}

// RemoveProjectProvider removes a broker from a project's providers.
func (s *ProjectStore) RemoveProjectProvider(ctx context.Context, projectID, brokerID string) error {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return err
	}
	brokerUID, err := parseUUID(brokerID)
	if err != nil {
		return err
	}
	n, err := s.client.ProjectContributor.Delete().
		Where(
			projectcontributor.ProjectIDEQ(projectUID),
			projectcontributor.BrokerIDEQ(brokerUID),
		).Exec(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// GetProjectProvider returns a specific provider by project and broker ID.
func (s *ProjectStore) GetProjectProvider(ctx context.Context, projectID, brokerID string) (*store.ProjectProvider, error) {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	brokerUID, err := parseUUID(brokerID)
	if err != nil {
		return nil, err
	}
	c, err := s.client.ProjectContributor.Query().
		Where(
			projectcontributor.ProjectIDEQ(projectUID),
			projectcontributor.BrokerIDEQ(brokerUID),
		).Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	pp := entContributorToStore(c)
	return &pp, nil
}

// GetProjectProviders returns all providers for a project.
func (s *ProjectStore) GetProjectProviders(ctx context.Context, projectID string) ([]store.ProjectProvider, error) {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.ProjectContributor.Query().
		Where(projectcontributor.ProjectIDEQ(projectUID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	providers := make([]store.ProjectProvider, 0, len(rows))
	for _, c := range rows {
		providers = append(providers, entContributorToStore(c))
	}
	return providers, nil
}

// GetBrokerProjects returns all projects a broker provides for.
func (s *ProjectStore) GetBrokerProjects(ctx context.Context, brokerID string) ([]store.ProjectProvider, error) {
	brokerUID, err := parseUUID(brokerID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.ProjectContributor.Query().
		Where(projectcontributor.BrokerIDEQ(brokerUID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	providers := make([]store.ProjectProvider, 0, len(rows))
	for _, c := range rows {
		providers = append(providers, entContributorToStore(c))
	}
	return providers, nil
}

// UpdateProviderStatus updates a provider's status and last-seen timestamp.
func (s *ProjectStore) UpdateProviderStatus(ctx context.Context, projectID, brokerID, status string) error {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return err
	}
	brokerUID, err := parseUUID(brokerID)
	if err != nil {
		return err
	}
	n, err := s.client.ProjectContributor.Update().
		Where(
			projectcontributor.ProjectIDEQ(projectUID),
			projectcontributor.BrokerIDEQ(brokerUID),
		).
		SetStatus(status).
		SetLastSeen(time.Now()).
		Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// =============================================================================
// ProjectSyncState (project_sync_state) operations
// =============================================================================

// entSyncStateToStore converts an Ent ProjectSyncState to a store model.
func entSyncStateToStore(s *ent.ProjectSyncState) *store.ProjectSyncState {
	state := &store.ProjectSyncState{
		ProjectID:     s.ProjectID.String(),
		BrokerID:      s.BrokerID,
		LastCommitSHA: s.LastCommitSha,
		FileCount:     s.FileCount,
		TotalBytes:    s.TotalBytes,
	}
	if s.LastSyncTime != nil {
		state.LastSyncTime = s.LastSyncTime
	}
	return state
}

// UpsertProjectSyncState creates or updates sync state for a project (optionally
// per broker). Mirrors the legacy ON CONFLICT(project_id, broker_id) upsert.
func (s *ProjectStore) UpsertProjectSyncState(ctx context.Context, state *store.ProjectSyncState) error {
	projectUID, err := parseUUID(state.ProjectID)
	if err != nil {
		return err
	}

	create := s.client.ProjectSyncState.Create().
		SetProjectID(projectUID).
		SetBrokerID(state.BrokerID).
		SetLastCommitSha(state.LastCommitSHA).
		SetFileCount(state.FileCount).
		SetTotalBytes(state.TotalBytes)
	if state.LastSyncTime != nil {
		create.SetLastSyncTime(*state.LastSyncTime)
	}

	return create.
		OnConflictColumns(projectsyncstate.FieldProjectID, projectsyncstate.FieldBrokerID).
		UpdateNewValues().
		Exec(ctx)
}

// GetProjectSyncState retrieves sync state for a project and optional broker.
func (s *ProjectStore) GetProjectSyncState(ctx context.Context, projectID, brokerID string) (*store.ProjectSyncState, error) {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.ProjectSyncState.Query().
		Where(
			projectsyncstate.ProjectIDEQ(projectUID),
			projectsyncstate.BrokerIDEQ(brokerID),
		).Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entSyncStateToStore(row), nil
}

// ListProjectSyncStates returns all sync states for a project, ordered by broker.
func (s *ProjectStore) ListProjectSyncStates(ctx context.Context, projectID string) ([]store.ProjectSyncState, error) {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.ProjectSyncState.Query().
		Where(projectsyncstate.ProjectIDEQ(projectUID)).
		Order(ent.Asc(projectsyncstate.FieldBrokerID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	states := make([]store.ProjectSyncState, 0, len(rows))
	for _, row := range rows {
		states = append(states, *entSyncStateToStore(row))
	}
	return states, nil
}

// DeleteProjectProvidersByProject removes all provider relationships for a project.
func (s *ProjectStore) DeleteProjectProvidersByProject(ctx context.Context, projectID string) (int, error) {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return 0, err
	}
	n, err := s.client.ProjectContributor.Delete().
		Where(projectcontributor.ProjectIDEQ(projectUID)).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteProjectSyncStatesByProject removes all sync states for a project.
func (s *ProjectStore) DeleteProjectSyncStatesByProject(ctx context.Context, projectID string) (int, error) {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return 0, err
	}
	n, err := s.client.ProjectSyncState.Delete().
		Where(projectsyncstate.ProjectIDEQ(projectUID)).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteProjectSyncState removes sync state for a project and optional broker.
func (s *ProjectStore) DeleteProjectSyncState(ctx context.Context, projectID, brokerID string) error {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return err
	}
	n, err := s.client.ProjectSyncState.Delete().
		Where(
			projectsyncstate.ProjectIDEQ(projectUID),
			projectsyncstate.BrokerIDEQ(brokerID),
		).Exec(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}
