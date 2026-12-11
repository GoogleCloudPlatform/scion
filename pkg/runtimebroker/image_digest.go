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

package runtimebroker

import (
	"errors"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// imageDigestErrorFrom returns the runtime's refusal of an unpinned or
// unresolvable image digest (*scionrt.ImageDigestError) carried by err,
// wrapped or not (including inside a *scionrt.LaunchFailure).
func imageDigestErrorFrom(err error) (*scionrt.ImageDigestError, bool) {
	var ie *scionrt.ImageDigestError
	if errors.As(err, &ie) {
		return ie, true
	}
	return nil, false
}

// imageDigestHTTPStatus returns the HTTP status code for ie (422 for
// deterministic validation/policy/resolution rejections; 502 for transient
// upstream registry failures).
func imageDigestHTTPStatus(ie *scionrt.ImageDigestError) int {
	if ie != nil && ie.HTTPStatus != 0 {
		return ie.HTTPStatus
	}
	return http.StatusUnprocessableEntity
}

// imageDigestText builds the client-safe synchronous error message:
// "Failed to <op>: " followed by ie.PublicMessage().
func imageDigestText(op string, ie *scionrt.ImageDigestError) string {
	return failedOpText(op) + ": " + ie.PublicMessage()
}

// writeImageDigestRefused answers a synchronous create/start/restart refused
// for an unpinned or unresolvable image digest with 422 image_digest_required
// (relayed verbatim by the Hub to API/CLI callers) or 502 image_digest_required
// on transient registry unavailability. The caller logs the full raw error.
func writeImageDigestRefused(w http.ResponseWriter, ie *scionrt.ImageDigestError, op string, details map[string]interface{}) {
	writeError(w, imageDigestHTTPStatus(ie), api.LaunchCodeImageDigestRequired, imageDigestText(op, ie), details)
}
