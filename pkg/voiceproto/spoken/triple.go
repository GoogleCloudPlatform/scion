// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package spoken

import (
	"context"
	"errors"
)

// Mode is the effective confirmation mode of one request.
type Mode string

const (
	// ModeOn requires spoken readback and a separate spoken confirmation.
	ModeOn Mode = "on"
	// ModeOff skips only the readback and second turn.
	ModeOff Mode = "off"
)

// Triple is the atomic authority snapshot bound at creation, claim and final
// recheck: the effective mode with the per-user preference revision and the
// Hub policy revision it was derived from.
type Triple struct {
	Mode      Mode
	PrefRev   int64
	PolicyRev int64
	// HubRestricted is true when the Hub restriction (not the user) is why
	// the mode is on although the saved preference is off. It is derived from
	// the same atomic read and compared with the rest, so the restriction
	// announcement can never be stale.
	HubRestricted bool
}

// ErrAuthorityUnknown means the effective mode or a revision could not be
// verified. It always blocks dispatch and never selects the off mode.
var ErrAuthorityUnknown = errors.New("spoken: confirmation authority unknown")

// ErrTripleChanged means a bound triple no longer matches the authoritative
// one (a value changed, even if it changed back).
var ErrTripleChanged = errors.New("spoken: confirmation authority changed")

// Authority reads the current triple for one user. Implementations MUST read
// the saved preference, its revision and the Hub policy plus its revision in
// one consistent transaction (or equivalent atomic conditional read); a cache,
// sequential independent reads or a process-local lock do not qualify.
type Authority interface {
	ReadTriple(ctx context.Context, userID string) (Triple, error)
}

// EffectiveMode derives the mode from the saved preference and the Hub
// restriction. Only an explicit stored false with no Hub restriction is off.
func EffectiveMode(pref *bool, hubRequiresConfirmation bool) Mode {
	if pref != nil && !*pref && !hubRequiresConfirmation {
		return ModeOff
	}
	return ModeOn
}

// Valid reports whether t carries a known mode and non-negative revisions. A
// zero Mode is unverified; revision 0 is a legitimate value (nothing stored yet).
func (t Triple) Valid() bool {
	return (t.Mode == ModeOn || t.Mode == ModeOff) && t.PrefRev >= 0 && t.PolicyRev >= 0
}

// Recheck re-reads the authoritative triple and compares all three values with
// bound. Any read error, invalid triple or mismatch fails closed.
func Recheck(ctx context.Context, a Authority, userID string, bound Triple) error {
	if a == nil {
		return ErrAuthorityUnknown
	}
	cur, err := a.ReadTriple(ctx, userID)
	if err != nil || !cur.Valid() {
		return ErrAuthorityUnknown
	}
	if cur != bound {
		return ErrTripleChanged
	}
	return nil
}
