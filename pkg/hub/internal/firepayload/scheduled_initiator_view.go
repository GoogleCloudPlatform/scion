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

package firepayload

// ScheduledInitiator is the read-time view of a scheduled row's
// InitiatorAttribution (plan §3.5's scheduledInitiator read helper). A row
// written before E.2b (AttributionVersion NULL/0), or one whose credential
// kind is legacy_unknown for any other reason (no recordable provenance at
// capture time), always reads as LegacyUnknown with every other field empty
// — never as an interactive credential. E.2b's own tests assert this
// record; B.3's tests assert the authority decision built on it (fire-time
// recheck, ceiling, legacy_unknown handling) — this type carries no
// authority of its own.
type ScheduledInitiator struct {
	PrincipalKind      string
	PrincipalID        string
	CredentialKind     string // session | uat | agent | dev_local | legacy_unknown -- never "interactive"
	CredentialID       string
	CredentialSnapshot string // bounded JSON; "" when absent
	LegacyUnknown      bool
}
