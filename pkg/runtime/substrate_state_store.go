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

package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

const (
	substrateStateSecretPrefix   = "scion-substrate-actor-"
	substrateStateSecretType     = corev1.SecretType("scion.dev/substrate-actor-state")
	substrateStateLabelManagedBy = "app.kubernetes.io/managed-by"
	substrateStateManagedByValue = "scion-substrate-broker"
	substrateStateLabelKind      = "scion.dev/substrate-state"
	substrateStateKindActor      = "actor"
	substrateStateLabelAtespace  = "scion.dev/atespace"
	substrateStateSchemaVersion  = "1"

	substrateStateKeyVersion      = "schema_version"
	substrateStateKeyActorID      = "actor_id"
	substrateStateKeyActorUID     = "actor_uid"
	substrateStateKeyRecord       = "record.json"
	substrateStateKeyControlToken = "control_token"
	substrateStateKeyExecSecrets  = "exec_secrets.json"

	substrateStateStartupTimeout   = 30 * time.Second
	substrateStateDeleteTimeout    = 15 * time.Second
	substrateStateRedactionTimeout = 5 * time.Second
	maxStateMutationAttempts       = 5
)

// Package vars (not consts) so unit tests can exercise pagination caps,
// page boundaries, and size budgets without allocating huge fixtures.
var (
	maxPersistedExecSecretsBytes = 512 * 1024 // 512 KiB budget, leaving ample headroom under Kubernetes's 1 MiB Secret limit
	maxPersistedSecretTotalBytes = 900 * 1024 // 900 KiB total data budget across all Secret keys
	substrateStateListPageSize   = int64(500)
	maxSubstrateStateListPages   = 1000
)

// substrateActorState is the persisted bundle of per-actor Substrate broker
// state stored atomically for a single actor across restarts and replicas.
type substrateActorState struct {
	ActorID      string
	ActorUID     string
	Record       *substrateAgentRecord
	ControlToken string
	ExecSecrets  map[string]string
}

// substrateStateVersion identifies the specific persisted object revision
// produced by Save, used for optimistic-concurrency conditional rollback.
type substrateStateVersion struct {
	ObjectUID       types.UID
	ResourceVersion string
}

// substrateDeleteOptions configures conditional deletion of a persisted actor
// state Secret.
type substrateDeleteOptions struct {
	// ActorUID is the UID of the actor incarnation that was observed or
	// deleted. When non-empty, Delete refuses to remove a Secret carrying a
	// different non-empty stored ActorUID.
	ActorUID string
	// RunID, when non-empty, prevents deleting a Secret whose persisted record
	// carries a different non-empty scion.run_id label.
	RunID string
	// IsLiveUID, required when ActorUID is empty and the persisted Secret
	// carries a non-empty stored ActorUID, checks whether that stored UID is
	// currently a live actor before deleting the Secret. Returning (true, nil)
	// or any error leaves the Secret intact (fail closed).
	IsLiveUID func(ctx context.Context, uid string) (bool, error)
}

// substrateStateStore persists per-actor Substrate broker state outside
// process memory and coordinates state across multiple broker replicas.
type substrateStateStore interface {
	// Key returns a stable identifier for this store (e.g. "k8s:<namespace>")
	// used to scope local cache eviction so one store never evicts entries
	// belonging to another store or in-memory-only test fixtures.
	Key() string
	// LoadAll returns all persisted actor states managed by this store.
	LoadAll(ctx context.Context) ([]*substrateActorState, error)
	// LoadByAtespace returns all persisted actor states whose actor ID
	// belongs to atespace ("<atespace>/<actor>").
	LoadByAtespace(ctx context.Context, atespace string) ([]*substrateActorState, error)
	// LoadByID returns the persisted state for id ("<atespace>/<actor>"), or
	// (nil, nil) if no persisted entry exists.
	LoadByID(ctx context.Context, id string) (*substrateActorState, error)
	// Save atomically creates or updates the persisted state for state.ActorID
	// and returns the resulting object version for conditional rollback.
	Save(ctx context.Context, state *substrateActorState) (*substrateStateVersion, error)
	// Rollback conditionally reverts (when restoreState != nil) or deletes
	// (when restoreState == nil) the persisted state for id ONLY if the
	// existing Secret still matches expectedVersion (when fields are
	// non-empty), expectedActorUID, and expectedControlToken. It never creates
	// a missing Secret and never overwrites a newer incarnation's or peer
	// replica's write. Returns (true, nil) only when rollback actually mutated
	// the store.
	Rollback(ctx context.Context, id string, expectedVersion *substrateStateVersion, expectedActorUID, expectedControlToken string, restoreState *substrateActorState) (bool, error)
	// Delete conditionally removes the persisted state for id. Returns
	// (deleted, deletedUID, err) where deleted is true only when this call
	// actually removed the Secret (deletedUID is the stored actor_uid that was
	// removed). Missing entries or entries owned by another live incarnation
	// return (false, "", nil).
	Delete(ctx context.Context, id string, opts substrateDeleteOptions) (deleted bool, deletedUID string, err error)
}

// k8sSubstrateStateStore backs substrateStateStore with one Kubernetes Secret
// per Substrate actor in a single namespace (defaulting to the broker pod's
// own namespace, or V1SubstrateConfig.StateNamespace when explicitly set).
// Storing one Secret per actor keeps record, control_token, and exec_secrets
// atomic in a single etcd write, avoids Kubernetes's 1 MiB per-object ceiling
// across large actor fleets, and eliminates cross-actor write contention under
// multi-replica broker deployments.
type k8sSubstrateStateStore struct {
	client    kubernetes.Interface
	namespace string
}

func newK8sSubstrateStateStore(client kubernetes.Interface, namespace string) *k8sSubstrateStateStore {
	return &k8sSubstrateStateStore{
		client:    client,
		namespace: namespace,
	}
}

func (s *k8sSubstrateStateStore) Key() string {
	return "k8s:" + s.namespace
}

// substrateActorSecretName returns the deterministic Kubernetes Secret name
// for an actor ID ("<atespace>/<actor>"). "scion-substrate-actor-" (22 chars)
// plus 32 lowercase hex chars (128 bits of SHA-256) is 54 chars — always a
// valid DNS-1123 label and subdomain regardless of actor name length.
func substrateActorSecretName(id string) string {
	sum := sha256.Sum256([]byte(id))
	return substrateStateSecretPrefix + hex.EncodeToString(sum[:])[:32]
}

// isValidK8sLabelValue reports whether v satisfies Kubernetes's label value
// syntax (<= 63 chars, [A-Za-z0-9._-], starting and ending with alphanumeric;
// empty is invalid here because we only attach non-empty labels).
func isValidK8sLabelValue(v string) bool {
	if len(v) == 0 || len(v) > 63 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum {
			continue
		}
		if (c == '-' || c == '_' || c == '.') && i > 0 && i < len(v)-1 {
			continue
		}
		return false
	}
	return true
}

func isSubstrateStateSecret(sec *corev1.Secret) bool {
	return sec != nil &&
		sec.Type == substrateStateSecretType &&
		sec.Labels[substrateStateLabelKind] == substrateStateKindActor
}

func encodeSubstrateActorState(state *substrateActorState) (data map[string][]byte, labels map[string]string, droppedSecrets, execLimitBytes int, err error) {
	if state == nil {
		return nil, nil, 0, 0, fmt.Errorf("substrate: actor state is nil")
	}
	atespace, _, err := splitSubstrateID(state.ActorID)
	if err != nil {
		return nil, nil, 0, 0, err
	}

	data = map[string][]byte{
		substrateStateKeyVersion: []byte(substrateStateSchemaVersion),
		substrateStateKeyActorID: []byte(state.ActorID),
	}
	if state.ActorUID != "" {
		data[substrateStateKeyActorUID] = []byte(state.ActorUID)
	}
	if state.ControlToken != "" {
		data[substrateStateKeyControlToken] = []byte(state.ControlToken)
	}
	if state.Record != nil {
		recBytes, merr := json.Marshal(state.Record)
		if merr != nil {
			return nil, nil, 0, 0, fmt.Errorf("substrate: encode agent record for %s: %w", state.ActorID, merr)
		}
		data[substrateStateKeyRecord] = recBytes
	}
	if len(state.ExecSecrets) > 0 {
		execBudget := maxPersistedExecSecretsBytes
		if maxPersistedSecretTotalBytes > 0 {
			nonSecretBytes := len(substrateStateKeyExecSecrets)
			for k, v := range data {
				nonSecretBytes += len(k) + len(v)
			}
			remaining := maxPersistedSecretTotalBytes - nonSecretBytes
			if remaining < 0 {
				remaining = 0
			}
			if remaining < execBudget {
				execBudget = remaining
			}
		}
		execLimitBytes = execBudget
		secBytes, dropped, serr := encodePersistedExecSecrets(state.ExecSecrets, execBudget)
		if serr != nil {
			return nil, nil, 0, 0, fmt.Errorf("substrate: encode exec redaction secrets for %s: %w", state.ActorID, serr)
		}
		droppedSecrets = dropped
		if len(secBytes) > 0 {
			data[substrateStateKeyExecSecrets] = secBytes
		}
	}

	labels = map[string]string{
		substrateStateLabelManagedBy: substrateStateManagedByValue,
		substrateStateLabelKind:      substrateStateKindActor,
	}
	if isValidK8sLabelValue(atespace) {
		labels[substrateStateLabelAtespace] = atespace
	}
	return data, labels, droppedSecrets, execLimitBytes, nil
}

func isPriorExecSecretKey(k string) bool {
	return strings.HasPrefix(k, "prior:") || strings.HasPrefix(k, "prior#")
}

// encodePersistedExecSecrets filters secrets to values long enough for
// redactEnvValues (len >= envValueRedactionFloor), deduplicates identical
// values across distinct labels so large credentials are never double-counted,
// and bounds the JSON encoding to maxBytes so a multi-MiB file secret cannot
// push the per-actor Secret past Kubernetes's 1 MiB object size limit. When
// trimming is needed, smaller current-run credentials are preserved ahead of
// prior-run entries and huge blobs. Never embeds secret values in returned
// errors.
func encodePersistedExecSecrets(secrets map[string]string, maxBytes int) ([]byte, int, error) {
	// Deduplicate identical secret values, preferring current-run keys over
	// prior-run keys and lexicographically smaller keys for determinism.
	keyByVal := make(map[string]string, len(secrets))
	for k, v := range secrets {
		if len(v) < envValueRedactionFloor {
			continue
		}
		prevKey, exists := keyByVal[v]
		if !exists {
			keyByVal[v] = k
			continue
		}
		kPrior := isPriorExecSecretKey(k)
		prevPrior := isPriorExecSecretKey(prevKey)
		if (!kPrior && prevPrior) || (kPrior == prevPrior && k < prevKey) {
			keyByVal[v] = k
		}
	}
	if len(keyByVal) == 0 {
		return nil, 0, nil
	}
	if maxBytes <= 0 {
		return nil, len(keyByVal), nil
	}

	filtered := make(map[string]string, len(keyByVal))
	for v, k := range keyByVal {
		filtered[k] = v
	}

	encoded, err := json.Marshal(filtered)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal exec secrets map")
	}
	if len(encoded) <= maxBytes {
		return encoded, 0, nil
	}

	type entry struct {
		key     string
		val     string
		isPrior bool
	}
	entries := make([]entry, 0, len(filtered))
	for k, v := range filtered {
		entries = append(entries, entry{
			key:     k,
			val:     v,
			isPrior: isPriorExecSecretKey(k),
		})
	}
	// Prefer current-run entries over rotated prior entries, and shorter
	// token/API-key entries over multi-hundred-KiB file payloads.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].isPrior != entries[j].isPrior {
			return !entries[i].isPrior
		}
		if len(entries[i].val) != len(entries[j].val) {
			return len(entries[i].val) < len(entries[j].val)
		}
		return entries[i].key < entries[j].key
	})

	kept := make(map[string]string, len(entries))
	usedBytes := 2 // "{}"
	dropped := 0
	for _, e := range entries {
		kb, kerr := json.Marshal(e.key)
		vb, verr := json.Marshal(e.val)
		if kerr != nil || verr != nil {
			dropped++
			continue
		}
		entrySize := len(kb) + 1 + len(vb) // "key":value
		if len(kept) > 0 {
			entrySize++ // leading comma
		}
		if usedBytes+entrySize > maxBytes {
			dropped++
			continue
		}
		kept[e.key] = e.val
		usedBytes += entrySize
	}
	if len(kept) == 0 {
		return nil, dropped, nil
	}
	bounded, err := json.Marshal(kept)
	if err != nil {
		return nil, dropped, fmt.Errorf("marshal bounded exec secrets map")
	}
	return bounded, dropped, nil
}

func decodeSubstrateActorState(sec *corev1.Secret) (*substrateActorState, error) {
	if !isSubstrateStateSecret(sec) {
		return nil, fmt.Errorf("secret %s is not a substrate actor state secret", sec.Name)
	}
	version := string(sec.Data[substrateStateKeyVersion])
	if version != substrateStateSchemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %q", version)
	}
	actorID := string(sec.Data[substrateStateKeyActorID])
	if _, _, err := splitSubstrateID(actorID); err != nil {
		return nil, fmt.Errorf("invalid actor_id: %w", err)
	}
	if wantName := substrateActorSecretName(actorID); sec.Name != wantName {
		return nil, fmt.Errorf("secret name %q does not match actor_id hash %q", sec.Name, wantName)
	}

	st := &substrateActorState{
		ActorID:      actorID,
		ActorUID:     string(sec.Data[substrateStateKeyActorUID]),
		ControlToken: string(sec.Data[substrateStateKeyControlToken]),
	}
	if rawRec := sec.Data[substrateStateKeyRecord]; len(rawRec) > 0 {
		var rec substrateAgentRecord
		if err := json.Unmarshal(rawRec, &rec); err != nil {
			return nil, fmt.Errorf("decode record.json: %w", err)
		}
		if rec.Atespace == "" || rec.ActorName == "" {
			if atespace, actorName, splitErr := splitSubstrateID(actorID); splitErr == nil {
				if rec.Atespace == "" {
					rec.Atespace = atespace
				}
				if rec.ActorName == "" {
					rec.ActorName = actorName
				}
			}
		}
		st.Record = &rec
	}
	if rawSec := sec.Data[substrateStateKeyExecSecrets]; len(rawSec) > 0 {
		var secMap map[string]string
		if err := json.Unmarshal(rawSec, &secMap); err != nil {
			// Do not wrap json error directly in case an encoding snippet
			// echoes a fragment of secret material.
			return nil, fmt.Errorf("decode exec_secrets.json: invalid JSON")
		}
		st.ExecSecrets = secMap
	}
	return st, nil
}

func (s *k8sSubstrateStateStore) Save(ctx context.Context, state *substrateActorState) (*substrateStateVersion, error) {
	data, labels, droppedSecrets, execLimitBytes, err := encodeSubstrateActorState(state)
	if err != nil {
		return nil, err
	}
	if droppedSecrets > 0 {
		runtimeLog().Warn("substrate: omitted oversized exec redaction entries from persisted state secret",
			"actor", state.ActorID, "dropped_count", droppedSecrets, "limit_bytes", execLimitBytes)
	}

	name := substrateActorSecretName(state.ActorID)
	secretsClient := s.client.CoreV1().Secrets(s.namespace)

	for attempt := 0; attempt < maxStateMutationAttempts; attempt++ {
		desired := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: s.namespace,
				Labels:    maps.Clone(labels),
			},
			Type: substrateStateSecretType,
			Data: data,
		}
		created, cerr := secretsClient.Create(ctx, desired, metav1.CreateOptions{})
		if cerr == nil {
			return &substrateStateVersion{
				ObjectUID:       created.UID,
				ResourceVersion: created.ResourceVersion,
			}, nil
		}
		if !k8serrors.IsAlreadyExists(cerr) {
			return nil, fmt.Errorf("substrate: create persisted state secret %s/%s: %w", s.namespace, name, cerr)
		}

		existing, gerr := secretsClient.Get(ctx, name, metav1.GetOptions{})
		if k8serrors.IsNotFound(gerr) {
			// Deleted concurrently between Create(AlreadyExists) and Get; retry.
			continue
		}
		if gerr != nil {
			return nil, fmt.Errorf("substrate: get persisted state secret %s/%s for update: %w", s.namespace, name, gerr)
		}
		if !isSubstrateStateSecret(existing) {
			return nil, fmt.Errorf("substrate: refusing to overwrite non-state secret %s/%s", s.namespace, name)
		}

		updated := existing.DeepCopy()
		updated.Labels = maps.Clone(labels)
		updated.Data = data
		saved, uerr := secretsClient.Update(ctx, updated, metav1.UpdateOptions{})
		if uerr == nil {
			return &substrateStateVersion{
				ObjectUID:       saved.UID,
				ResourceVersion: saved.ResourceVersion,
			}, nil
		}
		if k8serrors.IsConflict(uerr) || k8serrors.IsNotFound(uerr) {
			continue
		}
		return nil, fmt.Errorf("substrate: update persisted state secret %s/%s: %w", s.namespace, name, uerr)
	}
	return nil, fmt.Errorf("substrate: save persisted state secret %s/%s: exceeded %d conflict retries", s.namespace, name, maxStateMutationAttempts)
}

func secretDeleteOptions(sec *corev1.Secret) metav1.DeleteOptions {
	opts := metav1.DeleteOptions{}
	if sec.UID != "" || sec.ResourceVersion != "" {
		pre := &metav1.Preconditions{}
		if sec.UID != "" {
			uid := sec.UID
			pre.UID = &uid
		}
		if sec.ResourceVersion != "" {
			rv := sec.ResourceVersion
			pre.ResourceVersion = &rv
		}
		opts.Preconditions = pre
	}
	return opts
}

func (s *k8sSubstrateStateStore) Rollback(ctx context.Context, id string, expectedVersion *substrateStateVersion, expectedActorUID, expectedControlToken string, restoreState *substrateActorState) (bool, error) {
	if _, _, err := splitSubstrateID(id); err != nil {
		return false, err
	}
	name := substrateActorSecretName(id)
	secretsClient := s.client.CoreV1().Secrets(s.namespace)

	existing, gerr := secretsClient.Get(ctx, name, metav1.GetOptions{})
	if k8serrors.IsNotFound(gerr) {
		// Actor state was deleted concurrently; never resurrect it.
		return false, nil
	}
	if gerr != nil {
		return false, fmt.Errorf("substrate: get persisted state secret %s/%s for rollback: %w", s.namespace, name, gerr)
	}
	if !isSubstrateStateSecret(existing) {
		return false, fmt.Errorf("substrate: refusing to roll back non-state secret %s/%s", s.namespace, name)
	}
	if string(existing.Data[substrateStateKeyActorUID]) != expectedActorUID ||
		string(existing.Data[substrateStateKeyControlToken]) != expectedControlToken {
		// Another incarnation or replica already replaced the Secret; leave it intact.
		return false, nil
	}
	if expectedVersion != nil {
		if expectedVersion.ObjectUID != "" && existing.UID != expectedVersion.ObjectUID {
			return false, nil
		}
		if expectedVersion.ResourceVersion != "" && existing.ResourceVersion != expectedVersion.ResourceVersion {
			return false, nil
		}
	}

	if restoreState == nil {
		derr := secretsClient.Delete(ctx, name, secretDeleteOptions(existing))
		if derr == nil {
			return true, nil
		}
		if k8serrors.IsNotFound(derr) || k8serrors.IsConflict(derr) {
			return false, nil
		}
		return false, fmt.Errorf("substrate: delete persisted state secret %s/%s for rollback: %w", s.namespace, name, derr)
	}

	data, labels, droppedSecrets, execLimitBytes, err := encodeSubstrateActorState(restoreState)
	if err != nil {
		return false, err
	}
	if droppedSecrets > 0 {
		runtimeLog().Warn("substrate: omitted oversized exec redaction entries from rolled-back state secret",
			"actor", restoreState.ActorID, "dropped_count", droppedSecrets, "limit_bytes", execLimitBytes)
	}

	updated := existing.DeepCopy()
	updated.Labels = maps.Clone(labels)
	updated.Data = data
	if _, uerr := secretsClient.Update(ctx, updated, metav1.UpdateOptions{}); uerr != nil {
		if k8serrors.IsConflict(uerr) || k8serrors.IsNotFound(uerr) {
			return false, nil
		}
		return false, fmt.Errorf("substrate: update persisted state secret %s/%s for rollback: %w", s.namespace, name, uerr)
	}
	return true, nil
}

func (s *k8sSubstrateStateStore) Delete(ctx context.Context, id string, opts substrateDeleteOptions) (bool, string, error) {
	if _, _, err := splitSubstrateID(id); err != nil {
		return false, "", err
	}
	name := substrateActorSecretName(id)
	secretsClient := s.client.CoreV1().Secrets(s.namespace)

	for attempt := 0; attempt < maxStateMutationAttempts; attempt++ {
		existing, gerr := secretsClient.Get(ctx, name, metav1.GetOptions{})
		if k8serrors.IsNotFound(gerr) {
			return false, "", nil
		}
		if gerr != nil {
			return false, "", fmt.Errorf("substrate: get persisted state secret %s/%s for delete: %w", s.namespace, name, gerr)
		}
		if !isSubstrateStateSecret(existing) {
			return false, "", fmt.Errorf("substrate: refusing to delete non-state secret %s/%s", s.namespace, name)
		}
		storedUID := string(existing.Data[substrateStateKeyActorUID])
		if opts.ActorUID != "" && storedUID != "" && storedUID != opts.ActorUID {
			// Another incarnation with a different actor UID now owns this
			// Secret; leave it intact.
			return false, "", nil
		}
		if opts.RunID != "" {
			if rawRec := existing.Data[substrateStateKeyRecord]; len(rawRec) > 0 {
				var rec substrateAgentRecord
				if json.Unmarshal(rawRec, &rec) == nil {
					if storedRunID := rec.Labels[api.LabelRunID]; storedRunID != "" && storedRunID != opts.RunID {
						return false, "", nil
					}
				}
			}
		}
		if opts.ActorUID == "" {
			if storedUID != "" {
				// This Delete never observed or deleted an actor incarnation
				// (e.g. GetActor + DeleteActor both returned NotFound). Before
				// removing a Secret carrying a stored UID, confirm that UID is
				// not a live actor created concurrently at the same name.
				if opts.IsLiveUID == nil {
					return false, "", fmt.Errorf("substrate: refusing unguarded delete of persisted state secret %s/%s with actor_uid %q", s.namespace, name, storedUID)
				}
				live, lerr := opts.IsLiveUID(ctx, storedUID)
				if lerr != nil {
					return false, "", fmt.Errorf("substrate: verify actor %s liveness before deleting persisted state: %w", id, lerr)
				}
				if live {
					return false, "", nil
				}
			}
		}

		derr := secretsClient.Delete(ctx, name, secretDeleteOptions(existing))
		if derr == nil {
			return true, storedUID, nil
		}
		if k8serrors.IsNotFound(derr) {
			return false, "", nil
		}
		if k8serrors.IsConflict(derr) {
			continue
		}
		return false, "", fmt.Errorf("substrate: delete persisted state secret %s/%s: %w", s.namespace, name, derr)
	}
	return false, "", fmt.Errorf("substrate: delete persisted state secret %s/%s: exceeded %d conflict retries", s.namespace, name, maxStateMutationAttempts)
}

func (s *k8sSubstrateStateStore) LoadByID(ctx context.Context, id string) (*substrateActorState, error) {
	if _, _, err := splitSubstrateID(id); err != nil {
		return nil, err
	}
	name := substrateActorSecretName(id)
	sec, err := s.client.CoreV1().Secrets(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("substrate: get persisted state secret %s/%s: %w", s.namespace, name, err)
	}
	st, err := decodeSubstrateActorState(sec)
	if err != nil {
		return nil, fmt.Errorf("substrate: decode persisted state secret %s/%s: %w", s.namespace, name, err)
	}
	if st.ActorID != id {
		return nil, fmt.Errorf("substrate: persisted state secret %s/%s actor_id %q does not match requested %q", s.namespace, name, st.ActorID, id)
	}
	return st, nil
}

func (s *k8sSubstrateStateStore) LoadAll(ctx context.Context) ([]*substrateActorState, error) {
	return s.listStates(ctx, "")
}

func (s *k8sSubstrateStateStore) LoadByAtespace(ctx context.Context, atespace string) ([]*substrateActorState, error) {
	return s.listStates(ctx, atespace)
}

func (s *k8sSubstrateStateStore) listStates(ctx context.Context, atespace string) ([]*substrateActorState, error) {
	selector := substrateStateLabelKind + "=" + substrateStateKindActor
	if atespace != "" && isValidK8sLabelValue(atespace) {
		selector += "," + substrateStateLabelAtespace + "=" + atespace
	}

	var states []*substrateActorState
	cont := ""
	for page := 0; ; page++ {
		if page >= maxSubstrateStateListPages {
			return nil, fmt.Errorf("substrate: list persisted state secrets in %s: exceeded %d pages", s.namespace, maxSubstrateStateListPages)
		}
		list, err := s.client.CoreV1().Secrets(s.namespace).List(ctx, metav1.ListOptions{
			LabelSelector: selector,
			Limit:         substrateStateListPageSize,
			Continue:      cont,
		})
		if err != nil {
			return nil, fmt.Errorf("substrate: list persisted state secrets in %s: %w", s.namespace, err)
		}
		for i := range list.Items {
			sec := &list.Items[i]
			if !isSubstrateStateSecret(sec) {
				continue
			}
			st, derr := decodeSubstrateActorState(sec)
			if derr != nil {
				runtimeLog().Warn("substrate: skipping unreadable persisted actor state secret",
					"namespace", s.namespace, "secret", sec.Name, "error", derr)
				continue
			}
			if atespace != "" && !strings.HasPrefix(st.ActorID, atespace+"/") {
				continue
			}
			states = append(states, st)
		}
		next := list.Continue
		if next != "" && next == cont {
			return nil, fmt.Errorf("substrate: list persisted state secrets in %s: server returned a repeated continue token", s.namespace)
		}
		cont = next
		if cont == "" {
			break
		}
	}
	return states, nil
}

// ---------------------------------------------------------------------------
// Process-wide & isolated in-memory cache with generation-checked store sync
// ---------------------------------------------------------------------------

// Helper metadata guarding process-wide cache coherence under
// substrateAgentStateMu alongside substrateControlTokens,
// substrateAgentRecords, and substrateExecSecrets.
var (
	substrateActorIDToUID      = make(map[string]string)
	substrateStoreKeyByID      = make(map[string]string)
	substrateStagedExecSecrets = make(map[string]map[uint64]map[string]string)
	substrateNextStageID       uint64
	substrateStateGen          uint64
	substrateInFlightReads     int
	substrateEntryGen          = make(map[string]uint64)
	substrateDeletedGen        = make(map[string]uint64)
)

// substrateStateView exposes a uniform locked view of either the process-wide
// maps (when r.stateCache == nil) or an isolated replica cache (for HA tests).
type substrateStateView struct {
	controlTokens     map[string]string
	agentRecords      map[string]*substrateAgentRecord
	execSecrets       map[string]map[string]string
	stagedExecSecrets map[string]map[uint64]map[string]string
	nextStageID       *uint64
	inFlightCreates   map[uint64]substrateInFlightCreate
	inFlightCreateSeq *uint64
	actorIDToUID      map[string]string
	actorEgressUIDs   map[string]string
	storeKeyByID      map[string]string
	gen               *uint64
	inFlightReads     *int
	entryGen          map[string]uint64
	deletedGen        map[string]uint64
	preparedActors    map[string]bool
}

// substrateAgentStateCache holds an isolated in-memory state cache for a single
// broker replica (used in multi-replica HA tests so two SubstrateRuntime
// instances share zero process memory and coordinate solely through their
// shared substrateStateStore). Production runtimes leave SubstrateRuntime.stateCache
// nil so every instance in the same broker process shares the package-level
// maps across config changes (see substrateAgentStateMu's doc comment).
type substrateAgentStateCache struct {
	mu                sync.Mutex
	controlTokens     map[string]string
	agentRecords      map[string]*substrateAgentRecord
	execSecrets       map[string]map[string]string
	stagedExecSecrets map[string]map[uint64]map[string]string
	nextStageID       uint64
	inFlightCreates   map[uint64]substrateInFlightCreate
	inFlightCreateSeq uint64
	actorIDToUID      map[string]string
	actorEgressUIDs   map[string]string
	storeKeyByID      map[string]string
	gen               uint64
	inFlightReads     int
	entryGen          map[string]uint64
	deletedGen        map[string]uint64
	preparedActors    map[string]bool
}

func newIsolatedSubstrateStateCache() *substrateAgentStateCache {
	return &substrateAgentStateCache{
		controlTokens:     make(map[string]string),
		agentRecords:      make(map[string]*substrateAgentRecord),
		execSecrets:       make(map[string]map[string]string),
		stagedExecSecrets: make(map[string]map[uint64]map[string]string),
		inFlightCreates:   make(map[uint64]substrateInFlightCreate),
		actorIDToUID:      make(map[string]string),
		actorEgressUIDs:   make(map[string]string),
		storeKeyByID:      make(map[string]string),
		entryGen:          make(map[string]uint64),
		deletedGen:        make(map[string]uint64),
		preparedActors:    make(map[string]bool),
	}
}

func (c *substrateAgentStateCache) withLock(fn func(v *substrateStateView)) {
	if c == nil {
		substrateAgentStateMu.Lock()
		defer substrateAgentStateMu.Unlock()
		if substrateControlTokens == nil {
			substrateControlTokens = make(map[string]string)
		}
		if substrateAgentRecords == nil {
			substrateAgentRecords = make(map[string]*substrateAgentRecord)
		}
		if substrateExecSecrets == nil {
			substrateExecSecrets = make(map[string]map[string]string)
		}
		if substrateStagedExecSecrets == nil {
			substrateStagedExecSecrets = make(map[string]map[uint64]map[string]string)
		}
		if substrateInFlightCreates == nil {
			substrateInFlightCreates = make(map[uint64]substrateInFlightCreate)
		}
		if substrateActorIDToUID == nil {
			substrateActorIDToUID = make(map[string]string)
		}
		if substrateActorEgressUIDs == nil {
			substrateActorEgressUIDs = make(map[string]string)
		}
		if substrateStoreKeyByID == nil {
			substrateStoreKeyByID = make(map[string]string)
		}
		if substrateEntryGen == nil {
			substrateEntryGen = make(map[string]uint64)
		}
		if substrateDeletedGen == nil {
			substrateDeletedGen = make(map[string]uint64)
		}
		if substratePreparedActors == nil {
			substratePreparedActors = make(map[string]bool)
		}
		fn(&substrateStateView{
			controlTokens:     substrateControlTokens,
			agentRecords:      substrateAgentRecords,
			execSecrets:       substrateExecSecrets,
			stagedExecSecrets: substrateStagedExecSecrets,
			nextStageID:       &substrateNextStageID,
			inFlightCreates:   substrateInFlightCreates,
			inFlightCreateSeq: &substrateInFlightCreateSeq,
			actorIDToUID:      substrateActorIDToUID,
			actorEgressUIDs:   substrateActorEgressUIDs,
			storeKeyByID:      substrateStoreKeyByID,
			gen:               &substrateStateGen,
			inFlightReads:     &substrateInFlightReads,
			entryGen:          substrateEntryGen,
			deletedGen:        substrateDeletedGen,
			preparedActors:    substratePreparedActors,
		})
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(&substrateStateView{
		controlTokens:     c.controlTokens,
		agentRecords:      c.agentRecords,
		execSecrets:       c.execSecrets,
		stagedExecSecrets: c.stagedExecSecrets,
		nextStageID:       &c.nextStageID,
		inFlightCreates:   c.inFlightCreates,
		inFlightCreateSeq: &c.inFlightCreateSeq,
		actorIDToUID:      c.actorIDToUID,
		actorEgressUIDs:   c.actorEgressUIDs,
		storeKeyByID:      c.storeKeyByID,
		gen:               &c.gen,
		inFlightReads:     &c.inFlightReads,
		entryGen:          c.entryGen,
		deletedGen:        c.deletedGen,
		preparedActors:    c.preparedActors,
	})
}

func cloneSubstrateAgentRecord(rec *substrateAgentRecord) *substrateAgentRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	cp.Labels = maps.Clone(rec.Labels)
	return &cp
}

func upsertIntoStateView(v *substrateStateView, st *substrateActorState, storeKey string) {
	if st == nil || st.ActorID == "" {
		return
	}
	if oldUID := v.actorIDToUID[st.ActorID]; oldUID != "" && oldUID != st.ActorUID {
		delete(v.agentRecords, oldUID)
	}
	if st.ControlToken != "" {
		v.controlTokens[st.ActorID] = st.ControlToken
		if st.ActorUID != "" {
			delete(v.preparedActors, st.ActorUID)
		}
	} else {
		delete(v.controlTokens, st.ActorID)
	}
	if len(st.ExecSecrets) > 0 {
		v.execSecrets[st.ActorID] = maps.Clone(st.ExecSecrets)
	} else {
		delete(v.execSecrets, st.ActorID)
	}
	if st.ActorUID != "" && st.Record != nil {
		v.agentRecords[st.ActorUID] = cloneSubstrateAgentRecord(st.Record)
		v.actorIDToUID[st.ActorID] = st.ActorUID
	} else {
		if st.ActorUID != "" {
			delete(v.agentRecords, st.ActorUID)
		}
		delete(v.actorIDToUID, st.ActorID)
	}
	if storeKey != "" {
		v.storeKeyByID[st.ActorID] = storeKey
	}
}

// evictFromStateView removes id's cached entries unless actorUID is non-empty
// and disagrees with a newer incarnation cached under id. Returns true when
// id's top-level cache entry was evicted (or was already absent without a
// conflicting newer incarnation), and false when a newer incarnation was
// preserved.
func evictFromStateView(v *substrateStateView, id, actorUID string) bool {
	cachedUID := v.actorIDToUID[id]
	if actorUID != "" && cachedUID != "" && cachedUID != actorUID {
		// A newer actor incarnation owns id in cache; drop only the stale UID
		// record if it is still present and leave id's live metadata intact.
		delete(v.agentRecords, actorUID)
		delete(v.actorEgressUIDs, actorUID)
		delete(v.preparedActors, actorUID)
		return false
	}
	delete(v.controlTokens, id)
	delete(v.execSecrets, id)
	delete(v.actorIDToUID, id)
	delete(v.storeKeyByID, id)
	if actorUID != "" {
		delete(v.agentRecords, actorUID)
		delete(v.actorEgressUIDs, actorUID)
		delete(v.preparedActors, actorUID)
	}
	if cachedUID != "" {
		delete(v.agentRecords, cachedUID)
		delete(v.actorEgressUIDs, cachedUID)
		delete(v.preparedActors, cachedUID)
	}
	return true
}

func (c *substrateAgentStateCache) beginStoreRead() uint64 {
	var readGen uint64
	c.withLock(func(v *substrateStateView) {
		*v.inFlightReads++
		*v.gen++
		readGen = *v.gen
	})
	return readGen
}

func (c *substrateAgentStateCache) endStoreRead() {
	c.withLock(func(v *substrateStateView) {
		if *v.inFlightReads > 0 {
			*v.inFlightReads--
		}
		if *v.inFlightReads == 0 && len(v.deletedGen) > 0 {
			clear(v.deletedGen)
		}
	})
}

func (c *substrateAgentStateCache) recordLocalState(st *substrateActorState, storeKey string) {
	c.withLock(func(v *substrateStateView) {
		*v.gen++
		g := *v.gen
		v.entryGen[st.ActorID] = g
		delete(v.deletedGen, st.ActorID)
		upsertIntoStateView(v, st, storeKey)
	})
}

func (c *substrateAgentStateCache) deleteLocalState(id, actorUID string) {
	c.withLock(func(v *substrateStateView) {
		if !evictFromStateView(v, id, actorUID) {
			return
		}
		*v.gen++
		g := *v.gen
		delete(v.entryGen, id)
		if *v.inFlightReads > 0 {
			v.deletedGen[id] = g
		}
	})
}

func (c *substrateAgentStateCache) applyLoadedStates(storeKey, atespaceScope string, readGen uint64, states []*substrateActorState) {
	seen := make(map[string]bool, len(states))
	c.withLock(func(v *substrateStateView) {
		for _, st := range states {
			if st == nil || st.ActorID == "" {
				continue
			}
			seen[st.ActorID] = true
			if v.entryGen[st.ActorID] > readGen || v.deletedGen[st.ActorID] > readGen {
				continue
			}
			upsertIntoStateView(v, st, storeKey)
			v.entryGen[st.ActorID] = readGen
		}
		var toEvict []string
		for id, ownerKey := range v.storeKeyByID {
			if ownerKey != storeKey || seen[id] {
				continue
			}
			if atespaceScope != "" && !strings.HasPrefix(id, atespaceScope+"/") {
				continue
			}
			if v.entryGen[id] > readGen || v.deletedGen[id] > readGen {
				continue
			}
			toEvict = append(toEvict, id)
		}
		for _, id := range toEvict {
			evictFromStateView(v, id, "")
			delete(v.entryGen, id)
			if *v.inFlightReads > 1 && v.deletedGen[id] < readGen {
				v.deletedGen[id] = readGen
			}
		}
	})
}

func (c *substrateAgentStateCache) applyLoadedStateByID(storeKey, id string, readGen uint64, st *substrateActorState) {
	c.withLock(func(v *substrateStateView) {
		if v.entryGen[id] > readGen || v.deletedGen[id] > readGen {
			return
		}
		if st != nil {
			upsertIntoStateView(v, st, storeKey)
			v.entryGen[id] = readGen
			return
		}
		if v.storeKeyByID[id] == storeKey {
			evictFromStateView(v, id, "")
			delete(v.entryGen, id)
			if *v.inFlightReads > 1 && v.deletedGen[id] < readGen {
				v.deletedGen[id] = readGen
			}
			return
		}
		// Even if id was not yet cached locally, record a deletion watermark
		// while sibling store reads are in flight so an older concurrent List
		// snapshot cannot resurrect a Secret that this newer Get saw missing.
		if _, hasTok := v.controlTokens[id]; !hasTok {
			if _, hasUID := v.actorIDToUID[id]; !hasUID && *v.inFlightReads > 1 && v.deletedGen[id] < readGen {
				v.deletedGen[id] = readGen
			}
		}
	})
}

func (c *substrateAgentStateCache) snapshotState(id, actorUID string) *substrateActorState {
	var snap *substrateActorState
	c.withLock(func(v *substrateStateView) {
		tok, hasTok := v.controlTokens[id]
		secs := v.execSecrets[id]
		uid := actorUID
		if uid == "" {
			uid = v.actorIDToUID[id]
		}
		var rec *substrateAgentRecord
		if uid != "" {
			rec = v.agentRecords[uid]
		}
		if !hasTok && len(secs) == 0 && rec == nil {
			return
		}
		snap = &substrateActorState{
			ActorID:      id,
			ActorUID:     uid,
			Record:       cloneSubstrateAgentRecord(rec),
			ControlToken: tok,
			ExecSecrets:  maps.Clone(secs),
		}
	})
	return snap
}
