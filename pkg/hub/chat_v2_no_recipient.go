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
	"strconv"
	"strings"
)

// humanDisplaySlug returns the canonical mention slug for a human display name:
// trimmed, lower-cased, with every Unicode whitespace run collapsed to a single
// hyphen. Mirrors TS toMentionSlug (web/src/components/shared/chat/prose-mentions.ts).
func humanDisplaySlug(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), "-"))
}

// humanMentionHandles returns the lower-cased @mention handles (without the
// leading @) that may refer to human member m: their raw lower-cased display
// name, its canonical hyphenated slug (humanDisplaySlug, e.g. "John Smith" ->
// "john-smith"), their full email, and their email local part (username-style,
// e.g. "alice" for "alice@example.com").
//
// This helper is for "is a human" checks (no-recipient detection via
// mentionMatchesMember and agent mention fan-out human suppression via
// humanMentionNameSet / dropHumanMentionResults). It must NOT be used for
// identity resolution — use buildHumanHandleIndex instead so colliding handles
// are disambiguated rather than silently mis-resolved.
func humanMentionHandles(m chatMemberEntry) []string {
	if m.Kind != "" && m.Kind != "user" {
		return nil
	}
	var handles []string
	if m.DisplayName != "" {
		display := strings.ToLower(m.DisplayName)
		handles = append(handles, display)
		if slug := humanDisplaySlug(m.DisplayName); slug != "" && slug != display {
			handles = append(handles, slug)
		}
	}
	if m.Email != "" {
		email := strings.ToLower(m.Email)
		handles = append(handles, email)
		if at := strings.IndexByte(email, '@'); at > 0 {
			handles = append(handles, email[:at])
		}
	}
	return handles
}

// handleTarget records the identity-resolution outcome for a lower-cased
// mention handle in a member set: either a unique human userID or ambiguous.
type handleTarget struct {
	userID       string
	principalKey string
	ambiguous    bool
}

// buildHumanHandleIndex maps each lower-cased mention handle produced by human
// members in members to either a unique human target or ambiguous=true.
//
// A handle is ambiguous when two or more distinct principals (humans in members
// plus agentSlugs in scope and any Kind=="agent" entries in members) produce it.
// When a human handle equals an agent slug, the agent keeps the handle and the
// human handle is marked ambiguous for human resolution.
func buildHumanHandleIndex(members []chatMemberEntry, agentSlugs []string) map[string]handleTarget {
	index := make(map[string]handleTarget, len(members)*4+len(agentSlugs))
	markAgentSlug := func(raw string) {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			return
		}
		index[s] = handleTarget{ambiguous: true}
		if slug := humanDisplaySlug(raw); slug != "" && slug != s {
			index[slug] = handleTarget{ambiguous: true}
		}
	}
	for _, slug := range agentSlugs {
		markAgentSlug(slug)
	}
	for _, m := range members {
		if m.Kind == "agent" {
			markAgentSlug(m.Slug)
		}
	}
	for i, m := range members {
		if m.Kind != "" && m.Kind != "user" {
			continue
		}
		var pKey string
		switch {
		case m.ID != "":
			pKey = "id:" + m.ID
		case m.Email != "":
			pKey = "email:" + strings.ToLower(strings.TrimSpace(m.Email))
		default:
			pKey = "idx:" + strconv.Itoa(i)
		}
		seenForMember := make(map[string]struct{}, 4)
		for _, h := range humanMentionHandles(m) {
			if _, dup := seenForMember[h]; dup {
				continue
			}
			seenForMember[h] = struct{}{}
			prev, exists := index[h]
			if !exists {
				index[h] = handleTarget{userID: m.ID, principalKey: pKey}
			} else if prev.ambiguous || prev.principalKey != pKey {
				index[h] = handleTarget{ambiguous: true}
			}
		}
	}
	return index
}

// mentionMatchesMember reports whether an @mention name refers to a project
// human member using humanMentionHandles, case-insensitively. For "is a human"
// checks only; do not use for identity resolution (use buildHumanHandleIndex).
func mentionMatchesMember(name string, m chatMemberEntry) bool {
	if name == "" {
		return false
	}
	n := strings.ToLower(name)
	for _, h := range humanMentionHandles(m) {
		if n == h {
			return true
		}
	}
	return false
}

// threadMessageUnaddressed reports whether a thread message that resolved
// no agent recipient is provably addressed to no person, so it can be
// recorded as no_recipient. It returns false, keeping the previous state,
// whenever the message may be addressed to someone or that cannot be
// decided:
//
//   - it quote-replies to anything but the sender's own user message, in
//     any thread (another person, an agent, a bridged sender with no user
//     ID, any other sender kind), or to a message that cannot be found;
//   - it @mentions a project member other than the sender;
//   - a lookup it needs fails.
//
// members supplies the project's human members; see projectMembersOnce.
func (s *Server) threadMessageUnaddressed(ctx context.Context, members func() ([]chatMemberEntry, error), mentionNames []string, replyToID, senderUserID string) bool {
	if replyToID != "" {
		refMsgs, err := s.store.GetMessagesByIDs(ctx, []string{replyToID})
		if err != nil {
			return false
		}
		ref := refMsgs[replyToID]
		ownMessage := ref != nil && strings.HasPrefix(ref.Sender, "user:") && ref.SenderID == senderUserID
		if !ownMessage {
			return false
		}
	}
	if len(mentionNames) == 0 {
		return true
	}
	mentioned, err := mentionsProjectHuman(members, mentionNames, senderUserID)
	return err == nil && !mentioned
}

// mentionsProjectHuman reports whether a message is addressed to at least
// one mentioned project member other than its sender. A store error is
// returned rather than read as "no member mentioned".
func mentionsProjectHuman(memberSource func() ([]chatMemberEntry, error), mentionNames []string, senderUserID string) (bool, error) {
	if len(mentionNames) == 0 {
		return false, nil
	}
	members, err := memberSource()
	if err != nil {
		return false, err
	}
	// Check every member rather than resolving each name to one ID: two
	// members can share a display name (or one's name can equal another's
	// email local part), and a match on the sender must not hide a match on
	// someone else.
	for _, name := range mentionNames {
		for _, m := range members {
			if m.ID != senderUserID && mentionMatchesMember(name, m) {
				return true, nil
			}
		}
	}
	return false, nil
}

// projectMembersOnce returns a function that fetches projectID's human
// members with projectHumanMembersStrict on first use and returns the same
// result afterwards, so one send reads the member list at most once. An
// empty projectID yields no members.
func (s *Server) projectMembersOnce(ctx context.Context, projectID string) func() ([]chatMemberEntry, error) {
	var (
		done    bool
		members []chatMemberEntry
		err     error
	)
	return func() ([]chatMemberEntry, error) {
		if !done {
			done = true
			if projectID != "" {
				members, err = s.projectHumanMembersStrict(ctx, projectID)
			}
		}
		return members, err
	}
}

// projectHumanMembersStrict is resolveProjectHumanMembers without its
// best-effort error handling: a failed member listing or user lookup is
// returned instead of being skipped. Users are fetched in one batch; a
// member whose user record no longer exists is skipped.
func (s *Server) projectHumanMembersStrict(ctx context.Context, projectID string) ([]chatMemberEntry, error) {
	projectMembers, err := s.store.ListProjectMembers(ctx, projectID)
	if err != nil {
		return nil, err
	}
	userIDs := make([]string, 0, len(projectMembers))
	seen := make(map[string]bool, len(projectMembers))
	for _, m := range projectMembers {
		if m == nil || seen[m.UserID] {
			continue
		}
		seen[m.UserID] = true
		userIDs = append(userIDs, m.UserID)
	}
	if len(userIDs) == 0 {
		return nil, nil
	}
	users, err := s.store.GetUsersByIDs(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	humans := make([]chatMemberEntry, 0, len(userIDs))
	for _, id := range userIDs {
		u := users[id]
		if u == nil {
			continue
		}
		humans = append(humans, chatMemberEntry{
			ID:          u.ID,
			Kind:        "user",
			DisplayName: u.DisplayName,
			Email:       u.Email,
		})
	}
	return humans, nil
}
