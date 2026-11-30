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

package jira

import (
	"context"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

// Compile-time assertion that ActorIdentity implements source.ActorIdentity.
var _ source.ActorIdentity = (*ActorIdentity)(nil)

// IsSelfActor reports whether accountID matches any Atlassian service account
// (ASA) ID in asaAccountIDs. Empty accountIDs or empty sets always return false.
func IsSelfActor(accountID string, asaAccountIDs map[string]struct{}) bool {
	id := strings.TrimSpace(accountID)
	if id == "" || len(asaAccountIDs) == 0 {
		return false
	}
	_, ok := asaAccountIDs[id]
	return ok
}

// IsSelfActor reports whether the normalised event's actor matches any
// registered Atlassian service account ID in asaAccountIDs.
func (r Result) IsSelfActor(asaAccountIDs map[string]struct{}) bool {
	return IsSelfActor(r.Actor.ID, asaAccountIDs)
}

// ActorIdentity implements source.ActorIdentity for Jira's ASA pool self-loop
// guard: an event caused by any Atlassian service account registered in the
// Hub's pool is treated as self and dropped at webhook ingress.
//
// Fail-closed behaviour: when Resolve returns a non-nil error, IsSelf returns
// true (treat as self/drop) so a transient ASA-pool lookup failure cannot open
// a self-trigger loop.
type ActorIdentity struct {
	// Resolve returns the current set of registered ASA accountIds.
	// When non-nil, it takes precedence over AccountIDs. If Resolve returns an
	// error, IsSelf fails closed and returns true.
	Resolve func(ctx context.Context) (map[string]struct{}, error)
	// AccountIDs holds a static set of ASA accountIds used when Resolve is nil.
	AccountIDs map[string]struct{}
}

// NewActorIdentity constructs a static ActorIdentity from a list of ASA
// account IDs. Blank entries are ignored.
func NewActorIdentity(accountIDs ...string) *ActorIdentity {
	set := make(map[string]struct{}, len(accountIDs))
	for _, id := range accountIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	return &ActorIdentity{AccountIDs: set}
}

// IsSelf reports whether sender.ID matches any registered ASA accountId.
// When Resolve returns an error, IsSelf fails closed and returns true so an
// unavailable ASA pool cannot permit self-trigger loops.
func (a *ActorIdentity) IsSelf(ctx context.Context, sender source.Principal) bool {
	if a == nil {
		return false
	}
	set := a.AccountIDs
	if a.Resolve != nil {
		var err error
		set, err = a.Resolve(ctx)
		if err != nil {
			return true
		}
	}
	return IsSelfActor(sender.ID, set)
}
