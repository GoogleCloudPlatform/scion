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
package entadapter

import (
	"context"
	"errors"
	"fmt"

	"entgo.io/ent/dialect"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubsetting"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ReadVoiceConfirmAuthority reads one user's saved confirmation preference
// with its preference revision and the Hub voice policy with the operational
// settings revision, as one consistent pair.
//
// The user row is read under a share lock (Postgres) so a preference writer
// cannot interleave, and both settings rows (the voice section and the
// reserved revision row) are read in a single statement so the policy value
// and its revision always match. The operational-settings revision is bumped
// in the same transaction as every voice policy write or reset and is never
// reused, so it serves as the monotonic Hub policy revision.
//
// A missing voice section is the default policy (no restriction); an
// unreadable section or user row is an error, never a grant.
func (s *UserStore) ReadVoiceConfirmAuthority(ctx context.Context, userID string) (store.VoiceConfirmAuthority, error) {
	uid, err := parseGetID(userID)
	if err != nil {
		return store.VoiceConfirmAuthority{}, err
	}
	tx, err := s.client.Tx(ctx)
	client := s.client
	if err == nil {
		defer func() { _ = tx.Rollback() }()
		client = tx.Client()
	} else if !errors.Is(err, ent.ErrTxStarted) {
		return store.VoiceConfirmAuthority{}, fmt.Errorf("begin tx: %w", err)
	}

	uq := client.User.Query().Where(user.IDEQ(uid))
	if client.Driver().Dialect() == dialect.Postgres {
		uq = uq.ForShare()
	}
	u, err := uq.Only(ctx)
	if err != nil {
		return store.VoiceConfirmAuthority{}, mapError(err)
	}
	out := store.VoiceConfirmAuthority{}
	if p := u.Preferences; p != nil {
		if p.VoiceConfirmBeforeSending != nil {
			v := *p.VoiceConfirmBeforeSending
			out.Preference = &v
		}
		out.PrefRevision = p.VoicePrefRevision
	}

	rows, err := client.HubSetting.Query().
		Where(hubsetting.SectionIn(opsettings.VoiceSectionName, store.HubSettingsRevisionSection)).
		All(ctx)
	if err != nil {
		return store.VoiceConfirmAuthority{}, fmt.Errorf("read voice policy: %w", err)
	}
	for _, row := range rows {
		switch row.Section {
		case store.HubSettingsRevisionSection:
			out.PolicyRevision = row.Revision
		case opsettings.VoiceSectionName:
			vs, perr := opsettings.ParseVoiceDoc(row.Value)
			if perr != nil {
				return store.VoiceConfirmAuthority{}, fmt.Errorf("read voice policy: %w", perr)
			}
			out.HubRequiresConfirmation = vs.RequireConfirmation
		}
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			return store.VoiceConfirmAuthority{}, fmt.Errorf("commit tx: %w", err)
		}
	}
	return out, nil
}
