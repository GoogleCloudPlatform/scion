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

package hub

import (
	"fmt"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Stable error codes (ErrCodeIdentity*) and identityVerifyRemedy live in
// gcp_identity_errors.go.
// identity_not_mapped and identity_ksa_mismatch live in
// identity_mapping_error.go.

// identityNotVerifiedMessage is the identity_not_verified text for sa.
func identityNotVerifiedMessage(sa *store.GCPServiceAccount) string {
	return fmt.Sprintf("GCP service account %q is not verified: the hub cannot obtain tokens for it. %s",
		sa.Email, identityVerifyRemedy(sa.Scope))
}

// writeIdentityNotVerified writes the identity_not_verified 400 for sa on the
// assign paths (create, patch, reincarnate). Their callers are authorized in
// the account's project, so naming the account follows the Q1 rule.
func writeIdentityNotVerified(w http.ResponseWriter, sa *store.GCPServiceAccount) {
	writeError(w, http.StatusBadRequest, ErrCodeIdentityNotVerified, identityNotVerifiedMessage(sa), nil)
}
