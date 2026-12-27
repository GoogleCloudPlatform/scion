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
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

type authStore struct {
	store.Store
	au  store.VoiceConfirmAuthority
	err error
}

func (a authStore) ReadVoiceConfirmAuthority(context.Context, string) (store.VoiceConfirmAuthority, error) {
	return a.au, a.err
}

type plainStore struct{ store.Store }

func TestStoreAuthorityReadTriple(t *testing.T) {
	off := false
	ctx := context.Background()
	src := func(s store.Store) func() store.Store { return func() store.Store { return s } }

	got, err := StoreAuthority{Source: src(authStore{au: store.VoiceConfirmAuthority{Preference: &off, PrefRevision: 4, PolicyRevision: 9}})}.ReadTriple(ctx, "u")
	if err != nil || got != (spoken.Triple{Mode: spoken.ModeOff, PrefRev: 4, PolicyRev: 9}) {
		t.Fatalf("off: %+v %v", got, err)
	}
	got, _ = StoreAuthority{Source: src(authStore{au: store.VoiceConfirmAuthority{Preference: &off, HubRequiresConfirmation: true, PrefRevision: 4, PolicyRevision: 9}})}.ReadTriple(ctx, "u")
	if got.Mode != spoken.ModeOn || !got.HubRestricted {
		t.Fatalf("hub restriction must win and be announced: %+v", got)
	}
	got, _ = StoreAuthority{Source: src(authStore{})}.ReadTriple(ctx, "u")
	if got.Mode != spoken.ModeOn {
		t.Fatalf("absent preference resolves on: %+v", got)
	}
	for name, a := range map[string]StoreAuthority{
		"read error":    {Source: src(authStore{err: errors.New("boom")})},
		"no capability": {Source: src(plainStore{})},
		"nil source":    {},
		"negative rev":  {Source: src(authStore{au: store.VoiceConfirmAuthority{PrefRevision: -1}})},
	} {
		if tr, err := a.ReadTriple(ctx, "u"); !errors.Is(err, spoken.ErrAuthorityUnknown) || tr != (spoken.Triple{}) {
			t.Errorf("%s: %+v %v", name, tr, err)
		}
	}
	if _, err := (StoreAuthority{Source: src(authStore{})}).ReadTriple(ctx, ""); !errors.Is(err, spoken.ErrAuthorityUnknown) {
		t.Error("empty user must be unknown")
	}
}
