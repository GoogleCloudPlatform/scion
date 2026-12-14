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
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
)

// imageDigestRequiredLead matches launchFailureText[api.LaunchCodeImageDigestRequired]
// so synchronous 4xx messages and async launch labels share the same lead.
const imageDigestRequiredLead = "the runtime requires an agent image pinned by sha256 digest"

// maxEchoedImageBytes bounds the byte length of the quoted image reference
// echoed into a client-safe ImageDigestError.PublicMessage so even heavily
// escaped control/Unicode input never approaches the Hub's 512-byte broker
// message cap (maxBrokerMessageBytes).
const maxEchoedImageBytes = 128

func quoteImageValue(image string) string {
	redacted := config.RedactImageRegistry(image)
	if len(redacted) <= maxEchoedImageBytes {
		if quoted := strconv.Quote(redacted); len(quoted) <= maxEchoedImageBytes+2 {
			return quoted
		}
	}
	// Shrink rune-by-rune until the escaped quoted form fits inside
	// maxEchoedImageBytes+2 bytes (accounting for surrounding quotes
	// and a single "..." ellipsis).
	runes := []rune(redacted)
	start := min(len(runes), maxEchoedImageBytes-3)
	for n := start; n > 0; n-- {
		candidate := strconv.Quote(string(runes[:n]) + "...")
		if len(candidate) <= maxEchoedImageBytes+2 {
			return candidate
		}
	}
	return `"..."`
}

// ImageDigestError is a pre-flight refusal when a runtime requires a
// digest-pinned image (@sha256:<64 hex>) and either the supplied image lacks a
// digest (when resolution is disabled or inapplicable) or tag-to-digest
// resolution failed.
//
// PublicMessage returns strictly client-safe text naming only the failure
// class, a bounded and credential-redacted form of the image reference, and
// remediation guidance — never broker filesystem paths, credentials, allowlist
// contents, or raw upstream error strings. Full diagnostic details live in err
// and are logged server-side only.
type ImageDigestError struct {
	Reason     string
	HTTPStatus int
	publicMsg  string
	err        error
}

// NewImageDigestError constructs an ImageDigestError with the given ASCII
// reason enum, HTTP status (typically 422 for deterministic rejections or 502
// for transient upstream registry failures), client-safe publicMsg, and
// underlying diagnostic error.
func NewImageDigestError(reason string, httpStatus int, publicMsg string, err error) *ImageDigestError {
	if httpStatus == 0 {
		httpStatus = http.StatusUnprocessableEntity
	}
	return &ImageDigestError{
		Reason:     reason,
		HTTPStatus: httpStatus,
		publicMsg:  publicMsg,
		err:        err,
	}
}

func (e *ImageDigestError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return e.publicMsg
}

// PublicMessage returns the curated, client-safe refusal message.
func (e *ImageDigestError) PublicMessage() string { return e.publicMsg }

var (
	sha256DigestRE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	bareSHA256HexRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	embeddedSHA256RE = regexp.MustCompile(`\bsha256:[0-9a-f]{64}\b`)
)

// ExtractSHA256Digest extracts a canonical "sha256:<64-lowercase-hex>" digest
// from a runtime image reference, container status ImageID (e.g.
// "docker-pullable://repo@sha256:..."), or bare 64-character hex image ID.
// Returns "" when no valid sha256 digest is present.
func ExtractSHA256Digest(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if sha256DigestRE.MatchString(s) {
		return s
	}
	if bareSHA256HexRE.MatchString(s) {
		return "sha256:" + s
	}
	if _, after, ok := strings.Cut(s, "@"); ok {
		if sha256DigestRE.MatchString(after) {
			return after
		}
	}
	if match := embeddedSHA256RE.FindString(s); match != "" {
		return match
	}
	return ""
}

func (e *ImageDigestError) Unwrap() error { return e.err }

// newImageDigestLaunchFailure wraps imgErr in a *LaunchFailure carrying
// api.LaunchCodeImageDigestRequired so async launch classification uses the
// fixed launchFailureText + Reason enum while synchronous broker handlers can
// still unwrap *ImageDigestError via errors.As for HTTP status and PublicMessage.
func newImageDigestLaunchFailure(imgErr *ImageDigestError) error {
	if imgErr == nil {
		return nil
	}
	return newLaunchFailure(
		api.LaunchCodeImageDigestRequired,
		api.LaunchStepLaunching,
		imgErr.Reason,
		imgErr,
	)
}

func newUnpinnedImageDigestError(image, detail string) error {
	quoted := quoteImageValue(image)
	publicMsg := fmt.Sprintf(
		"%s; image %s is not pinned by digest (@sha256:...) — configure a digest-pinned image or pass --image <registry>/<repo>@sha256:...",
		imageDigestRequiredLead, quoted,
	)
	rawErr := fmt.Errorf("substrate: image %s is not pinned by digest (@sha256:...): %s", quoted, detail)
	return newImageDigestLaunchFailure(NewImageDigestError(
		string(substrate.DigestErrUnpinned),
		http.StatusUnprocessableEntity,
		publicMsg,
		rawErr,
	))
}

func newBareImageDigestError(image string) error {
	quoted := quoteImageValue(image)
	publicMsg := fmt.Sprintf(
		"%s; bare image %s has no registry host to resolve a digest from — configure image_registry on the broker or profile, or pass --image <registry>/<repo>@sha256:...",
		imageDigestRequiredLead, quoted,
	)
	rawErr := fmt.Errorf("substrate: bare image %s has no registry host to resolve a digest from", quoted)
	return newImageDigestLaunchFailure(NewImageDigestError(
		string(substrate.DigestErrBareImage),
		http.StatusUnprocessableEntity,
		publicMsg,
		rawErr,
	))
}

func newSubstrateImageDigestError(image string, err error) error {
	quoted := quoteImageValue(image)
	var dre *substrate.DigestResolutionError
	if !errors.As(err, &dre) {
		publicMsg := fmt.Sprintf(
			"%s; failed to resolve digest for %s — retry or pass a digest-pinned --image (@sha256:...)",
			imageDigestRequiredLead, quoted,
		)
		return newImageDigestLaunchFailure(NewImageDigestError(
			string(substrate.DigestErrRegistryUnavailable),
			http.StatusBadGateway,
			publicMsg,
			err,
		))
	}

	var publicMsg string
	status := http.StatusUnprocessableEntity
	switch dre.Kind {
	case substrate.DigestErrInvalidReference:
		publicMsg = fmt.Sprintf(
			"%s; image %s is not a valid container image reference — pass a valid digest-pinned --image (<registry>/<repo>@sha256:...)",
			imageDigestRequiredLead, quoted,
		)
	case substrate.DigestErrInvalidDigest:
		publicMsg = fmt.Sprintf(
			"%s; image %s has an invalid digest format — expected @sha256:<64 lowercase hex characters>",
			imageDigestRequiredLead, quoted,
		)
	case substrate.DigestErrBareImage:
		return newBareImageDigestError(image)
	case substrate.DigestErrRegistryDisallowed:
		publicMsg = fmt.Sprintf(
			"%s; cannot resolve tag for %s because its registry is not in the broker's allowed digest-resolution registries — use an allowed registry or pass a digest-pinned --image (@sha256:...)",
			imageDigestRequiredLead, quoted,
		)
	case substrate.DigestErrUnsafeRegistry:
		publicMsg = fmt.Sprintf(
			"%s; cannot resolve tag for %s because its registry host is not a valid public registry hostname — pass a digest-pinned --image (@sha256:...)",
			imageDigestRequiredLead, quoted,
		)
	case substrate.DigestErrNotFound:
		publicMsg = fmt.Sprintf(
			"%s; could not resolve tag for %s because the image or tag was not found in the registry — check the image reference or pass a digest-pinned --image (@sha256:...)",
			imageDigestRequiredLead, quoted,
		)
	case substrate.DigestErrUnauthorized:
		publicMsg = fmt.Sprintf(
			"%s; could not resolve tag for %s because registry authentication failed — configure broker registry credentials or pass a digest-pinned --image (@sha256:...)",
			imageDigestRequiredLead, quoted,
		)
	case substrate.DigestErrInvalidRegistryResponse:
		publicMsg = fmt.Sprintf(
			"%s; container registry did not return a valid sha256 digest for %s — pass a digest-pinned --image (@sha256:...)",
			imageDigestRequiredLead, quoted,
		)
	case substrate.DigestErrRegistryUnavailable:
		status = http.StatusBadGateway
		publicMsg = fmt.Sprintf(
			"%s; could not reach the container registry to resolve %s — retry or pass a digest-pinned --image (@sha256:...)",
			imageDigestRequiredLead, quoted,
		)
	default:
		publicMsg = fmt.Sprintf(
			"%s; image %s is not pinned by digest (@sha256:...) — configure a digest-pinned image or pass --image <registry>/<repo>@sha256:...",
			imageDigestRequiredLead, quoted,
		)
	}

	return newImageDigestLaunchFailure(NewImageDigestError(
		string(dre.Kind),
		status,
		publicMsg,
		err,
	))
}
