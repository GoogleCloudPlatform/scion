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

// Package artifactmentions resolves, authorizes, and dispatches @mention
// notifications for artifact review comments (ptone/scion#5114).
//
// It is intentionally decoupled from pkg/hub so it can be shared across
// Markdown reviews (#5114) and HTML artifact reviews (#11659).
package artifactmentions

import (
	"strings"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// Principal identifies a resolved user or agent target for a mention.
type Principal struct {
	Kind        string // artifacts.PrincipalKindUser or artifacts.PrincipalKindAgent
	Ref         string // user UUID or agent UUID
	DisplayName string
	Handle      string // handle that matched
	Status      string // e.g. "active", "invited" for users
	ProjectID   string // agent's home project ID (empty for users)
}

// CommentExcerpt is one new or changed CriticMarkup comment (with its 1-based
// document index) that mentioned a recipient.
type CommentExcerpt struct {
	Path  string
	Index int
	Text  string
}

// MentionTarget is one deduplicated resolved principal together with the
// new/changed comments that mentioned them.
type MentionTarget struct {
	Principal Principal
	Comments  []CommentExcerpt
}

// UserCandidate is a caller-readable active or invited user considered during
// mention handle resolution.
type UserCandidate struct {
	ID          string
	Email       string
	DisplayName string
	Status      string
}

// AgentCandidate is a caller-readable non-deleted agent considered during
// mention handle resolution.
type AgentCandidate struct {
	ID        string
	Slug      string
	Name      string
	ProjectID string
}

// ExtractCommentMentions extracts unique @mention handles in first-seen order
// across comments and associates each lowercased handle with the comments that
// mentioned it.
func ExtractCommentMentions(comments []CommentExcerpt, opts messages.MentionOptions) ([]string, map[string][]CommentExcerpt) {
	var handles []string
	seenHandle := make(map[string]bool)
	byHandle := make(map[string][]CommentExcerpt)

	for _, c := range comments {
		if strings.TrimSpace(c.Text) == "" {
			continue
		}
		extracted := messages.ExtractProseMentionsWithOptions(c.Text, opts)
		seenInComment := make(map[string]bool, len(extracted))
		for _, h := range extracted {
			lower := strings.ToLower(strings.TrimSpace(h))
			if lower == "" || seenInComment[lower] {
				continue
			}
			seenInComment[lower] = true
			if !seenHandle[lower] {
				seenHandle[lower] = true
				handles = append(handles, h)
			}
			byHandle[lower] = append(byHandle[lower], c)
		}
	}
	return handles, byHandle
}

// HumanDisplaySlug converts a user's display name into a hyphenated lowercase
// mention slug matching chat's humanDisplaySlug / web toMentionSlug rules.
func HumanDisplaySlug(name string) string {
	var b strings.Builder
	prevHyphen := true
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			b.WriteRune(r)
			prevHyphen = false
		} else if !prevHyphen {
			b.WriteByte('-')
			prevHyphen = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

func userMentionHandles(u UserCandidate) []string {
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			out = append(out, s)
		}
	}
	add(u.Email)
	if idx := strings.IndexByte(u.Email, '@'); idx > 0 {
		add(u.Email[:idx])
	}
	add(u.DisplayName)
	add(HumanDisplaySlug(u.DisplayName))
	return out
}

type agentHandleEntry struct {
	homeMatch     *AgentCandidate
	homeAmbiguous bool
	anyMatch      *AgentCandidate
	anyAmbiguous  bool
}

type humanHandleEntry struct {
	user      *UserCandidate
	ambiguous bool
}

type handleIndex struct {
	agents map[string]*agentHandleEntry
	humans map[string]humanHandleEntry
}

func buildHandleIndex(users []UserCandidate, agents []AgentCandidate, homeScope string) *handleIndex {
	agentIndex := make(map[string]*agentHandleEntry, len(agents)*2)
	agentSlugs := make(map[string]bool, len(agents)*2)
	indexAgentKey := func(raw string, a *AgentCandidate) {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			return
		}
		agentSlugs[k] = true
		if slug := HumanDisplaySlug(raw); slug != "" && slug != k {
			agentSlugs[slug] = true
		}
		entry := agentIndex[k]
		if entry == nil {
			entry = &agentHandleEntry{}
			agentIndex[k] = entry
		}
		if homeScope != "" && a.ProjectID == homeScope {
			if entry.homeMatch == nil {
				entry.homeMatch = a
			} else if entry.homeMatch.ID != a.ID {
				entry.homeAmbiguous = true
			}
		}
		if entry.anyMatch == nil {
			entry.anyMatch = a
		} else if entry.anyMatch.ID != a.ID {
			entry.anyAmbiguous = true
		}
	}

	for i := range agents {
		a := &agents[i]
		if a.ID == "" {
			continue
		}
		if a.Slug != "" {
			indexAgentKey(a.Slug, a)
		} else if a.Name != "" {
			indexAgentKey(a.Name, a)
		}
	}

	humanIndex := make(map[string]humanHandleEntry, len(users)*4)
	for s := range agentSlugs {
		humanIndex[s] = humanHandleEntry{ambiguous: true}
	}
	for i := range users {
		u := &users[i]
		if u.ID == "" {
			continue
		}
		seen := make(map[string]bool, 4)
		for _, h := range userMentionHandles(*u) {
			if seen[h] {
				continue
			}
			seen[h] = true
			prev, exists := humanIndex[h]
			if !exists {
				humanIndex[h] = humanHandleEntry{user: u}
			} else if prev.ambiguous || prev.user == nil || prev.user.ID != u.ID {
				humanIndex[h] = humanHandleEntry{ambiguous: true}
			}
		}
	}

	return &handleIndex{agents: agentIndex, humans: humanIndex}
}

// resolveOne resolves a single handle against the prebuilt index.
// Returns (principal, matched, isSelf).
func (idx *handleIndex) resolveOne(rawHandle, reviewerKind, reviewerRef string) (Principal, bool, bool) {
	lower := strings.ToLower(strings.TrimSpace(rawHandle))
	if lower == "" {
		return Principal{}, false, false
	}

	// 1. Try agent match first (preferring homeScope).
	if ae, ok := idx.agents[lower]; ok {
		var matched *AgentCandidate
		switch {
		case ae.homeMatch != nil && !ae.homeAmbiguous:
			matched = ae.homeMatch
		case ae.homeMatch == nil && ae.anyMatch != nil && !ae.anyAmbiguous:
			matched = ae.anyMatch
		default:
			return Principal{}, false, false
		}
		if reviewerKind == artifacts.PrincipalKindAgent && reviewerRef == matched.ID {
			return Principal{}, false, true
		}
		dn := matched.Name
		if dn == "" {
			dn = matched.Slug
		}
		return Principal{
			Kind:        artifacts.PrincipalKindAgent,
			Ref:         matched.ID,
			DisplayName: dn,
			Handle:      rawHandle,
			ProjectID:   matched.ProjectID,
		}, true, false
	}

	// 2. Try unique human match.
	if he, ok := idx.humans[lower]; ok && !he.ambiguous && he.user != nil {
		u := he.user
		if reviewerKind == artifacts.PrincipalKindUser && reviewerRef == u.ID {
			return Principal{}, false, true
		}
		dn := u.DisplayName
		if dn == "" {
			dn = u.Email
		}
		return Principal{
			Kind:        artifacts.PrincipalKindUser,
			Ref:         u.ID,
			DisplayName: dn,
			Handle:      rawHandle,
			Status:      u.Status,
		}, true, false
	}

	return Principal{}, false, false
}

// ResolveHandles resolves raw mention handles against caller-readable users
// and agents, returning deduplicated principals in first-seen order and any
// unresolved/ambiguous handles.
//
// Resolution rules:
//   - Agents take precedence over users on handle collision.
//   - For agents, a unique match in homeScope wins over cross-project agents
//     sharing the same slug.
//   - For users, exact email, email local part, display name, and hyphenated
//     display slug are indexed; ambiguous handles (matching >1 user or colliding
//     with an agent slug) are left unresolved.
//   - Self-mentions (matching reviewerKind/reviewerRef) are excluded.
func ResolveHandles(
	handles []string,
	users []UserCandidate,
	agents []AgentCandidate,
	homeScope string,
	reviewerKind, reviewerRef string,
) (resolved []Principal, unresolved []string) {
	if len(handles) == 0 {
		return nil, nil
	}

	idx := buildHandleIndex(users, agents, homeScope)
	seenPrincipal := make(map[string]bool)
	for _, rawHandle := range handles {
		if strings.TrimSpace(rawHandle) == "" {
			continue
		}
		p, ok, isSelf := idx.resolveOne(rawHandle, reviewerKind, reviewerRef)
		if isSelf {
			continue
		}
		if !ok {
			unresolved = append(unresolved, rawHandle)
			continue
		}
		pkey := p.Kind + ":" + p.Ref
		if seenPrincipal[pkey] {
			continue
		}
		seenPrincipal[pkey] = true
		resolved = append(resolved, p)
	}
	return resolved, unresolved
}

// ResolveCommentTargets resolves mentions across comments into deduplicated
// MentionTargets (merging comments when multiple handles resolve to the same
// principal), excluding self and any principals in skipSet, capped at
// messages.MaxMentionRecipients.
func ResolveCommentTargets(
	comments []CommentExcerpt,
	opts messages.MentionOptions,
	users []UserCandidate,
	agents []AgentCandidate,
	homeScope string,
	reviewerKind, reviewerRef string,
	skipPrincipals []Principal,
) (targets []MentionTarget, truncated bool) {
	handles, byHandle := ExtractCommentMentions(comments, opts)
	if len(handles) == 0 {
		return nil, false
	}

	skip := make(map[string]bool, len(skipPrincipals))
	for _, sp := range skipPrincipals {
		if sp.Kind != "" && sp.Ref != "" {
			skip[sp.Kind+":"+sp.Ref] = true
		}
	}

	idx := buildHandleIndex(users, agents, homeScope)
	targetIdx := make(map[string]int)
	for _, h := range handles {
		p, ok, _ := idx.resolveOne(h, reviewerKind, reviewerRef)
		if !ok {
			continue
		}
		pkey := p.Kind + ":" + p.Ref
		if skip[pkey] {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(h))
		hComments := byHandle[lower]

		if pos, exists := targetIdx[pkey]; exists {
			targets[pos].Comments = mergeCommentExcerpts(targets[pos].Comments, hComments)
			continue
		}
		if len(targets) >= messages.MaxMentionRecipients {
			truncated = true
			continue
		}
		targetIdx[pkey] = len(targets)
		targets = append(targets, MentionTarget{
			Principal: p,
			Comments:  append([]CommentExcerpt(nil), hComments...),
		})
	}
	return targets, truncated
}

type excerptKey struct {
	path  string
	text  string
	index int
}

func mergeCommentExcerpts(existing, added []CommentExcerpt) []CommentExcerpt {
	seen := make(map[excerptKey]bool, len(existing))
	for _, c := range existing {
		seen[excerptKey{path: c.Path, text: c.Text, index: c.Index}] = true
	}
	for _, c := range added {
		k := excerptKey{path: c.Path, text: c.Text, index: c.Index}
		if !seen[k] {
			seen[k] = true
			existing = append(existing, c)
		}
	}
	return existing
}
