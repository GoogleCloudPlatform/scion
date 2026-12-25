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

package multiidentity

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// NormalizeEmail applies ASCII lowercase + trim normalization while preserving
// Gmail '+' aliases and dots without collapsing them (SEC-8).
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// ResolveUserByEmail resolves an email address to its Scion user profile:
//  1. Checks users.email first (fast path, primary email).
//  2. If not found, checks verified Google external_identities.email rows.
//  3. Fails closed with ErrAmbiguousEmailResolution if multiple distinct users
//     match the secondary email (SEC-8).
//
// Returns store.ErrNotFound if no user or verified Google identity matches.
// Outbound display and routing continue to use the resolved user's primary
// email (user.Email).
func ResolveUserByEmail(ctx context.Context, st store.Store, email string) (*store.User, error) {
	normalized := NormalizeEmail(email)
	if normalized == "" {
		return nil, store.ErrNotFound
	}

	u, err := st.GetUserByEmail(ctx, normalized)
	if err == nil && u != nil {
		return u, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	bindings, err := st.GetExternalIdentitiesByEmail(ctx, normalized)
	if err != nil {
		return nil, err
	}

	var matchedUserID string
	for _, b := range bindings {
		if b == nil || b.Provider != ProviderGoogle || !b.EmailVerified {
			continue
		}
		if matchedUserID == "" {
			matchedUserID = b.UserID
		} else if matchedUserID != b.UserID {
			return nil, fmt.Errorf("%w: %s", ErrAmbiguousEmailResolution, normalized)
		}
	}
	if matchedUserID == "" {
		return nil, store.ErrNotFound
	}

	resolved, err := st.GetUser(ctx, matchedUserID)
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		return nil, store.ErrNotFound
	}
	return resolved, nil
}
