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
package voice

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// StoreAuthority adapts a store to spoken.Authority. It succeeds only when
// the store provides the consistent preference+policy read; anything else
// (no capability, read error, invalid values) is an unknown authority that
// blocks dispatch and never resolves to the off mode.
type StoreAuthority struct {
	// Source returns the live store; it is a func so the Hub can hand over its
	// current store without this package holding a stale reference.
	Source func() store.Store
}

var _ spoken.Authority = StoreAuthority{}

// ReadTriple implements spoken.Authority.
func (a StoreAuthority) ReadTriple(ctx context.Context, userID string) (spoken.Triple, error) {
	if a.Source == nil || userID == "" {
		return spoken.Triple{}, spoken.ErrAuthorityUnknown
	}
	r, ok := a.Source().(store.VoiceConfirmAuthorityReader)
	if !ok {
		return spoken.Triple{}, spoken.ErrAuthorityUnknown
	}
	au, err := r.ReadVoiceConfirmAuthority(ctx, userID)
	if err != nil || au.PrefRevision < 0 || au.PolicyRevision < 0 {
		return spoken.Triple{}, spoken.ErrAuthorityUnknown
	}
	return spoken.Triple{
		Mode:          spoken.EffectiveMode(au.Preference, au.HubRequiresConfirmation),
		PrefRev:       au.PrefRevision,
		PolicyRev:     au.PolicyRevision,
		HubRestricted: au.HubRequiresConfirmation && au.Preference != nil && !*au.Preference,
	}, nil
}
