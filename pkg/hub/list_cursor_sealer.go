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
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// Opaque cursor sealing (ptone/scion#2124, ptone/scion#2151)
//
// authorizedList's cursors are opaque: a page reveals only items the caller
// may see, and the cursor that resumes a walk is a sealed, authenticated
// token rather than a readable encoding of the position it carries. Seal
// wraps the existing "created,id,binding" cursor payload with AES-256-GCM
// before it ever reaches a client; Open recovers that same payload on the
// way in, or fails closed. The payload format, the binding computation
// (scopedCursorBinding) and every pagination semantic (ordering,
// over-fetch, scan budget, live per-item authorization on resume) are
// unchanged -- sealing only makes the wire representation opaque and
// tamper-evident, and binds it to the exact endpoint, filter and caller it
// was issued for.
//
// Coverage: every authorizedList and listAuthorizedOrAll caller seals and
// opens through this helper -- templates, harness configs and groups, on
// both the per-item-scan path and the direct-query (wide-access/admin)
// path listAuthorizedOrAll and listGroups also provide. Hub list handlers
// that never run authorizedList's per-item scan because their store query
// is already fully scoped (listAgents, listProjects) are out of scope here,
// and are tracked as a follow-up instead of changed by this work
// (ptone/scion#2124). listSkills (skill_handlers.go) and listProjectAgents
// (handlers_projects_core.go) also drop items after the store query as
// defense in depth over an already-scoped query, then return the store's
// own (unsealed) NextCursor; they are the same kind of follow-up, tracked
// alongside listAgents/listProjects rather than changed here.
// ---------------------------------------------------------------------------

// SecretKeyListCursorKey is the secret key name for the dedicated
// authorizedList cursor-sealing key. It is separate from the agent, user,
// OIDC and download-signing keys (see download_signing.go): it never signs
// or verifies a credential, only seals a resume position, so its blast
// radius on rotation or compromise is limited to pagination cursors.
const SecretKeyListCursorKey = "list_cursor_key"

// listCursorSealDomain domain-separates the AEAD's associated data from any
// other AES-GCM use of the same key and binds it to this scheme; changing it
// invalidates every previously issued cursor the same way rotating the key
// does (see listCursorSealer.Open). The wire version marker is
// listCursorPrefix.
const listCursorSealDomain = "scion-list-cursor-v1:"

// listCursorPrefix is the literal, cheap-to-check version marker every
// sealed cursor starts with. It lets a server reject a cursor from an
// unknown or future version (or one that is not a sealed cursor at all)
// before spending an AEAD open on it, and gives a future key-rotation or
// scheme change (a "c2." prefix) a dispatch point that does not require
// trial-decrypting under every version's key and AAD.
const listCursorPrefix = "c1."

// listCursorSealDomainV2 and listCursorPrefixV2 are the versioned
// (key-ID-carrying) cursor's AAD domain and wire marker: the AAD is
// listCursorSealDomainV2 + kid + ":" + binding and the cursor is
// listCursorPrefixV2 + kid + "." + base64url(nonce+ciphertext).
const (
	listCursorSealDomainV2 = "scion-list-cursor-v2:"
	listCursorPrefixV2     = "c2."
)

// errInvalidCursor is returned for every cursor failure a caller can hit --
// malformed input, truncation, a tampered byte, a cursor sealed under a key
// this sealer does not currently hold, or a binding (endpoint, filter or
// caller) that does not match the one the cursor was sealed under -- so all
// cursor failures get one uniform response. invalidCursorError has a
// single (empty) value, so errors.Is matches it as it would a sentinel.
var errInvalidCursor error = invalidCursorError{}

// invalidCursorError is the type of errInvalidCursor.
type invalidCursorError struct{}

func (invalidCursorError) Error() string { return "invalid cursor" }

// HTTPStatus implements httpStatusError: a 400 invalid_cursor.
func (invalidCursorError) HTTPStatus() (int, string, string) {
	return http.StatusBadRequest, ErrCodeInvalidCursor, invalidCursorMessage
}

// errListCursorSealerUnavailable is returned by Seal when called on a nil
// sealer -- a state New() never produces in production (it always either
// provisions a sealer or fails startup outright), but one a test
// constructing a bare Server{} can reach. Failing closed here (no cursor is
// emitted; the caller turns this into a 500) is the same choice Open makes
// for a nil sealer via openAndValidateListCursor, just surfaced as a
// distinct error since an unsealable next page is a server-side problem,
// not a bad cursor the client sent.
var errListCursorSealerUnavailable = errors.New("list cursor sealer unavailable")

// listCursorSealer seals authorizedList's client-facing cursors with
// AES-256-GCM so a cursor carries no readable item ID or created time.
// Seal's output is opaque; Open only recovers the sealed plaintext when
// given the exact binding it was sealed under, so a cursor opened under a
// different query or caller fails the same way a tampered one does.
//
// The sealing keys are one purpose of a signing ring (capability_keys.go;
// ptone/scion#1530 Phase 4). The active generation seals; the ring's emit
// setting picks the wire form:
//
//	c1.<base64url(nonce+ciphertext)>        AAD "scion-list-cursor-v1:" + binding
//	c2.<kid>.<base64url(nonce+ciphertext)>  AAD "scion-list-cursor-v2:" + kid + ":" + binding
//
// Open reads both: a c2 cursor with generation kid only (never another
// key), a c1 cursor with the ring's legacy readers. A cursor has no
// lifetime of its own, so it opens only while its generation is before
// verify_until: once a generation is retired its outstanding cursors fail
// as invalid_cursor and the client restarts from the first page. No cursor
// is promised to survive retirement.
//
// A sealed cursor never confers access by itself: it only carries a
// position. Every page authorizedList returns -- including the first page
// of a resumed walk -- still runs live per-item authorization; see
// authorizedList's own doc comment.
type listCursorSealer struct {
	keys capabilityKeys
}

// listCursorAEAD builds the AES-256-GCM AEAD of one 32-byte sealing key.
func listCursorAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("list cursor sealer: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("list cursor sealer: %w", err)
	}
	return aead, nil
}

// newListCursorSealer builds a sealer from one fixed 32-byte AES-256 key
// (legacy mode): it seals the c1 form and opens c1 and the c2 form whose
// key ID is "legacy" (see fixedCapabilityKeys).
func newListCursorSealer(key []byte) (*listCursorSealer, error) {
	if _, err := listCursorAEAD(key); err != nil {
		return nil, err
	}
	return &listCursorSealer{keys: fixedCapabilityKeys(key)}, nil
}

// newRingListCursorSealer builds a sealer over ring-mode keys. Every
// generation's purpose key is a 32-byte SHA-256 derivation, so each builds
// an AES-256 AEAD.
func newRingListCursorSealer(keys capabilityKeys) *listCursorSealer {
	return &listCursorSealer{keys: keys}
}

// Seal encodes inner -- the existing plaintext authorizedListCursor
// encoding -- into an opaque, authenticated cursor bound to binding
// (scopedCursorBinding's output: the endpoint, normalized filter and
// caller identity context), in the form the ring selects (see
// listCursorSealer). It never logs inner or the key. Called on a nil
// sealer, it fails closed with errListCursorSealerUnavailable instead of
// panicking; see that error's doc comment. When no key may seal now (the
// active generation reached its sign_until) it returns
// errCapabilityIssuanceClosed and no cursor.
func (l *listCursorSealer) Seal(inner, binding string) (string, error) {
	return l.seal(listCursorScheme, inner, binding)
}

// Open recovers the plaintext inner cursor Seal produced under binding, and
// additionally re-validates it with validateAuthorizedListCursor as a
// structural sanity check on the decrypted plaintext. It returns
// errInvalidCursor -- never a partially authenticated value, and never a
// logged one -- for anything else: a missing or unrecognized version
// prefix, a malformed or unknown key ID, malformed base64, truncation, a
// flipped byte, a binding that does not match the query or caller the
// cursor was sealed under, a legacy (pre-sealing) plaintext cursor, or a
// cursor sealed under a key this sealer does not currently hold or that
// has been retired (for example after key rotation). Called on a nil
// sealer, it also returns errInvalidCursor rather than panicking, matching
// Seal's fail-closed behavior; openAndValidateListCursor also rejects a
// non-empty cursor when the sealer is nil.
func (l *listCursorSealer) Open(sealed, binding string) (string, error) {
	return l.open(listCursorScheme, sealed, binding, func(inner string) bool {
		return validateAuthorizedListCursor(inner, binding) == nil
	})
}

// listPositionSealDomain/listPositionPrefix and their V2 pair are
// SealPosition's AAD domains and wire markers, in the same two forms as the
// list cursor's (listCursorSealer):
//
//	p1.<base64url(nonce+ciphertext)>        AAD "scion-list-position-v1:" + binding
//	p2.<kid>.<base64url(nonce+ciphertext)>  AAD "scion-list-position-v2:" + kid + ":" + binding
//
// Every domain and marker differs from the list cursor's, so a position
// cursor never opens as a list cursor and a list cursor never opens as a
// position cursor, although both use the same keys.
const (
	listPositionSealDomain   = "scion-list-position-v1:"
	listPositionPrefix       = "p1."
	listPositionSealDomainV2 = "scion-list-position-v2:"
	listPositionPrefixV2     = "p2."
)

// listSealScheme is one sealed-cursor scheme's wire markers and AAD
// domains, legacy (key-ID-less) and versioned. Seal/Open and
// SealPosition/OpenPosition share seal and open and differ only in their
// scheme, and in that Open checks the plaintext's shape.
type listSealScheme struct {
	prefixV1, domainV1, prefixV2, domainV2 string
}

var (
	listCursorScheme   = listSealScheme{listCursorPrefix, listCursorSealDomain, listCursorPrefixV2, listCursorSealDomainV2}
	listPositionScheme = listSealScheme{listPositionPrefix, listPositionSealDomain, listPositionPrefixV2, listPositionSealDomainV2}
)

// SealPosition seals an opaque resume position for a list whose position
// does not fit authorizedList's "created,id" form (for example a sort
// value and a conversation key). It seals exactly as Seal does (the ring's
// active generation, the form the ring's emit setting selects, the same
// binding and failures) under its own scheme (listPositionScheme). The
// caller validates the position OpenPosition returns: unlike Open, it does
// not check the plaintext's shape.
func (l *listCursorSealer) SealPosition(position, binding string) (string, error) {
	return l.seal(listPositionScheme, position, binding)
}

// OpenPosition recovers the position SealPosition sealed under binding, as
// Open does for a list cursor (a p2 cursor with generation kid only, while
// it is before verify_until; a p1 cursor with the ring's legacy readers).
// Any failure (an empty or unrecognized cursor, a malformed or unknown key
// ID, malformed base64, truncation, a flipped byte, another binding, a
// list cursor, a retired generation, or a nil sealer) is errInvalidCursor.
func (l *listCursorSealer) OpenPosition(sealed, binding string) (string, error) {
	return l.open(listPositionScheme, sealed, binding, nil)
}

// seal seals plaintext under binding in scheme: with the ring's active key,
// in the versioned form when the ring emits it. A nil sealer fails closed
// with errListCursorSealerUnavailable; a ring that may not issue now
// returns errCapabilityIssuanceClosed.
func (l *listCursorSealer) seal(scheme listSealScheme, plaintext, binding string) (string, error) {
	if l == nil {
		return "", errListCursorSealerUnavailable
	}
	key, versioned, err := l.keys.issue()
	if err != nil {
		return "", err
	}
	aead, err := listCursorAEAD(key.Bytes())
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		// crypto/rand failing is unrecoverable for this process: there is no
		// safe cursor left to hand back, sealed or otherwise.
		panic("list cursor sealer: generating nonce: " + err.Error())
	}
	prefix, aad := scheme.prefixV1, scheme.domainV1+binding
	if versioned {
		prefix, aad = scheme.prefixV2+key.ID+".", scheme.domainV2+key.ID+":"+binding
	}
	ciphertext := aead.Seal(nil, nonce, []byte(plaintext), []byte(aad))
	return prefix + base64.RawURLEncoding.EncodeToString(append(nonce, ciphertext...)), nil
}

// open recovers what seal sealed under binding in scheme, trying the keys
// that may have sealed it (the cursor's generation only, or the legacy
// readers for the key-ID-less form). check, when set, must accept the
// plaintext. Every failure is errInvalidCursor.
func (l *listCursorSealer) open(scheme listSealScheme, sealed, binding string, check func(string) bool) (string, error) {
	if l == nil {
		return "", errInvalidCursor
	}
	kid, body := "", ""
	if rest, ok := strings.CutPrefix(sealed, scheme.prefixV2); ok {
		var found bool
		kid, body, found = strings.Cut(rest, ".")
		if !found || !capabilityKeyIDPattern.MatchString(kid) {
			return "", errInvalidCursor
		}
	} else if rest, ok := strings.CutPrefix(sealed, scheme.prefixV1); ok {
		body = rest
	} else {
		return "", errInvalidCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return "", errInvalidCursor
	}
	aad := scheme.domainV1 + binding
	if kid != "" {
		aad = scheme.domainV2 + kid + ":" + binding
	}
	for _, k := range l.keys.candidates(kid) {
		aead, err := listCursorAEAD(k.Bytes())
		if err != nil {
			continue
		}
		nonceSize := aead.NonceSize()
		if len(raw) < nonceSize {
			return "", errInvalidCursor
		}
		plaintext, err := aead.Open(nil, raw[:nonceSize], raw[nonceSize:], []byte(aad))
		if err != nil {
			continue
		}
		out := string(plaintext)
		if check != nil && !check(out) {
			return "", errInvalidCursor
		}
		return out, nil
	}
	return "", errInvalidCursor
}

// openAndValidateListCursor turns a raw, client-supplied query-string cursor
// into the plaintext cursor the existing store/authorizedList plumbing
// expects. An empty cursor (a first-page request) is always valid and
// returns "" unconditionally, without touching sealer -- so a fresh first
// page always works even when sealer is nil, a key rotated, or a cursor
// from a previous key is being rejected elsewhere in the same request.
func openAndValidateListCursor(sealer *listCursorSealer, sealed, binding string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	if sealer == nil {
		return "", errInvalidCursor
	}
	return sealer.Open(sealed, binding)
}

// initListCursorSealer loads or creates the list-cursor sealing key through
// the same persistence path as the Hub's other signing keys (see
// initDownloadSigningKey), and follows the same stable-key failure policy:
// a GCP secret backend or RequireStableSigningKey makes a missing,
// unloadable, or wrong-length key (AES-256 requires exactly 32 bytes) a
// startup failure. Replicas that disagree on this key would otherwise fail
// every cross-replica cursor resume -- confusing, since it surfaces as an
// intermittent ErrCodeInvalidCursor 400, but never unsafe: a cursor sealed
// under a key this hub does not hold only ever fails closed (see
// listCursorSealer.Open), and a fresh first-page request (no cursor) is
// unaffected either way.
//
// Otherwise (local development, single-node hubs) it falls back to an
// ephemeral in-memory key: a restart just invalidates outstanding cursors,
// the same fallback the download-signing key uses.
//
// In keyring mode the keys come from the signing ring instead (see
// capability_keys.go) and nothing is read from the secret backend.
func (s *Server) initListCursorSealer(ctx context.Context) error {
	if s.keyringManaged() {
		keys, err := s.managedCapabilityKeys(SecretKeyListCursorKey)
		if err != nil {
			return err
		}
		s.listCursorSealer = newRingListCursorSealer(keys)
		return nil
	}
	key, err := s.ensureSigningKey(ctx, SecretKeyListCursorKey, nil)
	if err == nil && len(key) != 32 {
		err = fmt.Errorf("list cursor key must be 32 bytes for AES-256, got %d", len(key))
	}
	if err != nil {
		_, isGCPBackend := s.secretBackend.(*secret.GCPBackend)
		if isGCPBackend || s.config.RequireStableSigningKey {
			return fmt.Errorf("list cursor key: %w", err)
		}
		slog.Warn("List cursor key could not be loaded or persisted; using an ephemeral in-memory key "+
			"(outstanding pagination cursors will not validate on other replicas or after restart)",
			"error", err)
		key = make([]byte, 32)
		if _, rerr := rand.Read(key); rerr != nil {
			return fmt.Errorf("generate ephemeral list cursor key: %w", rerr)
		}
		s.recordSigningKeySource(SecretKeyListCursorKey, signingKeySourceEphemeral)
	}
	sealer, err := newListCursorSealer(key)
	if err != nil {
		return fmt.Errorf("list cursor key: %w", err)
	}
	s.listCursorSealer = sealer
	return nil
}

// listScopedDirect executes a store list query whose authorization scope has
// already been pushed into the store filter, while preserving opaque sealed
// cursors (listCursorSealer) bound to the endpoint, query filter, and caller.
func listScopedDirect[T any](
	ctx context.Context,
	requestCursor string,
	pageLimit int,
	cursorBinding string,
	sealer *listCursorSealer,
	list func(context.Context, store.ListOptions) (*store.ListResult[T], error),
) (authorizedListResult[T], error) {
	cursor, err := openAndValidateListCursor(sealer, requestCursor, cursorBinding)
	if err != nil {
		return authorizedListResult[T]{}, err
	}
	result, err := list(ctx, store.ListOptions{
		Limit:         pageLimit,
		Cursor:        cursor,
		CursorBinding: cursorBinding,
	})
	if err != nil {
		return authorizedListResult[T]{}, err
	}
	nextCursor := result.NextCursor
	if nextCursor != "" {
		sealed, err := sealer.Seal(nextCursor, cursorBinding)
		if err != nil {
			return authorizedListResult[T]{}, err
		}
		nextCursor = sealed
	}
	return authorizedListResult[T]{
		Items:      result.Items,
		NextCursor: nextCursor,
		TotalCount: result.TotalCount,
	}, nil
}

// listAuthorizedOrAll runs either the bounded per-resource authorization scan
// or the direct store query selected by the caller's visibility decision.
//
// requestCursor is the raw, opaque cursor a client sent (or "" for a first
// page); the returned NextCursor is opaque the same way. sealer opens
// requestCursor and seals the result on BOTH paths below, so a list
// endpoint's cursor format never depends on which path the caller's
// authority happened to select that request -- an identity that gains or
// loses wide access between page 1 and page 2 still gets a cursor the other
// path accepts. See listCursorSealer's doc comment; a resumed cursor is
// still only a position, never an access grant, on either path.
func listAuthorizedOrAll[T any](
	ctx context.Context,
	identity Identity,
	requestCursor string,
	pageLimit int,
	cursorBinding string,
	sealer *listCursorSealer,
	authorizeEach bool,
	list func(context.Context, store.ListOptions) (*store.ListResult[T], error),
	resource func(*T) Resource,
	cursorFor func(*T) string,
	read func(context.Context, Identity, []Resource) ([]bool, error),
) (authorizedListResult[T], error) {
	cursor, err := openAndValidateListCursor(sealer, requestCursor, cursorBinding)
	if err != nil {
		return authorizedListResult[T]{}, err
	}

	if !authorizeEach {
		result, err := list(ctx, store.ListOptions{
			Limit:         pageLimit,
			Cursor:        cursor,
			CursorBinding: cursorBinding,
		})
		if err != nil {
			return authorizedListResult[T]{}, err
		}
		nextCursor := result.NextCursor
		if nextCursor != "" {
			sealed, err := sealer.Seal(nextCursor, cursorBinding)
			if err != nil {
				return authorizedListResult[T]{}, err
			}
			nextCursor = sealed
		}
		return authorizedListResult[T]{
			Items:      result.Items,
			NextCursor: nextCursor,
			TotalCount: result.TotalCount,
		}, nil
	}

	result, err := authorizedList(ctx, identity, cursor, pageLimit,
		func(ctx context.Context, cursor string, limit int) (authorizedCandidatePage[T], error) {
			page, err := list(ctx, store.ListOptions{
				Limit:          limit,
				Cursor:         cursor,
				SkipTotalCount: true,
				CursorBinding:  cursorBinding,
			})
			if err != nil {
				return authorizedCandidatePage[T]{}, err
			}
			return authorizedCandidatePage[T]{Items: page.Items, NextCursor: page.NextCursor}, nil
		}, resource, cursorFor, read)
	if err != nil {
		return authorizedListResult[T]{}, err
	}
	if result.NextCursor != "" {
		sealed, err := sealer.Seal(result.NextCursor, cursorBinding)
		if err != nil {
			return authorizedListResult[T]{}, err
		}
		result.NextCursor = sealed
	}
	return result, nil
}
