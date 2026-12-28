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

package desktop

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// GuestImageRef is the minimal Linux desktop guest image, built from
// image-build/desktop-linux and referenced strictly by immutable digest.
//
// PLACEHOLDER: the image has not been published yet, so this is empty and
// GuestImage fails closed. Replace it with the real
// "<registry>/scion-desktop-linux@sha256:<64 hex>" emitted by the
// build-desktop-image workflow, as an explicit reviewed change. Never put a
// tag here.
const GuestImageRef = ""

// ErrGuestImageNotPinned means no published guest image digest has been
// pinned yet.
var ErrGuestImageNotPinned = errors.New("desktop guest image digest is not pinned")

var guestImageDigestRE = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?::[0-9]+)?(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)+@sha256:[0-9a-f]{64}$`)

// ValidateGuestImageRef accepts only "<repository>@sha256:<64 lowercase hex>".
// A floating tag (with or without a digest), a missing digest, another digest
// algorithm and surrounding whitespace are rejected.
func ValidateGuestImageRef(ref string) error {
	if ref == "" {
		return errors.New("guest image reference is empty")
	}
	if ref != strings.TrimSpace(ref) {
		return errors.New("guest image reference has surrounding whitespace")
	}
	if !strings.Contains(ref, "@sha256:") {
		return fmt.Errorf("guest image reference %q must be pinned by @sha256:<64 hex> digest, not a tag", ref)
	}
	if !guestImageDigestRE.MatchString(ref) {
		return fmt.Errorf("guest image reference %q must be <repository>@sha256:<64 lowercase hex> with no tag", ref)
	}
	return nil
}

// GuestImage returns the pinned guest image reference, failing closed while
// the pin is the unpublished placeholder.
func GuestImage() (string, error) {
	return resolveGuestImage(GuestImageRef)
}

func resolveGuestImage(ref string) (string, error) {
	if ref == "" {
		return "", ErrGuestImageNotPinned
	}
	if err := ValidateGuestImageRef(ref); err != nil {
		return "", err
	}
	return ref, nil
}
