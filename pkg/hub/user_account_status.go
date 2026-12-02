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
	"context"
	"log/slog"
	"net/http"
)

// writeAccountRefusal writes UnifiedAuthMiddleware's answer to a bearer
// whose user account failed checkUserAccount. A hub user token and a
// development token get the same answer for the same account state:
//   - lookup fault: 503 store_error;
//   - suspended: 403 user_suspended;
//   - no users row: 401 user_not_found;
//   - any other non-active status: 401 unauthorized.
func writeAccountRefusal(w http.ResponseWriter, r accountRefusal) {
	switch r {
	case accountLookupFault:
		writeError(w, http.StatusServiceUnavailable, "store_error",
			"unable to verify user status", nil)
	case accountSuspended:
		writeError(w, http.StatusForbidden, "user_suspended",
			"access denied: user account is suspended", nil)
	case accountMissing:
		writeError(w, http.StatusUnauthorized, ErrCodeUserNotFound,
			"invalid access token: no user record for this token", nil)
	default:
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
			"invalid access token", nil)
	}
}

// admitDevUserAccount applies checkUserAccount to the development user in
// UnifiedAuthMiddleware's development-token arms. It returns true when the
// account is active; otherwise it has written the refusal (writeAccountRefusal)
// and logged the cause, with no email or user id.
//
// A missing row is refused, as for any local user. The row exists before
// the first request wherever development tokens are accepted: New seeds it
// (seedDevUser) at startup under the same ServerConfig.DevAuthToken != ""
// condition that sets AuthConfig.DevAuthEnabled. decide's account-status
// gate already denies the development user without a row.
//
// Without a user store the check is skipped, as the hub user token arm
// skips its row block: every hub server sets AuthConfig.UserStore.
func admitDevUserAccount(ctx context.Context, cfg AuthConfig, log *slog.Logger, w http.ResponseWriter) bool {
	if isNilUserRowReader(cfg.UserStore) {
		return true
	}
	user, err := checkUserAccount(ctx, cfg.UserStore, devUserPrincipal())
	refusal := classifyUserAccount(user, err)
	if refusal == accountAllowed {
		return true
	}
	if refusal == accountLookupFault {
		log.Error("Dev token: user status lookup failed", "error", err)
	} else {
		log.Warn("Dev token rejected: development user is not active",
			"reason", accountRefusalReason(refusal))
	}
	writeAccountRefusal(w, refusal)
	return false
}
