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

package secret

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ErrSecretLockBusy is returned when a secret mutation (Set, Delete, or
// migration) cannot acquire the per-secret mutation lock before the wait
// timeout expires. It never contains secret values.
var ErrSecretLockBusy = errors.New("secret is busy with another write or migration; retry")

const (
	secretLockStripes          = 256
	defaultSecretLockTimeout   = 10 * time.Second
	defaultSecretLockPollDelay = 25 * time.Millisecond
)

// GCPBackend implements SecretBackend using a hybrid approach:
// metadata is stored in the Hub database, values are stored in GCP Secret Manager.
type GCPBackend struct {
	store                store.SecretStore
	smClient             SMClient
	projectID            string
	hubID                string
	replicationLocations []string
	mu                   sync.RWMutex
	hubName              string

	secretLocksOnce  sync.Once
	secretLocks      [secretLockStripes]chan struct{}
	lockWaitTimeout  time.Duration // zero uses defaultSecretLockTimeout (overridable in tests)
	lockPollInterval time.Duration // zero uses defaultSecretLockPollDelay (overridable in tests)
}

// NewGCPBackend creates a GCPBackend with a real GCP Secret Manager client.
func NewGCPBackend(ctx context.Context, s store.SecretStore, cfg GCPBackendConfig, hubID string) (*GCPBackend, error) {
	if cfg.ProjectID == "" {
		return nil, fmt.Errorf("gcpsm backend requires a GCP project ID")
	}
	if hubID == "" {
		// secretNamePrefix() still produces a valid, deterministic prefix
		// (sha256("")[:12]) so this is not fatal, but every hub instance that
		// hits this ends up sharing the same meaningless prefix, defeating
		// the point of this feature (ptone/scion#2152 review finding 15).
		slog.Warn("GCP secret backend configured with an empty hub ID; secrets will use a shared, non-hub-specific name prefix")
	}
	smClient, err := newGCPSMClient(ctx, cfg.CredentialsJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCP SM client: %w", err)
	}
	return &GCPBackend{
		store:                s,
		smClient:             smClient,
		projectID:            cfg.ProjectID,
		hubID:                hubID,
		replicationLocations: cfg.ReplicationLocations,
	}, nil
}

// NewGCPBackendWithClient creates a GCPBackend with a provided SMClient (for testing).
func NewGCPBackendWithClient(s store.SecretStore, client SMClient, projectID, hubID string) *GCPBackend {
	return &GCPBackend{
		store:     s,
		smClient:  client,
		projectID: projectID,
		hubID:     hubID,
	}
}

// HubID returns the hub instance ID used for hub-scoped secret namespacing.
func (b *GCPBackend) HubID() string {
	return b.hubID
}

// SetHubName sets the hub name (a lowercase DNS label matching
// config.HubNamePattern) used in secret labels.
func (b *GCPBackend) SetHubName(name string) {
	b.mu.Lock()
	b.hubName = name
	b.mu.Unlock()
}

// HubName returns the hub name (a lowercase DNS label) last set with
// SetHubName ("" if none; secret labels then fall back to the hostname).
func (b *GCPBackend) HubName() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.hubName
}

func (b *GCPBackend) Get(ctx context.Context, name, scope, scopeID string) (*SecretWithValue, error) {
	// Get metadata from DB
	s, err := b.store.GetSecret(ctx, name, scope, scopeID)
	if err != nil && err != store.ErrNotFound {
		return nil, err
	}

	// Prefer the stored SecretRef for GCP SM lookup (handles secrets created under
	// a previous naming scheme). Fall back to computing the name if no ref is stored.
	// If no DB record exists at all, try GCP SM directly by computed name — this
	// handles database resets where the secret still exists in GCP SM.
	var value string
	if s != nil {
		if smPath, ok := extractGCPSMPath(s.SecretRef); ok {
			value, err = b.accessLatestVersionByPath(ctx, smPath)
		} else {
			value, _, err = b.accessSecretByComputedName(ctx, name, scope, scopeID)
		}
		// Convert gRPC NotFound to store.ErrNotFound so callers such as
		// MigratePluginSecrets handle missing GCP SM resources correctly.
		if err != nil && status.Code(err) == codes.NotFound {
			return nil, store.ErrNotFound
		}
	} else {
		// No DB record; try GCP SM directly by computed hub-prefixed name to
		// handle database resets where the secret still exists in GCP SM.
		value, _, err = b.accessSecretByComputedName(ctx, name, scope, scopeID)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return nil, store.ErrNotFound
			}
		} else {
			slog.Info("Recovered secret from GCP SM without DB record", "name", name, "scope", scope)
		}
	}
	if err != nil {
		if permErr := b.wrapGCPError(err, "access secret"); permErr != nil {
			return nil, permErr
		}
		return nil, fmt.Errorf("failed to access secret value from GCP SM: %w", err)
	}

	var meta *SecretMeta
	if s != nil {
		meta = fromStoreSecretMeta(s)
	} else {
		meta = &SecretMeta{
			Name:       name,
			Scope:      scope,
			ScopeID:    scopeID,
			SecretType: store.SecretTypeInternal,
		}
	}
	return &SecretWithValue{
		SecretMeta: *meta,
		Value:      value,
	}, nil
}

// FetchValues returns values for exactly the given metadata records, matched
// by ID, Version, AllowProgeny, CreatedBy and SecretType, keyed by each
// record's ID in the returned map. A decrypt or backend-access failure is
// reported as a per-item error, never as an empty value delivered in place
// of an error. A record whose current SecretType is internal is refused with
// store.ErrNotFound, since internal secrets are never candidates for
// delivery. The returned outer error reports only a failure of the whole
// call, not a per-item failure.
//
// Unlike Get, it never falls back to a Secret Manager lookup by computed
// name when the Hub database record is missing entirely: a missing or
// mismatched record is reported as store.ErrNotFound for that item. A record
// that does exist but has no stored ref yet resolves by its hub-prefixed
// computed name.
//
// store.SecretStore has no primary-key lookup (see LocalBackend.FetchValues
// for the reasoning this mirrors), so each record is located by its
// Name/Scope/ScopeID triple and then verified against the recorded metadata
// (see recordGenerationChanged) before its value is read from Secret
// Manager, and again immediately after: the DB record and the Secret
// Manager value are two separate reads with no shared transaction, so a Set
// or delete-and-recreate can land in between them. Re-checking after the
// Secret Manager read narrows that window instead of returning a new
// generation's value under the old generation's metadata.
func (b *GCPBackend) FetchValues(ctx context.Context, metas []SecretMeta) (map[string]FetchResult, error) {
	results := make(map[string]FetchResult, len(metas))
	for _, meta := range metas {
		results[meta.ID] = b.fetchValue(ctx, meta)
	}
	return results, nil
}

func (b *GCPBackend) fetchValue(ctx context.Context, meta SecretMeta) FetchResult {
	s, err := b.store.GetSecret(ctx, meta.Name, meta.Scope, meta.ScopeID)
	if err != nil {
		return FetchResult{Err: err}
	}
	if recordGenerationChanged(s, meta) {
		// The record has been replaced, rotated or reclassified since the
		// caller's metadata was recorded; treat it the same as not found
		// rather than accessing Secret Manager for a different generation
		// of the record, or falling back to a computed name.
		return FetchResult{Err: store.ErrNotFound}
	}

	// ref is the Secret Manager resource path the value was read from, in
	// the form Resolve reports as SecretRef: the stored ref without its
	// "gcpsm:" prefix, or projects/<project>/secrets/<name> for the name a
	// record with no gcpsm ref resolved by. Brokers mount it by that path
	// (the GKE Secrets Store CSI resourceName).
	var value, ref string
	if smPath, ok := extractGCPSMPath(s.SecretRef); ok {
		value, err = b.AccessSecretValueByRef(ctx, smPath)
		ref = smPath
	} else {
		// No stored ref: resolve by the hub-prefixed computed name.
		var smName string
		value, smName, err = b.accessSecretByComputedName(ctx, s.Key, s.Scope, s.ScopeID)
		ref = b.smSecretPath(smName)
	}
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return FetchResult{Err: store.ErrNotFound}
		}
		// A Secret Manager access error matches ErrValueAccess.
		if permErr := b.wrapGCPError(err, "access secret"); permErr != nil {
			return FetchResult{Err: fmt.Errorf("%w: %w", ErrValueAccess, permErr)}
		}
		return FetchResult{Err: fmt.Errorf("%w: %w", ErrValueAccess, err)}
	}

	// Re-read the DB record and repeat the comparison. A metadata update,
	// or a Set whose database write lands between the Secret Manager read
	// and this re-read, is reported as not found instead of returning a
	// value under metadata that no longer matches. This narrows the race
	// but does not close it: Set adds the Secret Manager version before it
	// writes the database record, so a fetch that completes both reads
	// between those two writes still returns the new value under the old
	// metadata. Closing it needs the Secret Manager version recorded in
	// the database record.
	after, err := b.store.GetSecret(ctx, meta.Name, meta.Scope, meta.ScopeID)
	if err != nil {
		return FetchResult{Err: err}
	}
	if recordGenerationChanged(after, meta) {
		return FetchResult{Err: store.ErrNotFound}
	}
	return FetchResult{Value: value, Ref: ref}
}

// smSecretPath is the full Secret Manager resource path of the secret named
// smName in the backend's project.
func (b *GCPBackend) smSecretPath(smName string) string {
	return fmt.Sprintf("projects/%s/secrets/%s", b.projectID, smName)
}

// extractGCPSMPath extracts the full GCP SM resource path from a stored SecretRef.
// Returns the path and true if the ref is a gcpsm ref, empty string and false otherwise.
func extractGCPSMPath(ref string) (string, bool) {
	if strings.HasPrefix(ref, "gcpsm:") {
		return strings.TrimPrefix(ref, "gcpsm:"), true
	}
	return "", false
}

// errNilSecretPayload is returned when GCP Secret Manager responds to
// AccessSecretVersion without a payload message. It is distinct from a
// non-nil SecretPayload whose Data slice is empty.
var errNilSecretPayload = errors.New("secret manager returned nil payload")

// accessLatestVersionByPath retrieves the latest version of a secret using a full GCP SM path.
func (b *GCPBackend) accessLatestVersionByPath(ctx context.Context, smPath string) (string, error) {
	versionName := smPath + "/versions/latest"
	resp, err := b.smClient.AccessSecretVersion(ctx, &smpb.AccessSecretVersionRequest{
		Name: versionName,
	})
	if err != nil {
		return "", err
	}
	if resp == nil || resp.Payload == nil {
		return "", fmt.Errorf("%w for %s", errNilSecretPayload, versionName)
	}
	return string(resp.Payload.Data), nil
}

// buildReplication returns the replication policy for new GCP SM secrets.
// When replicationLocations is non-empty, user-managed replication with the
// specified regions is used; otherwise automatic (global) replication is returned.
func (b *GCPBackend) buildReplication() *smpb.Replication {
	if len(b.replicationLocations) > 0 {
		replicas := make([]*smpb.Replication_UserManaged_Replica, len(b.replicationLocations))
		for i, loc := range b.replicationLocations {
			replicas[i] = &smpb.Replication_UserManaged_Replica{Location: loc}
		}
		return &smpb.Replication{
			Replication: &smpb.Replication_UserManaged_{
				UserManaged: &smpb.Replication_UserManaged{Replicas: replicas},
			},
		}
	}
	return &smpb.Replication{
		Replication: &smpb.Replication_Automatic_{
			Automatic: &smpb.Replication_Automatic{},
		},
	}
}

// secretSemaphore returns the in-process semaphore stripe for objID, lazily
// initializing the stripe array so zero-value or test-constructed GCPBackend
// structs never panic.
func (b *GCPBackend) secretSemaphore(objID int32) chan struct{} {
	b.secretLocksOnce.Do(func() {
		for i := range b.secretLocks {
			b.secretLocks[i] = make(chan struct{}, 1)
		}
	})
	return b.secretLocks[uint32(objID)%uint32(len(b.secretLocks))]
}

// acquireSecretLock serializes Secret Manager and DB mutations for a single
// secret across both concurrent goroutines in this Hub process (including
// SQLite) and multiple Hub replicas on PostgreSQL via store.LockSecretMutation.
// Both the in-process semaphore wait and the cross-replica advisory lock wait
// share ctx cancellation and a bounded wait timeout, returning
// ErrSecretLockBusy on timeout.
func (b *GCPBackend) acquireSecretLock(ctx context.Context, name, scope, scopeID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	smName := b.gcpSecretName(name, scope, scopeID)
	objID := store.StableProjectHash(smName)
	sem := b.secretSemaphore(objID)

	waitTimeout := b.lockWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultSecretLockTimeout
	}
	pollInterval := b.lockPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSecretLockPollDelay
	}

	deadline := time.NewTimer(waitTimeout)
	defer deadline.Stop()

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-deadline.C:
		return nil, ErrSecretLockBusy
	}

	releaseLocal := func() { <-sem }

	locker, ok := b.store.(store.AdvisoryLocker)
	if !ok {
		return releaseLocal, nil
	}

	pollTimer := time.NewTimer(pollInterval)
	if !pollTimer.Stop() {
		select {
		case <-pollTimer.C:
		default:
		}
	}
	defer pollTimer.Stop()

	for {
		acquired, releaseAdvisory, err := locker.TryAdvisoryLockObject(ctx, store.LockSecretMutation, objID)
		if err != nil {
			releaseLocal()
			return nil, fmt.Errorf("acquire secret mutation advisory lock: %w", err)
		}
		if acquired {
			return func() {
				if releaseAdvisory != nil {
					if releaseErr := releaseAdvisory(); releaseErr != nil {
						slog.Warn("Failed to release secret mutation advisory lock",
							"name", name, "scope", scope, "error", releaseErr)
					}
				}
				releaseLocal()
			}, nil
		}
		if releaseAdvisory != nil {
			_ = releaseAdvisory()
		}

		pollTimer.Reset(pollInterval)
		select {
		case <-ctx.Done():
			releaseLocal()
			return nil, ctx.Err()
		case <-deadline.C:
			releaseLocal()
			return nil, ErrSecretLockBusy
		case <-pollTimer.C:
		}
	}
}

func (b *GCPBackend) Set(ctx context.Context, input *SetSecretInput) (bool, *SecretMeta, error) {
	release, err := b.acquireSecretLock(ctx, input.Name, input.Scope, input.ScopeID)
	if err != nil {
		return false, nil, err
	}
	defer release()

	smName := b.gcpSecretName(input.Name, input.Scope, input.ScopeID)
	fullName := fmt.Sprintf("projects/%s/secrets/%s", b.projectID, smName)

	target := input.Target
	if target == "" {
		target = input.Name
	}

	verName, err := b.ensureSecretAndAddVersion(ctx, smName, []byte(input.Value), buildLabels(input, target, b.resolveHubName()))
	if err != nil {
		return false, nil, err
	}
	created, meta, err := b.storeRefMetadata(ctx, input, fullName)
	if meta != nil {
		meta.BackendVersion = verName
	}
	return created, meta, err
}

// SetIfVersion atomically updates an existing secret's value in GCP Secret
// Manager and increments the Hub DB row's Version only if its current Version
// equals expectedVersion. If the DB conditional update detects a concurrent
// version conflict, the newly added Secret Manager version is disabled so no
// orphaned version becomes live.
func (b *GCPBackend) SetIfVersion(ctx context.Context, input *SetSecretInput, expectedVersion int) (*SecretMeta, error) {
	release, err := b.acquireSecretLock(ctx, input.Name, input.Scope, input.ScopeID)
	if err != nil {
		return nil, err
	}
	defer release()

	existing, err := b.store.GetSecret(ctx, input.Name, input.Scope, input.ScopeID)
	if err != nil {
		return nil, err
	}
	if existing.Version != expectedVersion {
		return nil, &VersionConflictError{CurrentVersion: existing.Version}
	}

	smPath, hasRef := extractGCPSMPath(existing.SecretRef)
	smName := b.gcpSecretName(input.Name, input.Scope, input.ScopeID)
	if !hasRef {
		smPath = fmt.Sprintf("projects/%s/secrets/%s", b.projectID, smName)
	}

	var verName string
	verResp, addErr := b.smClient.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{
		Parent: smPath,
		Payload: &smpb.SecretPayload{
			Data: []byte(input.Value),
		},
	})
	if addErr != nil {
		if status.Code(addErr) == codes.NotFound && !hasRef {
			target := input.Target
			if target == "" {
				target = existing.Target
			}
			if target == "" {
				target = input.Name
			}
			verName, err = b.ensureSecretAndAddVersion(ctx, smName, []byte(input.Value), buildLabels(input, target, b.resolveHubName()))
			if err != nil {
				return nil, err
			}
		} else {
			if permErr := b.wrapGCPError(addErr, "add secret version"); permErr != nil {
				return nil, permErr
			}
			return nil, fmt.Errorf("failed to add secret version in GCP SM: %w", addErr)
		}
	} else if verResp != nil {
		verName = verResp.Name
	}

	disableOrphan := func() {
		if verName == "" {
			return
		}
		vm, ok := b.smClient.(smVersionManager)
		if !ok {
			return
		}
		if _, disErr := vm.DisableSecretVersion(ctx, &smpb.DisableSecretVersionRequest{Name: verName}); disErr != nil {
			slog.Warn("GCP secret backend: failed to disable orphaned secret version after CAS conflict",
				"name", input.Name, "scope", input.Scope, "error", disErr)
		}
	}

	newRef := "gcpsm:" + smPath
	applied, err := b.store.UpdateSecretRefIfMatches(ctx, input.Name, input.Scope, input.ScopeID, store.SecretRefCondition{
		ID:         existing.ID,
		Ref:        existing.SecretRef,
		Version:    expectedVersion,
		SecretType: existing.SecretType,
	}, newRef)
	if err != nil {
		disableOrphan()
		return nil, err
	}
	if !applied {
		disableOrphan()
		cur, getErr := b.store.GetSecret(ctx, input.Name, input.Scope, input.ScopeID)
		if getErr != nil {
			return nil, getErr
		}
		return nil, &VersionConflictError{CurrentVersion: cur.Version}
	}

	if input.UpdatedBy != "" {
		if _, metaErr := b.store.UpdateSecretMeta(ctx, input.Name, input.Scope, input.ScopeID, &store.SecretMetaUpdate{
			UpdatedBy: input.UpdatedBy,
		}); metaErr != nil {
			slog.Warn("GCP secret backend: failed to record updatedBy after SetIfVersion",
				"name", input.Name, "scope", input.Scope, "error", metaErr)
		}
	}

	stored, err := b.store.GetSecret(ctx, input.Name, input.Scope, input.ScopeID)
	if err != nil {
		return nil, err
	}
	meta := fromStoreSecretMeta(stored)
	meta.BackendVersion = verName
	return meta, nil
}

// SetIfNotExists atomically creates a secret container and initial version in
// GCP Secret Manager and inserts the Hub metadata row only when neither exists.
// If the secret already exists in the Hub store or GCP Secret Manager (including
// on a concurrent AlreadyExists race), it leaves the existing secret untouched
// without adding a new Secret Manager version and returns (false, meta, nil).
func (b *GCPBackend) SetIfNotExists(ctx context.Context, input *SetSecretInput) (bool, *SecretMeta, error) {
	release, err := b.acquireSecretLock(ctx, input.Name, input.Scope, input.ScopeID)
	if err != nil {
		return false, nil, err
	}
	defer release()

	existing, err := b.store.GetSecret(ctx, input.Name, input.Scope, input.ScopeID)
	if err == nil {
		return false, fromStoreSecretMeta(existing), nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return false, nil, err
	}

	smName := b.gcpSecretName(input.Name, input.Scope, input.ScopeID)
	fullName := fmt.Sprintf("projects/%s/secrets/%s", b.projectID, smName)

	_, err = b.smClient.GetSecret(ctx, &smpb.GetSecretRequest{
		Name: fullName,
	})
	if err == nil {
		return false, nil, nil
	}
	if status.Code(err) != codes.NotFound {
		if permErr := b.wrapGCPError(err, "check secret"); permErr != nil {
			return false, nil, permErr
		}
		return false, nil, fmt.Errorf("failed to check GCP SM secret: %w", err)
	}

	target := input.Target
	if target == "" {
		target = input.Name
	}

	_, err = b.smClient.CreateSecret(ctx, &smpb.CreateSecretRequest{
		Parent:   fmt.Sprintf("projects/%s", b.projectID),
		SecretId: smName,
		Secret: &smpb.Secret{
			Replication: b.buildReplication(),
			Labels:      buildLabels(input, target, b.resolveHubName()),
		},
	})
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			return false, nil, nil
		}
		if permErr := b.wrapGCPError(err, "create secret"); permErr != nil {
			return false, nil, permErr
		}
		return false, nil, fmt.Errorf("failed to create GCP SM secret: %w", err)
	}

	sv, err := b.smClient.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{
		Parent: fullName,
		Payload: &smpb.SecretPayload{
			Data: []byte(input.Value),
		},
	})
	if err != nil {
		if permErr := b.wrapGCPError(err, "add secret version"); permErr != nil {
			return false, nil, permErr
		}
		return false, nil, fmt.Errorf("failed to add GCP SM secret version: %w", err)
	}

	sec := toStoreSecret(input)
	sec.EncryptedValue = ""
	sec.SecretRef = "gcpsm:" + fullName
	if err := b.store.CreateSecret(ctx, sec); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return false, nil, nil
		}
		return false, nil, fmt.Errorf("failed to store secret metadata: %w", err)
	}

	meta := fromStoreSecretMeta(sec)
	if sv != nil {
		meta.BackendVersion = sv.GetName()
	}
	return true, meta, nil
}

// ErrSecretVerify reports that a value written to Secret Manager could not
// be confirmed by reading it back: the read-back failed or returned a
// different value. Errors wrapping it name the secret key and scope only.
var ErrSecretVerify = errors.New("secret manager read-back did not confirm the written value")

// errSecretMetadataStore marks a Hub database error during the conditional
// metadata switch in SetVerifiedIfMatches so MigrateLocalToGCP can report a
// metadata-update failure distinctly from a Secret Manager write failure.
var errSecretMetadataStore = errors.New("failed to store secret metadata")

// SetVerifiedIfMatches writes input.Value to Secret Manager, confirms it by
// reading /versions/latest back in constant time, and then switches the Hub
// metadata row only if the row's current ID, SecretRef, Version, and
// SecretType all match expected.
//
// For SecretTypeInternal rows the local backup ciphertext is kept
// (UpdateSecretRefIfMatches); for all other secret types the local payload is
// cleared atomically with the reference switch
// (UpdateSecretRefAndClearValueIfMatches). Every other column on the row is
// left untouched.
//
// Because real GCP Secret Manager has no conditional add-version and
// /versions/latest always resolves to the most recently created version
// regardless of state (disabling or destroying a version breaks reads with
// FAILED_PRECONDITION rather than falling back), SetVerifiedIfMatches does not
// attempt to disable the version it added when the DB CAS misses. Instead, it
// returns (false, nil) so the caller leaves the database row intact, marks the
// run incomplete, and instructs the operator to re-set the secret.
//
// Returns (false, ErrSecretVerify) on a read-back failure or mismatch, leaving
// the Hub row untouched. Returns (false, err) wrapping errSecretMetadataStore
// on a store error during the switch. No error it returns carries a value,
// reference, or version name.
func (b *GCPBackend) SetVerifiedIfMatches(ctx context.Context, input *SetSecretInput, expected store.SecretRefCondition) (bool, error) {
	release, err := b.acquireSecretLock(ctx, input.Name, input.Scope, input.ScopeID)
	if err != nil {
		return false, err
	}
	defer release()
	return b.setVerifiedIfMatchesLocked(ctx, input, expected)
}

// setVerifiedIfMatchesLocked is the lock-held implementation of
// SetVerifiedIfMatches, called by MigrateLocalToGCP while already holding the
// per-secret mutation lock across its read -> decode -> SM write -> verify ->
// DB CAS critical section.
func (b *GCPBackend) setVerifiedIfMatchesLocked(ctx context.Context, input *SetSecretInput, expected store.SecretRefCondition) (bool, error) {
	fullName, err := b.writeAndVerifySM(ctx, input)
	if err != nil {
		return false, err
	}
	newRef := "gcpsm:" + fullName
	var applied bool
	if input.SecretType == store.SecretTypeInternal {
		applied, err = b.store.UpdateSecretRefIfMatches(ctx, input.Name, input.Scope, input.ScopeID, expected, newRef)
	} else {
		applied, err = b.store.UpdateSecretRefAndClearValueIfMatches(ctx, input.Name, input.Scope, input.ScopeID, expected, newRef)
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", errSecretMetadataStore, err)
	}
	return applied, nil
}

// writeAndVerifySM adds a Secret Manager version for input, reads the latest
// version back, and compares it with input.Value in constant time.
func (b *GCPBackend) writeAndVerifySM(ctx context.Context, input *SetSecretInput) (string, error) {
	smName := b.gcpSecretName(input.Name, input.Scope, input.ScopeID)
	fullName := fmt.Sprintf("projects/%s/secrets/%s", b.projectID, smName)

	target := input.Target
	if target == "" {
		target = input.Name
	}

	if _, err := b.ensureSecretAndAddVersion(ctx, smName, []byte(input.Value), buildLabels(input, target, b.resolveHubName())); err != nil {
		return "", err
	}
	got, err := b.accessLatestVersion(ctx, smName)
	if err != nil {
		return "", fmt.Errorf("secret %q (scope %s): reading back from Secret Manager failed (%s): %w",
			input.Name, input.Scope, status.Code(err), ErrSecretVerify)
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(input.Value)) != 1 {
		return "", fmt.Errorf("secret %q (scope %s): %w", input.Name, input.Scope, ErrSecretVerify)
	}
	return fullName, nil
}

// storeRefMetadata writes the Hub metadata row for a value just stored in
// Secret Manager under fullName: a reference instead of the value.
func (b *GCPBackend) storeRefMetadata(ctx context.Context, input *SetSecretInput, fullName string) (bool, *SecretMeta, error) {
	secret := toStoreSecret(input)
	secret.EncryptedValue = "" // Don't store value in DB
	secret.SecretRef = "gcpsm:" + fullName
	// A reference-only update of a Hub-internal record keeps its existing
	// local backup ciphertext (ptone/scion#1530 §6): the Hub maintains that
	// backup itself, and erasing it here would leave the key with no local
	// copy until the Hub rewrites it. User secrets stay reference-only.
	if secret.SecretType == store.SecretTypeInternal {
		if existing, err := b.store.GetSecret(ctx, input.Name, input.Scope, input.ScopeID); err == nil && existing.EncryptedValue != "" {
			secret.EncryptedValue = existing.EncryptedValue
		}
	}

	created, err := b.store.UpsertSecret(ctx, secret)
	if err != nil {
		return false, nil, fmt.Errorf("failed to store secret metadata: %w", err)
	}

	meta := fromStoreSecretMeta(secret)
	return created, meta, nil
}

// ensureSecretAndAddVersion creates the named GCP SM secret container if it
// does not already exist (using the backend's replication policy and the
// given labels), then adds a new version carrying value.
func (b *GCPBackend) ensureSecretAndAddVersion(ctx context.Context, smName string, value []byte, labels map[string]string) (string, error) {
	fullName := fmt.Sprintf("projects/%s/secrets/%s", b.projectID, smName)

	// Ensure the GCP SM secret exists (create if needed)
	_, err := b.smClient.GetSecret(ctx, &smpb.GetSecretRequest{
		Name: fullName,
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			// Create the secret
			_, err = b.smClient.CreateSecret(ctx, &smpb.CreateSecretRequest{
				Parent:   fmt.Sprintf("projects/%s", b.projectID),
				SecretId: smName,
				Secret: &smpb.Secret{
					Replication: b.buildReplication(),
					Labels:      labels,
				},
			})
			if err != nil && status.Code(err) != codes.AlreadyExists {
				if permErr := b.wrapGCPError(err, "create secret"); permErr != nil {
					return "", permErr
				}
				return "", fmt.Errorf("failed to create GCP SM secret: %w", err)
			}
			// AlreadyExists: a concurrent replica of this same hub created the
			// container first (both saw NotFound on GetSecret above and raced
			// to CreateSecret). The container now exists either way, so fall
			// through to add the version — no data is lost, and the key
			// material both replicas are writing is identical (review
			// finding 11, ptone/scion#2152).
		} else {
			if permErr := b.wrapGCPError(err, "check secret"); permErr != nil {
				return "", permErr
			}
			return "", fmt.Errorf("failed to check GCP SM secret: %w", err)
		}
	}

	// Add a new version with the secret value
	sv, err := b.smClient.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{
		Parent: fullName,
		Payload: &smpb.SecretPayload{
			Data: value,
		},
	})
	if err != nil {
		if permErr := b.wrapGCPError(err, "add secret version"); permErr != nil {
			return "", permErr
		}
		return "", fmt.Errorf("failed to add GCP SM secret version: %w", err)
	}
	if sv != nil {
		return sv.GetName(), nil
	}
	return "", nil
}

var _ PriorVersionDisabler = (*GCPBackend)(nil)

// DisablePriorVersions disables ENABLED Secret Manager versions of the named
// secret strictly older than keepVersion (the version created by the caller's
// Set). When keepVersion is empty, it is a no-op returning (0, nil) rather than
// guessing the highest enabled version, so a concurrent rotation can never
// disable the version committed by this request.
func (b *GCPBackend) DisablePriorVersions(ctx context.Context, name, scope, scopeID, keepVersion string) (int, error) {
	vm, ok := b.smClient.(smVersionManager)
	if !ok {
		return 0, nil
	}
	if keepVersion == "" {
		return 0, nil
	}

	cutoffNum, ok := parseGCPSMVersionNumber(keepVersion)
	if !ok {
		return 0, fmt.Errorf("invalid keep version %q", keepVersion)
	}

	fullName := b.smSecretPath(b.gcpSecretName(name, scope, scopeID))
	if rec, err := b.store.GetSecret(ctx, name, scope, scopeID); err == nil && rec != nil {
		if refPath, ok := extractGCPSMPath(rec.SecretRef); ok {
			fullName = refPath
		}
	}

	versions, err := vm.ListSecretVersions(ctx, &smpb.ListSecretVersionsRequest{
		Parent: fullName,
		Filter: "state:ENABLED",
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return 0, nil
		}
		if permErr := b.wrapGCPError(err, "list secret versions"); permErr != nil {
			return 0, permErr
		}
		return 0, fmt.Errorf("failed to list GCP SM secret versions: %w", err)
	}

	type enabledVer struct {
		name string
		num  int64
	}
	var enabled []enabledVer
	for _, v := range versions {
		if v == nil || v.GetState() != smpb.SecretVersion_ENABLED {
			continue
		}
		num, ok := parseGCPSMVersionNumber(v.GetName())
		if !ok {
			continue
		}
		enabled = append(enabled, enabledVer{name: v.GetName(), num: num})
	}
	if len(enabled) <= 1 {
		return 0, nil
	}

	var disabled int
	var errs []error
	for _, v := range enabled {
		if v.num >= cutoffNum {
			continue
		}
		if _, err := vm.DisableSecretVersion(ctx, &smpb.DisableSecretVersionRequest{
			Name: v.name,
		}); err != nil {
			if status.Code(err) == codes.NotFound || status.Code(err) == codes.FailedPrecondition {
				continue
			}
			if permErr := b.wrapGCPError(err, "disable secret version"); permErr != nil {
				errs = append(errs, permErr)
			} else {
				errs = append(errs, fmt.Errorf("disable secret version %d: %w", v.num, err))
			}
			continue
		}
		disabled++
	}
	return disabled, errors.Join(errs...)
}

// parseGCPSMVersionNumber extracts the numeric version suffix from a GCP SM
// secret version resource name ("projects/.../secrets/.../versions/<N>").
func parseGCPSMVersionNumber(versionName string) (int64, bool) {
	const marker = "/versions/"
	idx := strings.LastIndex(versionName, marker)
	if idx < 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(versionName[idx+len(marker):], 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (b *GCPBackend) UpdateMeta(ctx context.Context, input *UpdateMetaInput) (*SecretMeta, error) {
	// Metadata-only update: only modify the Hub DB record.
	// Do NOT create a new GCP SM version — the secret value is unchanged.
	meta := &store.SecretMetaUpdate{
		Description:      input.Description,
		InjectionMode:    input.InjectionMode,
		SecretType:       input.SecretType,
		Target:           input.Target,
		AllowProgeny:     input.AllowProgeny,
		AllowAuthRefresh: input.AllowAuthRefresh,
		UpdatedBy:        input.UpdatedBy,
	}
	updated, err := b.store.UpdateSecretMeta(ctx, input.Name, input.Scope, input.ScopeID, meta)
	if err != nil {
		return nil, err
	}
	return fromStoreSecretMeta(updated), nil
}

func (b *GCPBackend) Delete(ctx context.Context, name, scope, scopeID string) error {
	release, err := b.acquireSecretLock(ctx, name, scope, scopeID)
	if err != nil {
		return err
	}
	defer release()

	// Delete the hub-prefixed secret in GCP SM. NotFound is non-fatal so
	// Delete can still clean up the Hub DB record.
	prefixedName := b.gcpSecretName(name, scope, scopeID)
	prefixedFull := fmt.Sprintf("projects/%s/secrets/%s", b.projectID, prefixedName)
	if prefixedErr := b.smClient.DeleteSecret(ctx, &smpb.DeleteSecretRequest{Name: prefixedFull}); prefixedErr != nil && status.Code(prefixedErr) != codes.NotFound {
		if permErr := b.wrapGCPError(prefixedErr, "delete secret"); permErr != nil {
			return permErr
		}
		return fmt.Errorf("failed to delete GCP SM secret %s: %w", prefixedFull, prefixedErr)
	}

	// If the stored SecretRef points to a different GCP SM resource (for
	// example after a user merge re-parented or renamed the secret row),
	// delete that referenced secret as well so no orphaned material remains.
	if rec, getErr := b.store.GetSecret(ctx, name, scope, scopeID); getErr == nil && rec != nil {
		if refPath, ok := extractGCPSMPath(rec.SecretRef); ok && refPath != prefixedFull {
			if refErr := b.smClient.DeleteSecret(ctx, &smpb.DeleteSecretRequest{Name: refPath}); refErr != nil && status.Code(refErr) != codes.NotFound {
				if permErr := b.wrapGCPError(refErr, "delete secret"); permErr != nil {
					return permErr
				}
				return fmt.Errorf("failed to delete GCP SM secret %s: %w", refPath, refErr)
			}
		}
	}

	// Delete from Hub DB
	return b.store.DeleteSecret(ctx, name, scope, scopeID)
}

func (b *GCPBackend) List(ctx context.Context, filter Filter) ([]SecretMeta, error) {
	// List from DB only (metadata, no values)
	secrets, err := b.store.ListSecrets(ctx, toStoreFilter(filter))
	if err != nil {
		return nil, err
	}
	result := make([]SecretMeta, len(secrets))
	for i, s := range secrets {
		result[i] = *fromStoreSecretMeta(&s)
	}
	return result, nil
}

func (b *GCPBackend) GetMeta(ctx context.Context, name, scope, scopeID string) (*SecretMeta, error) {
	s, err := b.store.GetSecret(ctx, name, scope, scopeID)
	if err != nil {
		return nil, err
	}
	return fromStoreSecretMeta(s), nil
}

// Resolve collects and merges secrets across applicable scopes and progeny.
//
// Fail-closed behavior: any Secret Manager read error other than codes.NotFound
// fails the entire resolution with an error matching ErrValueAccess (and
// *PermissionError for codes.PermissionDenied), so an agent never starts with a
// partial secret set. Only codes.NotFound stays soft and is skipped, matching
// LocalBackend.Resolve's handling of store.ErrNotFound for a secret deleted
// between metadata listing and value access.
func (b *GCPBackend) Resolve(ctx context.Context, userID, projectID, brokerID string, opts *ResolveOpts) ([]SecretWithValue, error) {
	merged := make(map[string]SecretWithValue)

	type scopeEntry struct {
		scope   string
		scopeID string
	}

	// Scope precedence, lowest first: runtime_broker < hub < project < user < agent.
	// Later entries in this slice overwrite earlier ones in the merge loop
	// below, so this order must match envScopePrecedence in
	// pkg/hub/httpdispatcher.go (with agent scope above user for secrets) —
	// broker is the most infrastructural and least specific of the scopes, so
	// it is intentionally the weakest, not an override nobody can escape.
	scopes := make([]scopeEntry, 0, 5)
	if brokerID != "" {
		scopes = append(scopes, scopeEntry{scope: store.ScopeRuntimeBroker, scopeID: brokerID})
	}
	scopes = append(scopes, scopeEntry{scope: store.ScopeHub, scopeID: b.hubID})
	if projectID != "" {
		scopes = append(scopes, scopeEntry{scope: store.ScopeProject, scopeID: projectID})
	}
	if userID != "" {
		scopes = append(scopes, scopeEntry{scope: store.ScopeUser, scopeID: userID})
	}
	if opts != nil && opts.AgentID != "" {
		scopes = append(scopes, scopeEntry{scope: store.ScopeAgent, scopeID: opts.AgentID})
	}

	type resolveCandidate struct {
		secret    store.Secret
		scopeRank int
	}
	var candidates []resolveCandidate
	var shadowed ShadowedKeys

	for scopeRank, sc := range scopes {
		secrets, err := b.store.ListSecrets(ctx, store.SecretFilter{
			Scope:   sc.scope,
			ScopeID: sc.scopeID,
		})
		if err != nil {
			return nil, err
		}

		for _, s := range secrets {
			// Never project hub-internal infrastructure secrets (e.g. signing keys)
			// into agent environments.
			if s.SecretType == store.SecretTypeInternal {
				continue
			}
			// Hub-scope rows are held to HubSecretDeliverable before their
			// value is read, so an excluded row never shadows a broker-scope
			// row of the same key.
			if sc.scope == store.ScopeHub && !hubRowDeliverable(&s) {
				continue
			}
			// Hosted-mode reserved non-hub secrets (name scion-telemetry-gcp-credentials
			// of any type, or file secrets targeting .scion/telemetry-gcp-credentials.json)
			// must be dropped BEFORE non-deliverable shadow recording and merging so an
			// existing non-hub row (including on_demand) can neither displace nor shadow
			// the hub-scoped telemetry credential.
			if opts != nil && opts.DropReservedFileTargets && IsReservedNonHubSecret(sc.scope, s.Key, s.SecretType, s.Target) {
				if sc.scope != store.ScopeUser || opts.UserScopeCheck == nil || opts.UserScopeCheck(*fromStoreSecretMeta(&s)) {
					if opts.OnReservedFileTargetSkipped != nil {
						opts.OnReservedFileTargetSkipped(*fromStoreSecretMeta(&s))
					}
				}
				continue
			}
			// Non-deliverable, non-internal rows (e.g. on_demand) are never
			// fetched and shadow lower-precedence candidates matching by name
			// or effective env target.
			if !DeliverableType(s.SecretType) {
				shadowed.Record(s.Key, scopeRank)
				continue
			}
			// The owner path: a user-scope row of userID is held to the
			// caller's UserScopeCheck before its value is read. A rejected
			// row is skipped, so a lower-scope row with the same key stays
			// in effect.
			if sc.scope == store.ScopeUser && opts != nil && opts.UserScopeCheck != nil && !opts.UserScopeCheck(*fromStoreSecretMeta(&s)) {
				continue
			}
			candidates = append(candidates, resolveCandidate{secret: s, scopeRank: scopeRank})
		}
	}

	for _, c := range candidates {
		s := c.secret
		if shadowed.ShadowsScope(*fromStoreSecretMeta(&s), c.scopeRank) {
			continue
		}

		var value string
		var secretRef string
		var err error
		if smPath, ok := extractGCPSMPath(s.SecretRef); ok {
			value, err = b.accessLatestVersionByPath(ctx, smPath)
			secretRef = smPath
		} else {
			var smName string
			value, smName, err = b.accessSecretByComputedName(ctx, s.Key, s.Scope, s.ScopeID)
			secretRef = b.smSecretPath(smName)
		}
		if err != nil {
			// Only NotFound stays soft (matching LocalBackend.Resolve's
			// store.ErrNotFound handling for a secret deleted after listing).
			// All other Secret Manager errors (permission denied, transient
			// failures, nil payloads, etc.) fail resolution closed so no
			// agent starts with a partial secret set.
			if status.Code(err) == codes.NotFound {
				continue
			}
			return nil, b.wrapResolveAccessError(s.Scope, s.Key, err)
		}
		// Re-check the stored record after reading the Secret Manager value so
		// a concurrent type or generation change (e.g. environment -> on_demand
		// between ListSecrets and AccessSecretVersion) is skipped rather than
		// delivered under the stale listed type. As in FetchValues, this
		// narrows the race rather than eliminating it: Set adds the Secret
		// Manager version before upserting the database record, so a resolve
		// that completes both reads in between can still observe the new value
		// under the old metadata.
		cur, err := b.store.GetSecret(ctx, s.Key, s.Scope, s.ScopeID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if recordGenerationChanged(cur, *fromStoreSecretMeta(&s)) || !DeliverableType(cur.SecretType) {
			continue
		}

		secretType := s.SecretType
		if secretType == "" {
			secretType = store.SecretTypeEnvironment
		}
		target := s.Target
		if target == "" {
			target = s.Key
		}

		merged[s.Key] = SecretWithValue{
			SecretMeta: SecretMeta{
				ID:            s.ID,
				Name:          s.Key,
				SecretType:    secretType,
				Target:        target,
				Scope:         s.Scope,
				ScopeID:       s.ScopeID,
				Description:   s.Description,
				InjectionMode: s.InjectionMode,
				SecretRef:     secretRef,
				AllowProgeny:  s.AllowProgeny,
				Version:       s.Version,
				Created:       s.Created,
				Updated:       s.Updated,
				CreatedBy:     s.CreatedBy,
				UpdatedBy:     s.UpdatedBy,
			},
			Value: value,
		}
	}

	// Progeny secret resolution: when the caller is an agent with ancestry,
	// include user-scoped secrets marked allowProgeny whose creator is in the
	// ancestry chain. These are added at user-scope precedence.
	if opts != nil && len(opts.AgentAncestry) > 0 {
		progenySecrets, err := b.store.ListProgenySecrets(ctx, opts.AgentAncestry)
		if err != nil {
			return nil, err
		}
		for _, s := range progenySecrets {
			if _, exists := merged[s.Key]; exists {
				continue
			}
			if s.SecretType == store.SecretTypeInternal || !DeliverableType(s.SecretType) {
				continue
			}

			meta := fromStoreSecretMeta(&s)
			if shadowed.ShadowsProgeny(*meta) {
				continue
			}

			// Verify access via the policy engine. With no checker configured,
			// a progeny secret is excluded rather than included by default:
			// the caller must supply an explicit policy decision before any
			// progeny value is read.
			if opts.AuthzCheck == nil || !opts.AuthzCheck(*meta) {
				continue
			}
			if opts.DropReservedFileTargets && IsReservedNonHubSecret(s.Scope, s.Key, s.SecretType, s.Target) {
				if opts.OnReservedFileTargetSkipped != nil {
					opts.OnReservedFileTargetSkipped(*meta)
				}
				continue
			}

			// Read value from GCP SM, preferring stored SecretRef
			var value string
			var secretRef string
			if smPath, ok := extractGCPSMPath(s.SecretRef); ok {
				value, err = b.accessLatestVersionByPath(ctx, smPath)
				secretRef = smPath
			} else {
				var smName string
				value, smName, err = b.accessSecretByComputedName(ctx, s.Key, s.Scope, s.ScopeID)
				secretRef = b.smSecretPath(smName)
			}
			if err != nil {
				// Only NotFound stays soft (deleted after listing); all other
				// Secret Manager errors fail resolution closed.
				if status.Code(err) == codes.NotFound {
					continue
				}
				return nil, b.wrapResolveAccessError(s.Scope, s.Key, err)
			}
			cur, err := b.store.GetSecret(ctx, s.Key, s.Scope, s.ScopeID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if recordGenerationChanged(cur, *meta) || !DeliverableType(cur.SecretType) {
				continue
			}

			secretType := s.SecretType
			if secretType == "" {
				secretType = store.SecretTypeEnvironment
			}
			target := s.Target
			if target == "" {
				target = s.Key
			}

			merged[s.Key] = SecretWithValue{
				SecretMeta: SecretMeta{
					ID:            s.ID,
					Name:          s.Key,
					SecretType:    secretType,
					Target:        target,
					Scope:         s.Scope,
					ScopeID:       s.ScopeID,
					Description:   s.Description,
					InjectionMode: s.InjectionMode,
					SecretRef:     secretRef,
					AllowProgeny:  s.AllowProgeny,
					Version:       s.Version,
					Created:       s.Created,
					Updated:       s.Updated,
					CreatedBy:     s.CreatedBy,
					UpdatedBy:     s.UpdatedBy,
				},
				Value: value,
			}
		}
	}

	result := make([]SecretWithValue, 0, len(merged))
	for _, sv := range merged {
		result = append(result, sv)
	}
	return DeduplicateByTarget(result), nil
}

// wrapResolveAccessError wraps a non-NotFound Secret Manager access error
// returned during Resolve so callers can detect it via errors.Is(err,
// ErrValueAccess) and, for permission failures, errors.As(err, &permErr).
// It names only the secret scope and key, never any secret value.
func (b *GCPBackend) wrapResolveAccessError(scope, key string, err error) error {
	if permErr := b.wrapGCPError(err, "access secret"); permErr != nil {
		return fmt.Errorf("%w: %s/%s: %w", ErrValueAccess, scope, key, permErr)
	}
	return fmt.Errorf("%w: %s/%s: %w", ErrValueAccess, scope, key, err)
}

// accessLatestVersion retrieves the latest version of a secret from GCP SM.
func (b *GCPBackend) accessLatestVersion(ctx context.Context, smSecretName string) (string, error) {
	return b.accessLatestVersionByPath(ctx, b.smSecretPath(smSecretName))
}

// AccessSecretValueByRef retrieves a secret value using a full GCP SM resource path.
// The path should be in the form "projects/{project}/secrets/{name}".
// This is used during migration to read values from old GCP SM secrets.
func (b *GCPBackend) AccessSecretValueByRef(ctx context.Context, smPath string) (string, error) {
	val, err := b.accessLatestVersionByPath(ctx, smPath)
	if err != nil {
		return "", fmt.Errorf("failed to access secret at %s: %w", smPath, err)
	}
	return val, nil
}

// secretNamePrefix returns the hub-scoped prefix prepended to every GCP SM
// secret ID this backend writes (all scopes, including hub). It is the single
// place the prefix formula is computed (ptone/scion#2152): every caller that
// needs the prefix — naming, migration, IAM-grant hints — goes through
// gcpSecretName / SecretNamePrefixForHubID rather than recomputing it.
//
// Format: "scion-" + first 12 hex chars of sha256(raw hubID bytes) + "-".
// The hubID is hashed as-is (no lowercasing, sanitizing, or trimming) so that
// distinct hub IDs never collide and the fixed-length hex digest can never
// become a prefix of another hub's. The result always ends in "-", so an
// operator's IAM condition of the form
// resource.name.startsWith("projects/<NUMBER>/secrets/scion-<h12>-") only ever
// matches this hub's secrets.
//
// There is intentionally no override or enable/disable setting: hub-scoped
// names are on by default for every hub, and deployment tooling (Terraform)
// computes the identical formula from hub_id to build the matching IAM
// condition.
func (b *GCPBackend) secretNamePrefix() string {
	return SecretNamePrefixForHubID(b.hubID)
}

// SecretNamePrefixForHubID computes the hub-prefix formula
// (ptone/scion#2152) — "scion-" + first 12 hex chars of sha256(hubID) + "-" —
// without requiring a constructed GCPBackend. Exported so callers that only
// need to report the prefix a resolved hub ID would produce (e.g. `hub
// secret migrate`) don't have to duplicate the formula.
func SecretNamePrefixForHubID(hubID string) string {
	hash := sha256.Sum256([]byte(hubID))
	return "scion-" + hex.EncodeToString(hash[:6]) + "-" // 6 bytes = 12 hex chars
}

// ExternalSecretName returns the GCP Secret Manager secret ID for the given
// scion secret identity. Used by post-commit cleanup error logs so operators
// can locate and remove orphaned secrets if automated deletion fails.
func (b *GCPBackend) ExternalSecretName(name, scope, scopeID string) string {
	return b.gcpSecretName(name, scope, scopeID)
}

// gcpSecretName builds a sanitized GCP SM secret ID from the scion secret
// identity, using the hub-prefixed naming scheme.
// Format: {secretNamePrefix()}{scope}-{sha256(hubID:scopeID)[:12]}-{name}
// The hubID is combined with the scopeID before hashing to ensure uniqueness
// across hub instances sharing the same GCP project, independent of the
// hub-prefix segment (which only depends on hubID).
//
// If the raw name would exceed GCP SM's 255-character secret ID limit even
// after sanitization, a short content-hash suffix is appended at the
// truncation point instead of plain-truncating so distinct long names do not
// collide at byte 255.
func (b *GCPBackend) gcpSecretName(name, scope, scopeID string) string {
	combined := b.hubID + ":" + scopeID
	hash := sha256.Sum256([]byte(combined))
	shortHash := hex.EncodeToString(hash[:6]) // 6 bytes = 12 hex chars
	raw := fmt.Sprintf("%s%s-%s-%s", b.secretNamePrefix(), scope, shortHash, name)
	sanitized := invalidSecretIDChars.ReplaceAllString(raw, "-")
	if len(sanitized) <= 255 {
		return sanitized
	}
	contentHash := sha256.Sum256([]byte(sanitized))
	suffix := "-" + hex.EncodeToString(contentHash[:4]) // 4 bytes = 8 hex chars, plus "-" = 9
	return sanitized[:255-len(suffix)] + suffix
}

// accessSecretByComputedName reads a secret from GCP SM using its computed
// hub-prefixed name. It is used whenever a secret must be looked up without a
// stored DB SecretRef to guide the lookup (a DB-less recovery read, or a
// record without a stored gcpsm: ref). Returns the value and the GCP SM secret
// ID that resolved it.
func (b *GCPBackend) accessSecretByComputedName(ctx context.Context, name, scope, scopeID string) (value, smName string, err error) {
	prefixedName := b.gcpSecretName(name, scope, scopeID)
	value, err = b.accessLatestVersion(ctx, prefixedName)
	if err != nil {
		return "", "", err
	}
	return value, prefixedName, nil
}

// invalidSecretIDChars matches characters not allowed in GCP SM secret IDs
// ([a-zA-Z0-9_-], 1-255 chars).
var invalidSecretIDChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// sanitizeLabel ensures a GCP label value is valid.
// Label values must match [a-z0-9_-] and be at most 63 chars.
func sanitizeLabel(s string) string {
	s = strings.ToLower(s)
	s = invalidSecretIDChars.ReplaceAllString(s, "-")
	if len(s) > 63 {
		s = s[:63]
	}
	return s
}

// buildLabels constructs the GCP SM labels map for a secret.
// For user-scoped secrets with a known email, a scion-userid label is added.
// For agent-scoped secrets with a known project ID, a scion-project-id label is added.
// The scion-hub-name label allows filtering secrets by hub in the GCP console.
func buildLabels(input *SetSecretInput, target, hubName string) map[string]string {
	labels := map[string]string{
		"scion-scope":    sanitizeLabel(input.Scope),
		"scion-scope-id": sanitizeLabel(input.ScopeID),
		"scion-type":     sanitizeLabel(input.SecretType),
		"scion-name":     sanitizeLabel(input.Name),
		"scion-target":   sanitizeLabel(target),
		"scion-hub-name": sanitizeLabel(hubName),
	}
	if input.Scope == ScopeUser && input.UserEmail != "" {
		labels["scion-userid"] = sanitizeLabel(input.UserEmail)
	}
	if input.Scope == ScopeAgent && input.ProjectID != "" {
		labels["scion-project-id"] = sanitizeLabel(input.ProjectID)
	}
	return labels
}

// wrapGCPError checks whether err is a gRPC PermissionDenied error and returns
// a *PermissionError so that HTTP handlers can return 403 instead of 500. The
// returned error carries this backend's hub prefix and project ID so
// PermissionError.Error() can suggest a least-privilege, hub-scoped
// conditioned IAM grant (ptone/scion#2152) instead of only the broad
// project-wide role. Returns nil for all other error codes, enabling the
// idiomatic "if permErr := b.wrapGCPError(...); permErr != nil" pattern.
func (b *GCPBackend) wrapGCPError(err error, operation string) error {
	if status.Code(err) == codes.PermissionDenied {
		return &PermissionError{
			Operation: operation,
			Err:       err,
			HubPrefix: b.secretNamePrefix(),
			ProjectID: b.projectID,
		}
	}
	return nil
}

// resolveHubName returns the hub name (a lowercase DNS label) if set, falling back to the machine hostname.
func (b *GCPBackend) resolveHubName() string {
	b.mu.RLock()
	name := b.hubName
	b.mu.RUnlock()
	if name != "" {
		return name
	}
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}
