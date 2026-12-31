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

// Package secret provides the SecretBackend abstraction layer for secret storage.
// It sits between Hub handlers/dispatcher and the underlying secret storage,
// enabling pluggable backends (local SQLite, GCP Secret Manager, etc.).
package secret

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// ErrNoSecretBackend is returned when a secret operation is attempted but no
// secret backend has been initialized (e.g., the hub was started without a
// database or secret storage). Handlers translate this to HTTP 501.
var ErrNoSecretBackend = errors.New("no secret backend is configured; set SCION_SERVER_SECRETS_BACKEND to \"local\" or \"gcpsm\"")

// ErrVersionConflict is matched by errors.Is when SetIfVersion fails because
// the stored secret's Version does not equal expectedVersion.
var ErrVersionConflict = errors.New("secret version conflict")

// VersionConflictError is returned by SetIfVersion when the stored secret's
// Version no longer matches expectedVersion.
type VersionConflictError struct {
	CurrentVersion int
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("secret version conflict (current version %d)", e.CurrentVersion)
}

func (e *VersionConflictError) Unwrap() error {
	return ErrVersionConflict
}

// PermissionError indicates that a secret backend operation failed due to
// insufficient permissions (e.g., the Hub service account lacks a required
// Secret Manager permission). Handlers should translate this to HTTP 403.
type PermissionError struct {
	Operation string // e.g., "create secret", "access secret version"
	Err       error  // the underlying error

	// HubPrefix and ProjectID, when set, let Error() suggest a least-privilege,
	// hub-scoped conditioned IAM grant instead of only the broad project-wide
	// role (ptone/scion#2152). Both are best-effort: GCPBackend fills them in
	// from what it already knows (its own hub prefix and configured project
	// ID), so the hint is only omitted if the backend construction path
	// somehow left them unset.
	HubPrefix string
	ProjectID string
	// Hint, when non-empty, replaces the default IAM grant suggestion.
	// Used for project-scoped operations (such as "list secrets") that
	// cannot be satisfied by a hub-prefixed resource condition and must
	// not suggest granting project-wide Secret Manager roles.
	Hint string
}

func (e *PermissionError) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("failed to %s: %s", e.Operation, e.Hint)
	}
	msg := fmt.Sprintf("failed to %s: the Hub service account lacks the required Secret Manager permission. "+
		"Grant roles/secretmanager.admin to the Hub Runner service account", e.Operation)
	if e.HubPrefix != "" {
		// PROJECT_NUMBER (not the project ID) is required by the condition
		// syntax; we only know the project ID here, so the hint names it
		// separately rather than substituting it into the resource path.
		msg += fmt.Sprintf(". In a GCP project shared by multiple hubs, prefer a conditioned grant scoped to this "+
			"hub's own secrets over a project-wide grant: resource.name.startsWith(\"projects/<PROJECT_NUMBER>/secrets/%s\")"+
			" (PROJECT_NUMBER, not the project ID%s)",
			e.HubPrefix, projectIDHint(e.ProjectID))
	}
	return msg
}

// projectIDHint formats an optional " for <projectID>, run `gcloud projects
// describe <projectID> --format='value(projectNumber)'` to find it" clause.
func projectIDHint(projectID string) string {
	if projectID == "" {
		return ""
	}
	return fmt.Sprintf(" — for %s, run `gcloud projects describe %s --format='value(projectNumber)'` to find it", projectID, projectID)
}

func (e *PermissionError) Unwrap() error {
	return e.Err
}

// Secret type constants define how a secret is projected into the agent container.
const (
	TypeEnvironment = "environment" // Injected as environment variable (default)
	TypeFile        = "file"        // Written to a file at the specified Target path
	TypeOnDemand    = "on_demand"   // Never injected at start; read explicitly by agents via CLI/runtime API
)

// Scope constants define the visibility of a secret.
const (
	ScopeUser          = "user"
	ScopeProject       = "project"
	ScopeRuntimeBroker = "runtime_broker"
	ScopeAgent         = "agent"
)

// Filter specifies criteria for listing secrets.
type Filter struct {
	Scope   string // Required: user, project, runtime_broker
	ScopeID string // Required: ID of the scoped entity
	Type    string // Optional: filter by secret type (environment, variable, file)
	Name    string // Optional: filter by specific key name
}

// SecretMeta holds secret metadata without the secret value.
type SecretMeta struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`    // Secret key name (e.g., "API_KEY")
	SecretType       string    `json:"type"`    // environment, variable, file
	Target           string    `json:"target"`  // Projection target
	Scope            string    `json:"scope"`   // user, project, runtime_broker
	ScopeID          string    `json:"scopeId"` // ID of the scoped entity
	Description      string    `json:"description,omitempty"`
	InjectionMode    string    `json:"injectionMode,omitempty"`    // "always" or "as_needed"
	SecretRef        string    `json:"secretRef,omitempty"`        // External reference (e.g., GCP SM resource path)
	AllowProgeny     bool      `json:"allowProgeny,omitempty"`     // Allow creator's progeny agents to access (user scope only)
	AllowAuthRefresh bool      `json:"allowAuthRefresh,omitempty"` // Layer 2 key-scoped CAS auth-refresh write-back opt-in (default: false)
	Version          int       `json:"version"`
	BackendVersion   string    `json:"-"` // Backend-specific version resource created by Set (e.g. GCP SM version path)
	Created          time.Time `json:"created"`
	Updated          time.Time `json:"updated"`
	CreatedBy        string    `json:"createdBy,omitempty"`
	UpdatedBy        string    `json:"updatedBy,omitempty"`
}

// SecretWithValue embeds SecretMeta and adds the plaintext secret value.
type SecretWithValue struct {
	SecretMeta
	Value string `json:"-"` // Never serialized
}

// UpdateMetaInput contains fields for a metadata-only secret update.
// Only non-zero fields are updated. The secret value is never touched.
type UpdateMetaInput struct {
	Name             string
	Scope            string
	ScopeID          string
	Description      *string // pointer to distinguish "" (clear) from nil (no change)
	InjectionMode    string  // "" means no change
	SecretType       string  // "" means no change
	Target           string  // "" means no change
	AllowProgeny     *bool   // pointer to distinguish false from nil
	AllowAuthRefresh *bool   // pointer to distinguish false from nil
	UpdatedBy        string
}

// SetSecretInput provides the data needed to create or update a secret.
type SetSecretInput struct {
	Name          string // Secret key name
	Value         string // Plaintext secret value
	SecretType    string // environment, variable, file
	Target        string // Projection target
	Scope         string // user, project, runtime_broker, agent
	ScopeID       string // ID of the scoped entity
	Description   string // Optional description
	InjectionMode string // "always" or "as_needed"
	AllowProgeny  bool   // Allow creator's progeny agents to access (user scope only)
	CreatedBy     string // User ID of creator (for new secrets)
	UpdatedBy     string // User ID of updater
	UserEmail     string // Email of the user (for labeling user-scoped secrets)
	ProjectID     string // Project ID (for labeling agent-scoped secrets)
}

// ResolveOpts provides additional context for secret resolution.
type ResolveOpts struct {
	// AgentID, when non-empty, includes agent-scoped secrets for this agent
	// at the highest scope precedence (above user). When empty, agent-scoped
	// secrets are not queried and resolution behavior is unchanged.
	AgentID string

	// AgentAncestry is the ordered ancestor chain from the agent's token.
	// When present, secrets marked allowProgeny whose creator appears
	// in this chain are included in the result.
	AgentAncestry []string

	// AuthzCheck is called for each progeny-candidate secret to verify
	// access via the policy engine. If nil, progeny secrets are not included.
	// Returns true if access is allowed.
	AuthzCheck func(secret SecretMeta) bool

	// UserScopeCheck, when non-nil, is called for each user-scope secret
	// of the userID scope (the owner path, not the progeny path) before its
	// value is read. A secret it rejects is skipped, so a lower-scope secret
	// with the same key stays in effect. If nil, no such check is made.
	UserScopeCheck func(secret SecretMeta) bool

	// DropReservedFileTargets, when true (hosted mode), skips non-hub-scope
	// file secrets whose target resolves to a hub-only reserved file path
	// (IsReservedFileTarget) before value lookup, merging, and target
	// deduplication, so a pre-existing non-hub row can neither be delivered
	// nor shadow/displace the hub-scope scion-telemetry-gcp-credentials secret.
	// If OnReservedFileTargetSkipped is non-nil, it is called for each skipped
	// secret metadata record.
	DropReservedFileTargets     bool
	OnReservedFileTargetSkipped func(secret SecretMeta)
}

// ErrValueAccess matches (errors.Is) an error for a value the backend's
// external secret store (GCP Secret Manager) could not return, other than not
// found. GCPBackend.Resolve fails closed with an error matching ErrValueAccess;
// a caller that selects through FetchValues sees it per item in FetchResult.Err.
var ErrValueAccess = errors.New("secret value could not be read from the external secret store")

// FetchResult holds the outcome of fetching one secret's value by its
// recorded metadata. Value is meaningful only when Err is nil; a failed item
// always carries an empty Value, never a partially-successful one. It is
// returned by LocalBackend.FetchValues and GCPBackend.FetchValues (see their
// doc comments for the shared contract).
type FetchResult struct {
	Value string
	// Ref is the external reference the value was read from, in the form
	// Resolve reports as SecretMeta.SecretRef for the same record, so a
	// caller that delivers fetched values hands brokers the same reference
	// Resolve did. On the GCP backend it is the Secret Manager resource path
	// (projects/<project>/secrets/<name>, never the stored "gcpsm:" form),
	// including the computed name for a record with no stored gcpsm ref; on
	// the local backend it is the record's stored ref (normally empty).
	// Empty when Err is set.
	Ref string
	// Err is store.ErrNotFound for a record deleted, replaced or
	// reclassified since its metadata was recorded; a *ResolveDecryptError
	// (errors.Is ErrResolveDecrypt) for a stored value that cannot be
	// decrypted; an error matching ErrValueAccess for an external secret
	// store read failure; otherwise the store read error.
	Err error
}

// SecretBackend defines the interface for secret storage operations.
// Implementations include local (wrapping store.SecretStore) and GCP Secret Manager.
type SecretBackend interface {
	// Get retrieves a secret including its value, keyed by name/scope/scopeId
	// rather than a specific recorded metadata version. It exists for the
	// fixed set of hub-internal callers that read a value directly, outside
	// the material-selection flow: hub infrastructure secrets (signing keys,
	// OIDC keys), hub-side git clone credentials that
	// are never delivered to an agent, and the agent material paths that
	// have not yet switched to FetchValues. On the GCP backend, when no Hub
	// database record exists, Get still falls back to a Secret Manager
	// lookup by a computed name, to recover from a database reset; that
	// fallback is exactly what FetchValues does not do for a *missing*
	// record. Anything selected for delivery to an agent should use
	// FetchValues, which resolves a specific recorded metadata version and
	// never falls back to a by-name lookup when the record is missing or
	// mismatched (a matched GCP record with no stored ref is read by its
	// hub-prefixed computed name; see GCPBackend.FetchValues).
	//
	// A new caller must be written using one of the receiver names
	// TestSecretBackendGet_CallersAreHubInternal (backend_test.go) matches —
	// secretBackend, sb or Backend — or that drift guard must be updated to
	// see it; it is a name-based regex scan, not a type-aware one.
	Get(ctx context.Context, name, scope, scopeID string) (*SecretWithValue, error)

	// FetchValues returns values for exactly the given metadata records,
	// matched by ID, Version, AllowProgeny, CreatedBy and SecretType, keyed
	// by each record's ID in the returned map. There is no fallback for a
	// missing or mismatched record: a record that is no longer in the
	// store, or whose current ID, Version, AllowProgeny, CreatedBy or
	// SecretType no longer matches the recorded metadata, is reported as
	// store.ErrNotFound for that item.
	// The extra AllowProgeny/CreatedBy/SecretType comparison catches a
	// same-Version metadata race that ID+Version alone would miss, since
	// UpdateSecretMeta is a read-modify-write with no version predicate (see
	// recordGenerationChanged in backend.go). A decrypt or backend-access
	// failure is also reported as a per-item error; a failed item's value is
	// always empty, never delivered as an empty string in place of an
	// error. Records whose current SecretType is internal are refused with
	// store.ErrNotFound, since internal secrets are never candidates for
	// delivery. The returned outer error reports only a failure of the
	// whole call, not a per-item failure.
	FetchValues(ctx context.Context, metas []SecretMeta) (map[string]FetchResult, error)

	// Set creates or updates a secret. Returns whether a new secret was created.
	Set(ctx context.Context, input *SetSecretInput) (created bool, meta *SecretMeta, err error)

	// SetIfNotExists atomically creates a secret only when no secret with the
	// same (Name, Scope, ScopeID) exists. If a secret already exists, it leaves
	// the existing secret untouched (never adding a new Secret Manager version
	// or overwriting the store row) and returns (false, meta, nil) (meta may be
	// nil when an external secret container exists without a local metadata row).
	SetIfNotExists(ctx context.Context, input *SetSecretInput) (created bool, meta *SecretMeta, err error)

	// SetIfVersion atomically updates an existing secret's value only when its
	// current Version equals expectedVersion, incrementing Version and updating
	// Updated and UpdatedBy. Returns store.ErrNotFound if no secret exists for
	// (Name, Scope, ScopeID), or *VersionConflictError (errors.Is
	// ErrVersionConflict) if the stored Version differs from expectedVersion.
	SetIfVersion(ctx context.Context, input *SetSecretInput, expectedVersion int) (*SecretMeta, error)

	// Delete removes a secret.
	Delete(ctx context.Context, name, scope, scopeID string) error

	// List returns secret metadata matching the filter. Values are not included.
	List(ctx context.Context, filter Filter) ([]SecretMeta, error)

	// GetMeta retrieves secret metadata without the value.
	GetMeta(ctx context.Context, name, scope, scopeID string) (*SecretMeta, error)

	// UpdateMeta updates only the metadata of an existing secret.
	// The secret value is not modified. Returns ErrNotFound if the secret doesn't exist.
	UpdateMeta(ctx context.Context, input *UpdateMetaInput) (*SecretMeta, error)

	// Resolve collects and merges secrets from all applicable scopes for an agent.
	// Scopes are resolved in order, lowest first: runtime_broker < hub < project < user.
	// The opts parameter is optional; pass nil for the current behavior.
	// When opts.AgentAncestry is present, user-scoped secrets marked allowProgeny
	// whose creator appears in the ancestry chain are included in the result.
	//
	// Resolve fails closed on value read/decrypt errors (returning
	// *ResolveDecryptError on local decrypt failures and an error matching
	// ErrValueAccess on external secret store access failures). Only a secret
	// not found after listing (store.ErrNotFound on local, gRPC codes.NotFound
	// on GCP Secret Manager) is skipped.
	Resolve(ctx context.Context, userID, projectID, brokerID string, opts *ResolveOpts) ([]SecretWithValue, error)

	// HubID returns the hub instance ID used for hub-scoped secret namespacing.
	HubID() string

	// PendingHolder holds pending secret values (HoldPending, ReadPending,
	// DropPending).
	PendingHolder
}

// scopePrecedence returns a numeric rank for the given scope string.
// Higher values indicate higher precedence. Unknown scopes get 0.
//
// Order must match envScopePrecedence in pkg/hub/httpdispatcher.go and the
// scope ordering in LocalBackend.Resolve / GCPBackend.Resolve: runtime_broker
// is the most infrastructural and least specific scope, so it is the
// weakest, not an override nobody can escape. (This function previously
// ranked runtime_broker highest — the opposite of every other
// precedence-ordered resolver in this codebase — which let a stale
// broker-scoped secret silently shadow a project- or user-scoped one for
// any target two differently-named secrets happened to share.)
func scopePrecedence(scope string) int {
	switch scope {
	case ScopeRuntimeBroker:
		return 1
	case ScopeHub:
		return 2
	case ScopeProject:
		return 3
	case ScopeUser:
		return 4
	case ScopeAgent:
		return 5
	default:
		return 0
	}
}

// ScopeHub is the hub-level scope constant. It is defined in the store package
// but duplicated here to avoid a circular import in the precedence helper.
const ScopeHub = "hub"

// DeduplicateByTarget resolves conflicts where multiple secrets (with different
// names) map to the same injection target. For each target, the secret from the
// highest-precedence scope wins. If two secrets at the same scope share a
// target, the last one encountered is kept (non-deterministic from map
// iteration, but this is a misconfiguration).
func DeduplicateByTarget(secrets []SecretWithValue) []SecretWithValue {
	// Index: target → best secret seen so far
	type winner struct {
		index      int
		precedence int
	}
	targetWinners := make(map[string]winner)

	for i, s := range secrets {
		key := s.SecretType + ":" + s.Target
		prec := scopePrecedence(s.Scope)
		w, exists := targetWinners[key]
		if !exists || prec >= w.precedence {
			if exists {
				loser := secrets[w.index]
				slog.Warn("duplicate secret target: higher-scope secret takes precedence",
					"target", s.Target,
					"type", s.SecretType,
					"winner_name", s.Name,
					"winner_scope", s.Scope,
					"replaced_name", loser.Name,
					"replaced_scope", loser.Scope,
				)
			}
			targetWinners[key] = winner{index: i, precedence: prec}
		} else {
			slog.Warn("duplicate secret target: higher-scope secret takes precedence",
				"target", s.Target,
				"type", s.SecretType,
				"winner_name", secrets[w.index].Name,
				"winner_scope", secrets[w.index].Scope,
				"replaced_name", s.Name,
				"replaced_scope", s.Scope,
			)
		}
	}

	result := make([]SecretWithValue, 0, len(targetWinners))
	// Preserve original ordering of winners
	for i, s := range secrets {
		key := s.SecretType + ":" + s.Target
		if w, ok := targetWinners[key]; ok && w.index == i {
			result = append(result, s)
		}
	}
	return result
}

// PriorVersionDisabler is an optional interface implemented by secret backends
// that retain historical versions of a secret across writes (such as GCP Secret
// Manager). Callers that rotate high-sensitivity secrets (e.g. project Git SSH
// keys) can invoke DisablePriorVersions best-effort after committing the
// rotation so superseded versions are no longer readable via versioned access.
// Backends that overwrite values in place (such as LocalBackend) do not
// implement this interface.
type PriorVersionDisabler interface {
	// DisablePriorVersions disables versions strictly older than keepVersion
	// (the backend version returned by Set in SecretMeta.BackendVersion). When
	// keepVersion is empty, implementations do nothing and return (0, nil) so
	// a concurrent rotation can never disable a committed version by guessing.
	DisablePriorVersions(ctx context.Context, name, scope, scopeID, keepVersion string) (disabled int, err error)
}

// PendingHolder holds the values of pending secrets: user-scope secrets
// written by an agent that wait for the owner's approval. A held value is
// never part of Resolve, List, Get or FetchValues; it is read only when the
// owner approves it.
type PendingHolder interface {
	// HoldPending stores value for the pending secret id and returns the
	// reference to record on the pending row.
	HoldPending(ctx context.Context, id string, value []byte) (ref string, err error)

	// ReadPending returns the value held under ref.
	ReadPending(ctx context.Context, ref string) ([]byte, error)

	// DropPending releases the value held under ref. Dropping a value that
	// is already gone is not an error.
	DropPending(ctx context.Context, ref string) error

	// ListHeldPending returns the pending values this hub holds outside
	// the pending rows, with the pending id each was held for and when it
	// was stored, so values no row references can be released. A backend
	// that holds values on the rows themselves returns none.
	ListHeldPending(ctx context.Context) ([]HeldPendingValue, error)
}

// HeldPendingValue is a pending value held by the secret backend.
type HeldPendingValue struct {
	Ref       string    // the reference HoldPending returned
	PendingID string    // the pending id it was held for
	Created   time.Time // when the backend stored it
}

// PendingRefPredictor is optionally implemented by a PendingHolder that
// stores pending values externally under a deterministic reference derived
// from the pending ID. Recording the predicted reference before HoldPending
// closes the crash window during HoldPending itself.
type PendingRefPredictor interface {
	PredictPendingRef(id string) (string, error)
}
