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

package artifacts

import "errors"

var (
	// ErrInvalidLinkEnvelope reports a malformed or non-envelope ciphertext
	// (including raw plaintext). Implementations must fail closed and never
	// accept or return plaintext.
	ErrInvalidLinkEnvelope = errors.New("artifacts: invalid link token envelope")
	// ErrUnknownLinkKeyID reports an envelope whose key ID is not recognized by
	// the configured KEK wrapper.
	ErrUnknownLinkKeyID = errors.New("artifacts: unknown link token key id")
	// ErrLinkNotRetrievable reports an active share link that cannot be
	// revealed (pre-change hash-only link or hub without a link token cipher).
	ErrLinkNotRetrievable = errors.New("artifacts: share link is not retrievable")
	// ErrNotLinkCreator reports that the caller is not permitted to reveal or
	// extend the target share link.
	ErrNotLinkCreator = errors.New("artifacts: caller may not manage this link's secret")
	// ErrCannotShortenLink reports an extend request whose resulting expiry is
	// not later than the link's current expiry.
	ErrCannotShortenLink = errors.New("artifacts: requested expiry does not extend the link")
	// ErrLinkAtArtifactExpiry reports an extend request on a link that already
	// lasts until the artifact's own expiry.
	ErrLinkAtArtifactExpiry = errors.New("artifacts: link already lasts until artifact expiry")
)

// LinkTokenCipher seals and opens share-link capability tokens using envelope
// encryption bound to (artifactID, linkID). Implementations must fail closed:
// never return or accept plaintext, and never embed tokens, ciphertexts, or
// keys in errors.
type LinkTokenCipher interface {
	Seal(artifactID, linkID, plaintextToken string) (envelope string, err error)
	Open(artifactID, linkID, envelope string) (plaintextToken string, err error)
}
