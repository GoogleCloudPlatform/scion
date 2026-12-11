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

package linkcipher

import (
	"context"
	"errors"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// LoadOrCreateKEK loads the dedicated artifact share-link KEK from sb under
// (store.ScopeHub, hubID, secretName), or atomically creates one when the
// secret does not yet exist.
//
// Security invariants:
//   - Only creates a new KEK when Get returns store.ErrNotFound (never on
//     decryption, parse, or backend errors).
//   - Uses atomic SetIfNotExists and re-reads on conflict so concurrent hub
//     replicas converge on a single KEK without adding extra versions.
//   - Requires SecretType == store.SecretTypeInternal on every loaded record
//     (fail closed otherwise).
func LoadOrCreateKEK(ctx context.Context, sb secret.SecretBackend, hubID, secretName string) (*Cipher, error) {
	if sb == nil {
		return nil, errors.New("linkcipher: secret backend is nil")
	}
	if hubID == "" || secretName == "" {
		return nil, errors.New("linkcipher: hubID and secretName are required")
	}

	sv, err := sb.Get(ctx, secretName, store.ScopeHub, hubID)
	if errors.Is(err, store.ErrNotFound) {
		rawJSON, wrapper, genErr := GenerateKeyset()
		if genErr != nil {
			return nil, genErr
		}
		created, _, setErr := sb.SetIfNotExists(ctx, &secret.SetSecretInput{
			Name:          secretName,
			Scope:         store.ScopeHub,
			ScopeID:       hubID,
			Value:         rawJSON,
			SecretType:    store.SecretTypeInternal,
			InjectionMode: store.InjectionModeAsNeeded,
		})
		if setErr != nil {
			return nil, fmt.Errorf("linkcipher: persist KEK: %w", setErr)
		}
		if created {
			return New(wrapper)
		}
		// Another replica (or pre-existing record) won the race; re-read and
		// validate its SecretType and keyset payload.
		sv, err = sb.Get(ctx, secretName, store.ScopeHub, hubID)
		if err != nil {
			return nil, fmt.Errorf("linkcipher: re-read KEK after conflict: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("linkcipher: load KEK: %w", err)
	}

	if sv.SecretType != store.SecretTypeInternal {
		return nil, fmt.Errorf("linkcipher: KEK secret has unexpected type %q (must be %q)", sv.SecretType, store.SecretTypeInternal)
	}
	wrapper, err := ParseKeyset(sv.Value)
	if err != nil {
		return nil, err
	}
	return New(wrapper)
}
