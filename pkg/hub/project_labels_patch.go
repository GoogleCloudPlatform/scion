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
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/gitref"
	"github.com/GoogleCloudPlatform/scion/pkg/labels"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// maxProjectURLLabelLen caps scion.dev/clone-url and scion.dev/source-url
// label values, which are git URLs that routinely exceed labels.MaxValueLen
// (63 characters).
const maxProjectURLLabelLen = 2048

// errProjectPatchAborted rolls back the updateProject transaction when a
// validation or conflict check inside the transaction fails.
var errProjectPatchAborted = errors.New("project patch aborted")

type projectLabelValidationError struct {
	message string
	details map[string]interface{}
}

func (e *projectLabelValidationError) Error() string {
	return e.message
}

// isProtectedProjectLabel reports whether key is server-owned and must not be
// added, changed, or deleted via project PATCH:
//   - scion.dev/workspace-mode (create-only; design #2703 §2.4 / D6)
//   - scion.dev/project-origin (set only by create/register/clone/import)
//   - scion.io/* (system markers such as scion.io/template, scion.io/system,
//     scion.io/global managed by dedicated endpoints or internal server code)
func isProtectedProjectLabel(key string) bool {
	return key == store.LabelWorkspaceMode ||
		key == store.LabelProjectOrigin ||
		strings.HasPrefix(key, "scion.io/")
}

// isProjectSpecialValueLabel reports whether key is a git-source label whose
// value has its own validator and length budget beyond labels.MaxValueLen (63).
func isProjectSpecialValueLabel(key string) bool {
	switch key {
	case store.LabelCloneURL, store.LabelSourceURL, store.LabelDefaultBranch:
		return true
	}
	return false
}

func protectedProjectLabelError(key string, isDelete bool) *projectLabelValidationError {
	var msg string
	switch key {
	case store.LabelWorkspaceMode:
		msg = fmt.Sprintf("label %s is immutable after project creation", key)
	case store.LabelProjectOrigin:
		if isDelete {
			msg = fmt.Sprintf("label %s is server-owned and cannot be deleted", key)
		} else {
			msg = fmt.Sprintf("label %s is server-owned and cannot be changed", key)
		}
	default:
		if isDelete {
			msg = fmt.Sprintf("label %s is server-owned and cannot be deleted", key)
		} else {
			msg = fmt.Sprintf("label %s is server-owned and cannot be modified", key)
		}
	}
	return &projectLabelValidationError{
		message: msg,
		details: map[string]interface{}{"field": "labels." + key},
	}
}

func defaultBranchValidationError(err error) *projectLabelValidationError {
	return &projectLabelValidationError{
		message: "Invalid " + store.LabelDefaultBranch + " label: " + err.Error(),
		details: map[string]interface{}{"field": "labels." + store.LabelDefaultBranch},
	}
}

// validateDefaultBranchLabel validates scion.dev/default-branch on create and
// register requests. Blank values are removed so the project falls back to
// "main"; non-blank values must satisfy gitref.ValidBranch.
func validateDefaultBranchLabel(projectLabels map[string]string) *projectLabelValidationError {
	v, ok := projectLabels[store.LabelDefaultBranch]
	if !ok {
		return nil
	}
	if strings.TrimSpace(v) == "" {
		delete(projectLabels, store.LabelDefaultBranch)
		return nil
	}
	if err := gitref.ValidBranch(v); err != nil {
		return defaultBranchValidationError(err)
	}
	return nil
}

// mergeProjectPatchLabels applies RFC 7396 merge semantics to project labels:
//   - nil patch: stored labels are returned unchanged (cloned if non-nil).
//   - omitted key: kept from stored.
//   - nil value (JSON null): key is deleted (refused for protected keys).
//   - non-nil string: key is set/replaced; for scion.dev/default-branch, an
//     empty or whitespace-only string also deletes the key (resetting to the
//     implicit "main" fallback).
//
// Protected server-owned keys may be echoed unchanged, never added, changed, or
// deleted. Git-source labels (clone-url, source-url, default-branch) and user
// labels are validated when added or changed so unchanged legacy values stored
// prior to validation do not block unrelated edits. The user-label count cap
// (labels.MaxLabels) is enforced whenever a PATCH would exceed the cap by
// adding user labels.
func mergeProjectPatchLabels(stored map[string]string, patch map[string]*string, currentGitRemote string) (map[string]string, *projectLabelValidationError) {
	if patch == nil {
		return maps.Clone(stored), nil
	}

	merged := maps.Clone(stored)
	if merged == nil {
		merged = make(map[string]string, len(patch))
	}

	cloneURLChanged := false
	sourceURLChanged := false
	touchedUserLabels := make(map[string]string)

	for k, vPtr := range patch {
		storedVal, storedHas := stored[k]

		if isProtectedProjectLabel(k) {
			if vPtr == nil {
				return nil, protectedProjectLabelError(k, true)
			}
			if !storedHas || *vPtr != storedVal {
				return nil, protectedProjectLabelError(k, false)
			}
			continue
		}

		if vPtr == nil {
			delete(merged, k)
			continue
		}

		val := *vPtr
		switch k {
		case store.LabelDefaultBranch:
			if strings.TrimSpace(val) == "" {
				delete(merged, k)
				continue
			}
			if !storedHas || val != storedVal {
				if err := gitref.ValidBranch(val); err != nil {
					return nil, defaultBranchValidationError(err)
				}
			}
			merged[k] = val

		case store.LabelCloneURL:
			if !storedHas || val != storedVal {
				if len(val) > maxProjectURLLabelLen {
					return nil, &projectLabelValidationError{
						message: fmt.Sprintf("Invalid %s label: exceeds maximum length of %d characters", store.LabelCloneURL, maxProjectURLLabelLen),
						details: cloneURLLabelErrorDetails(),
					}
				}
				if err := util.ValidateCloneURLLabel(val); err != nil {
					return nil, &projectLabelValidationError{
						message: cloneURLRefusalMessage(err),
						details: cloneURLLabelErrorDetails(),
					}
				}
				if util.NormalizeGitRemote(val) != util.NormalizeGitRemote(currentGitRemote) {
					return nil, &projectLabelValidationError{
						message: fmt.Sprintf("Invalid %s label: normalized remote does not match project gitRemote; use PUT /api/v1/projects/{id}/git-remote to change the project's git remote", store.LabelCloneURL),
						details: cloneURLLabelErrorDetails(),
					}
				}
				cloneURLChanged = true
			}
			merged[k] = val

		case store.LabelSourceURL:
			if !storedHas || val != storedVal {
				if len(val) > maxProjectURLLabelLen {
					return nil, &projectLabelValidationError{
						message: fmt.Sprintf("Invalid %s label: exceeds maximum length of %d characters", store.LabelSourceURL, maxProjectURLLabelLen),
						details: map[string]interface{}{"field": "labels." + store.LabelSourceURL},
					}
				}
				sourceURLChanged = true
			}
			merged[k] = val

		default:
			if !storedHas || val != storedVal {
				touchedUserLabels[k] = val
			}
			merged[k] = val
		}
	}

	if cloneURLChanged {
		normalizeADOCloneURLLabel(merged)
	}
	if sourceURLChanged {
		sanitizeSourceURLLabel(merged)
	}

	if len(touchedUserLabels) > 0 {
		if err := labels.Validate(touchedUserLabels); err != nil {
			return nil, &projectLabelValidationError{
				message: "Invalid labels: " + err.Error(),
				details: map[string]interface{}{"field": "labels"},
			}
		}
	}

	storedUserCount := 0
	for k := range stored {
		if !isProtectedProjectLabel(k) && !isProjectSpecialValueLabel(k) {
			storedUserCount++
		}
	}
	mergedUserCount := 0
	for k := range merged {
		if !isProtectedProjectLabel(k) && !isProjectSpecialValueLabel(k) {
			mergedUserCount++
		}
	}
	if mergedUserCount > labels.MaxLabels && mergedUserCount > storedUserCount {
		return nil, &projectLabelValidationError{
			message: fmt.Sprintf("Invalid labels: too many labels (%d): maximum is %d", mergedUserCount, labels.MaxLabels),
			details: map[string]interface{}{"field": "labels"},
		}
	}

	if len(merged) == 0 {
		return nil, nil
	}
	return merged, nil
}
