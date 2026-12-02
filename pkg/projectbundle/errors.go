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

package projectbundle

import (
	"errors"
	"fmt"
)

// Typed error codes returned by pkg/projectbundle.
const (
	ErrCodeInvalidBundle      = "invalid_bundle"
	ErrCodeUnsupportedVersion = "unsupported_bundle_version"
	ErrCodeBundleTooLarge     = "bundle_too_large"
	ErrCodeIntegrityMismatch  = "bundle_integrity_mismatch"
)

const maxErrorPathBytes = 256

// Error is a typed error returned when reading, validating, or writing a
// project template bundle. Path is truncated and never echoes file content.
type Error struct {
	Code    string
	Message string
	Path    string
	Details map[string]any
	Err     error
}

func (e *Error) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("%s (%s): %s", e.Code, e.Path, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Err }

// ErrorCode returns the typed Error.Code if err wraps an *Error, or "".
func ErrorCode(err error) string {
	var be *Error
	if errors.As(err, &be) {
		return be.Code
	}
	return ""
}

func truncatePath(p string) string {
	if len(p) <= maxErrorPathBytes {
		return p
	}
	return p[:maxErrorPathBytes] + "..."
}

func newError(code, path, msg string, err error) *Error {
	return &Error{
		Code:    code,
		Message: msg,
		Path:    truncatePath(path),
		Err:     err,
	}
}
