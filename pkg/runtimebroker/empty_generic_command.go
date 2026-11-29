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

	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

const emptyGenericCommandStatus = http.StatusBadRequest

func genericCommandErrorFrom(err error) (string, bool) {
	switch {
	case errors.Is(err, harness.ErrEmptyGenericCommand):
		return harness.ErrEmptyGenericCommand.Error(), true
	case errors.Is(err, harness.ErrGenericShellResumeUnsupported):
		return harness.ErrGenericShellResumeUnsupported.Error(), true
	case errors.Is(err, harness.ErrGenericShellCommandMissingScript):
		return harness.ErrGenericShellCommandMissingScript.Error(), true
	case errors.Is(err, harness.ErrHermesTaskStartUnsupported):
		return harness.ErrHermesTaskStartUnsupported.Error(), true
	case errors.Is(err, harness.ErrHermesResumeWithTaskUnsupported):
		return harness.ErrHermesResumeWithTaskUnsupported.Error(), true
	default:
		return "", false
	}
}

func writeGenericCommandRefused(w http.ResponseWriter, op, msg string, details map[string]interface{}) {
	ValidationError(w, failedOpText(op)+": "+msg, details)
}
