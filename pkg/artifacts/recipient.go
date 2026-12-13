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

import (
	"context"
	"errors"
	"time"
)

// Send-time recipient warning (ptone/scion#4575).
//
// When a message carries artifact references, the sender is told if a
// direct recipient may not be able to read them. Everything here is
// WARNING-ONLY: it never grants access, never serves content, and is never
// consulted by any route; it evaluates the one read rule, canReadWith, for
// a named recipient. A recipient still reads a reference only through
// ResolveRefs under its own credential.

// RecipientAuthority is an optional extension of Host for non-access-granting
// read and review-access checks about a named principal (kind, ref) rather
// than the caller of ctx:
//   - RecipientMayNotRead (ptone/scion#4575): send-time recipient warning;
//   - readableOpenReviews (ptone/scion#7650): open-review access filter;
//   - ReapLostAccessReviewDrafts (ptone/scion#8475): lost-access draft reaper;
//   - classifyReviewer (ptone/scion#9296): reviewer eligibility classification
//     for POST /review-requests (subject never escapes; any grant raise is
//     gated separately by the caller's own adminAuthorityWith);
//   - ReapReviewRequests (ptone/scion#9296): lost-access review-request reaper;
//   - handleListReviewRequests (ptone/scion#9296): advisory reviewerCanReview
//     on the publisher's review-requests list.
//
// None of those principals has a credential in a caller's request. Nothing
// built from RecipientAuthority ever grants access or serves content.
type RecipientAuthority interface {
	// ResolveRecipient looks the principal up once, for every question
	// one check asks about it. It returns a nil subject and no error for
	// an unknown kind or an unknown, deleted or inactive principal (which
	// can read nothing), and an error only when a lookup failed.
	ResolveRecipient(ctx context.Context, kind, ref string) (RecipientSubject, error)
}

// RecipientSubject answers Host's two policy questions for a resolved
// recipient. Both fail closed (false) for an empty scope or an unknown
// permission, and return an error only when a lookup failed, so the caller
// can stay silent rather than warn on a failure.
type RecipientSubject interface {
	// Permits is Host.Permits asked of the credential the hub would issue
	// the principal next: for an agent, the scopes its next token would
	// carry and its delegation chain; for a user, true.
	Permits(ctx context.Context, scopeRef, permission string) (bool, error)

	// Authorize is host policy for the principal in scopeRef, without the
	// credential step (Permits asks that).
	Authorize(ctx context.Context, scopeRef, permission string) (bool, error)
}

// RecipientMayNotRead counts the references the principal (kind, ref) may
// not be able to read, for the sender's warning. It is warning-only (see
// above) and must be given only references the sender itself was just
// allowed to attach (admitted under the sender's own credential), so the
// count never tells a missing artifact apart from an unreadable one beyond
// what the sender's own read showed.
//
// The decision is canReadWith itself, evaluated with recipientHost, a Host
// whose caller is the named principal and whose Permits and Authorize are
// answered by its RecipientSubject: there is no second copy of the read
// rule. A reference to an artifact that is gone or has a malformed id is
// not counted (the warning is about access, not existence).
//
// It returns 0 and no error when the host does not implement
// RecipientAuthority or there is no store. Any lookup failure (the
// principal, the artifact, its grants, or a policy question whose answer
// needed a lookup that failed) returns 0 and the error, for the caller to
// log and not warn: a failure is not evidence either way.
func (s *Service) RecipientMayNotRead(ctx context.Context, refs []MessageRef, kind, ref string) (int, error) {
	auth, ok := s.host.(RecipientAuthority)
	if !ok || len(refs) == 0 || kind == "" || ref == "" {
		return 0, nil
	}
	b, ok := s.backend()
	if !ok || b.store == nil {
		return 0, nil
	}
	subject, err := auth.ResolveRecipient(ctx, kind, ref)
	if err != nil {
		return 0, err
	}
	readable := make(map[string]bool, len(refs))
	count := 0
	for _, r := range refs {
		can, done := readable[r.ArtifactID]
		if !done {
			can, err = s.recipientCanRead(ctx, b, subject, kind, ref, r.ArtifactID)
			if err != nil {
				return 0, err
			}
			readable[r.ArtifactID] = can
		}
		if !can {
			count++
		}
	}
	return count, nil
}

// PrincipalCanRead reports whether the named principal (kind, ref) may read
// artifactID under the single read rule (canReadWithAt). It is strictly
// non-access-granting and fails closed (false, nil) for unknown, deleted, or
// inactive principals, malformed IDs, or missing artifacts; it returns a
// non-nil error only on transient store or policy lookup failures.
func (s *Service) PrincipalCanRead(ctx context.Context, artifactID, kind, ref string) (bool, error) {
	if !canonicalID(artifactID) || kind == "" || ref == "" {
		return false, nil
	}
	auth, ok := s.host.(RecipientAuthority)
	if !ok {
		return false, nil
	}
	b, ok := s.backend()
	if !ok || b.store == nil {
		return false, nil
	}
	subject, err := auth.ResolveRecipient(ctx, kind, ref)
	if err != nil {
		return false, err
	}
	if subject == nil {
		return false, nil
	}
	a, err := b.store.GetArtifact(ctx, artifactID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return principalCanRead(ctx, subject, a, kind, ref, s.now(), func() ([]Grant, error) {
		return b.store.ListGrants(ctx, a.ID)
	})
}

// recipientCanRead is canReadWith for the resolved principal (kind, ref),
// with the artifact's grants loaded like canReadErr loads them. Any failure,
// of a lookup here or of a question subject answered, is returned as the
// error.
func (s *Service) recipientCanRead(ctx context.Context, b backend, subject RecipientSubject, kind, ref, id string) (bool, error) {
	if !canonicalID(id) {
		return true, nil
	}
	a, err := b.store.GetArtifact(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return principalCanRead(ctx, subject, a, kind, ref, time.Now(), func() ([]Grant, error) {
		return b.store.ListGrants(ctx, a.ID)
	})
}

// principalCanRead evaluates the single read rule (canReadWithAt) for a
// resolved named principal (kind, ref) on artifact a at now. A nil subject
// answers (false, nil). Any grant-load or subject-policy lookup error is
// returned as a non-nil error rather than a definitive refusal.
func principalCanRead(ctx context.Context, subject RecipientSubject, a *Artifact, kind, ref string, now time.Time, loadGrants func() ([]Grant, error)) (bool, error) {
	if subject == nil {
		return false, nil
	}
	rh := &recipientHost{kind: kind, ref: ref, subject: subject}
	var loadErr error
	can := canReadWithAt(ctx, rh, a, now, func() ([]Grant, error) {
		gs, err := loadGrants()
		loadErr = err
		return gs, err
	})
	if loadErr != nil {
		return false, loadErr
	}
	if rh.err != nil {
		return false, rh.err
	}
	return can, nil
}

// principalCanReview evaluates the single review-access decision
// (canReadWithAt followed by canWriteWith != accessNone, matching
// handleReviewDraft) for a resolved named principal (kind, ref) on artifact a
// at now. A nil subject (deleted, inactive or unknown principal) answers
// (false, nil). Any grant-load or subject-policy lookup error is returned as
// a non-nil error so callers fail safe and never delete data on transient
// errors.
func principalCanReview(ctx context.Context, subject RecipientSubject, a *Artifact, kind, ref string, now time.Time, loadGrants func() ([]Grant, error)) (bool, error) {
	if subject == nil {
		return false, nil
	}
	rh := &recipientHost{kind: kind, ref: ref, subject: subject}
	var loadErr error
	trackedGrants := func() ([]Grant, error) {
		gs, err := loadGrants()
		loadErr = err
		return gs, err
	}
	canRead := canReadWithAt(ctx, rh, a, now, trackedGrants)
	if loadErr != nil {
		return false, loadErr
	}
	if rh.err != nil {
		return false, rh.err
	}
	if !canRead {
		return false, nil
	}
	permitted := rh.Permits(ctx, a.ScopeRef, PermissionCreate)
	if rh.err != nil {
		return false, rh.err
	}
	access, err := canWriteWith(ctx, rh, a, now, permitted, trackedGrants)
	if err != nil {
		return false, err
	}
	if loadErr != nil {
		return false, loadErr
	}
	if rh.err != nil {
		return false, rh.err
	}
	return access != accessNone, nil
}

// principalReadsHomeByRole reports whether a resolved named principal reads
// artifact a through a role in a's home project (design §4.3 step 5c,
// ptone/scion#5548). It evaluates Permits and Authorize for PermissionRead on
// a.ScopeRef via recipientHost, never consulting artifact grants. A nil
// subject answers (false, nil); any lookup error is returned so callers fail
// closed.
func principalReadsHomeByRole(ctx context.Context, subject RecipientSubject, a *Artifact) (bool, error) {
	if subject == nil || a == nil || a.ScopeKind != ScopeKindProject || a.ScopeRef == "" {
		return false, nil
	}
	rh := &recipientHost{subject: subject}
	ok := rh.Authorize(ctx, a.ScopeRef, PermissionRead)
	if rh.err != nil {
		return false, rh.err
	}
	return ok, nil
}

// recipientHost is the Host canReadWith sees for a recipient check: its
// caller is the named principal, Permits is the subject's Permits, and
// Authorize is Permits then the subject's Authorize, as the hub's Authorize
// starts with Permits. A nil subject permits nothing. The first error a
// question returns is kept (every later question answers false) and
// reported by recipientCanRead. Only Principal, Permits and Authorize are
// used by canReadWith; the list and cursor methods refuse.
type recipientHost struct {
	kind, ref string
	subject   RecipientSubject
	err       error
}

var _ Host = (*recipientHost)(nil)

func (h *recipientHost) Principal(context.Context) (kind, ref, homeScope string, ok bool) {
	return h.kind, h.ref, "", true
}

func (h *recipientHost) Permits(ctx context.Context, scopeRef, permission string) bool {
	return h.ask(ctx, h.subjectPermits, scopeRef, permission)
}

func (h *recipientHost) Authorize(ctx context.Context, scopeRef, permission string) bool {
	return h.Permits(ctx, scopeRef, permission) && h.ask(ctx, h.subjectAuthorize, scopeRef, permission)
}

func (h *recipientHost) subjectPermits(ctx context.Context, scopeRef, permission string) (bool, error) {
	return h.subject.Permits(ctx, scopeRef, permission)
}

func (h *recipientHost) subjectAuthorize(ctx context.Context, scopeRef, permission string) (bool, error) {
	return h.subject.Authorize(ctx, scopeRef, permission)
}

// ask answers one question through q, failing closed: false with no
// subject, after an earlier error, or on an error (which it keeps).
func (h *recipientHost) ask(ctx context.Context, q func(context.Context, string, string) (bool, error), scopeRef, permission string) bool {
	if h.subject == nil || h.err != nil {
		return false
	}
	ok, err := q(ctx, scopeRef, permission)
	if err != nil {
		h.err = err
		return false
	}
	return ok
}

var errRecipientHostNotServed = errors.New("artifacts: not served for a recipient check")

func (h *recipientHost) MemberScopes(context.Context) ([]string, error) {
	return nil, errRecipientHostNotServed
}

func (h *recipientHost) SealCursor(context.Context, string, string) (string, error) {
	return "", errRecipientHostNotServed
}

func (h *recipientHost) OpenCursor(context.Context, string, string) (string, error) {
	return "", errRecipientHostNotServed
}
