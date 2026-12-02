// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package entadapter

import (
	"context"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/message"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// batchLookupSize caps how many keys one batched lookup binds into a single
// IN (...) list, keeping every statement well inside the bind-parameter
// limits of SQLite and Postgres. Larger key sets are split across several
// statements. A var so tests can exercise the split with small inputs.
var batchLookupSize = 500

// chunkKeys splits keys into slices of at most size, preserving order.
func chunkKeys[T any](keys []T, size int) [][]T {
	if len(keys) == 0 {
		return nil
	}
	if size <= 0 {
		return [][]T{keys}
	}
	chunks := make([][]T, 0, (len(keys)+size-1)/size)
	for i := 0; i < len(keys); i += size {
		end := min(i+size, len(keys))
		chunks = append(chunks, keys[i:end])
	}
	return chunks
}

// GetUsersByIDs retrieves users by a list of IDs. Missing and malformed IDs
// are skipped, as GetUser reports them as not found.
func (s *UserStore) GetUsersByIDs(ctx context.Context, ids []string) (map[string]*store.User, error) {
	uids := parseUUIDList(ids)
	result := make(map[string]*store.User, len(uids))
	for _, batch := range chunkKeys(uids, batchLookupSize) {
		users, err := s.client.User.Query().Where(user.IDIn(batch...)).All(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		for _, u := range users {
			su := entUserToStore(u)
			result[su.ID] = su
		}
	}
	return result, nil
}

// GetAgentsByIDsIncludingDeleted retrieves agents by a list of IDs, including
// soft-deleted agents, matching what GetAgent returns for each ID.
func (s *AgentStore) GetAgentsByIDsIncludingDeleted(ctx context.Context, ids []string) (map[string]*store.Agent, error) {
	uids := parseUUIDList(ids)
	result := make(map[string]*store.Agent, len(uids))
	for _, batch := range chunkKeys(uids, batchLookupSize) {
		agents, err := s.client.Agent.Query().Where(agent.IDIn(batch...)).All(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		for _, a := range agents {
			sa := entAgentToStore(a)
			result[sa.ID] = sa
		}
	}
	return result, nil
}

// GetConversationsByExternalRefs looks up active conversations on one surface
// by external ref. An empty surface means "native", as in
// GetConversationByExternalRef.
func (s *ConversationStore) GetConversationsByExternalRefs(ctx context.Context, surface string, externalRefs []string) (map[string]*store.Conversation, error) {
	if surface == "" {
		surface = "native"
	}
	refs := make([]string, 0, len(externalRefs))
	for _, ref := range externalRefs {
		if ref != "" {
			refs = append(refs, ref)
		}
	}
	result := make(map[string]*store.Conversation, len(refs))
	for _, batch := range chunkKeys(refs, batchLookupSize) {
		convs, err := s.client.Conversation.Query().
			Where(
				conversation.SurfaceEQ(conversation.Surface(surface)),
				conversation.ExternalRefIn(batch...),
				conversation.DeletedAtIsNil(),
			).
			All(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range convs {
			sc := entConversationToStore(c)
			result[sc.ExternalRef] = sc
		}
	}
	return result, nil
}

// maxLatestMessagesValuesBatch caps the number of VALUES rows in one
// latestMessagesPerGroup statement so SQLite stays well below its default
// SQLITE_MAX_COMPOUND_SELECT limit (500).
const maxLatestMessagesValuesBatch = 200

// LatestMessagesByConversationIDs returns the newest matching message per
// conversation.
func (s *MessageStore) LatestMessagesByConversationIDs(ctx context.Context, conversationIDs []string, opts store.LatestMessageOptions) (map[string]*store.Message, error) {
	keys := make([]uuid.UUID, 0, len(conversationIDs))
	for _, id := range conversationIDs {
		cid, err := parseUUID(id)
		if err != nil {
			return nil, fmt.Errorf("invalid conversation_id filter: %w", err)
		}
		keys = append(keys, cid)
	}
	batchSize := batchLookupSize
	if batchSize <= 0 || batchSize > maxLatestMessagesValuesBatch {
		batchSize = maxLatestMessagesValuesBatch
	}
	result := make(map[string]*store.Message, len(keys))
	for _, batch := range chunkKeys(keys, batchSize) {
		msgs, err := s.latestMessagesPerGroup(ctx, message.FieldConversationID, batch, opts)
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			result[m.ConversationID] = m
		}
	}
	return result, nil
}

// latestMessagesPerGroup selects, in one statement, the newest matching message
// per key in keys (groupCol). "Newer" is the ListMessages order: a later
// created, or an equal created and a greater id.
//
// Each group key is resolved by a correlated scalar subquery with
// ORDER BY created DESC, id DESC LIMIT 1 over a VALUES list of the keys, and
// the outer query fetches the winning message rows by primary key. When
// opts.ExcludeTypes includes messages.TypeMention ("mention"), that predicate
// is inlined as a literal so SQLite and Postgres (including generic plans)
// match the partial covering index message_non_mention_conv_channel_created_id
// (conversation_id, channel, created, id, type) WHERE type <> 'mention'; any
// additional excluded types (e.g. messages.TypeReaction, or reaction notices)
// are filtered against the indexed type column in the same subquery, keeping
// each group a backward index-only seek instead of scanning the conversation's
// messages (ptone/scion#10548).
func (s *MessageStore) latestMessagesPerGroup(
	ctx context.Context, groupCol string, keys []uuid.UUID, opts store.LatestMessageOptions,
) ([]*store.Message, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	entities, err := s.client.Message.Query().Where(func(sel *entsql.Selector) {
		d := entsql.Dialect(sel.Dialect())
		keyTbl := entsql.Table("k")
		innerTbl := d.Table(message.Table).As("latest_message")
		inner := d.Select(innerTbl.C(message.FieldID)).From(innerTbl).
			Where(entsql.ColumnsEQ(innerTbl.C(groupCol), keyTbl.C("column1")))
		if opts.Channel != "" {
			inner.Where(entsql.EQ(innerTbl.C(message.FieldChannel), opts.Channel))
		}
		var excludeMention bool
		var otherExcluded []any
		for _, t := range opts.ExcludeTypes {
			if t == "" {
				continue
			}
			if t == messages.TypeMention {
				excludeMention = true
				continue
			}
			otherExcluded = append(otherExcluded, t)
		}
		if excludeMention {
			inner.Where(entsql.P(func(b *entsql.Builder) {
				b.Ident(innerTbl.C(message.FieldType)).WriteString(" <> '" + messages.TypeMention + "'")
			}))
		}
		if len(otherExcluded) == 1 {
			inner.Where(entsql.NEQ(innerTbl.C(message.FieldType), otherExcluded[0]))
		} else if len(otherExcluded) > 1 {
			inner.Where(entsql.NotIn(innerTbl.C(message.FieldType), otherExcluded...))
		}
		inner.OrderBy(
			entsql.Desc(innerTbl.C(message.FieldCreated)),
			entsql.Desc(innerTbl.C(message.FieldID)),
		).Limit(1)

		sel.Where(entsql.P(func(b *entsql.Builder) {
			b.Ident(sel.C(message.FieldID)).WriteString(" IN (SELECT (")
			b.Join(inner)
			b.WriteString(") FROM (VALUES ")
			for i, k := range keys {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteByte('(')
				b.Arg(k)
				if sel.Dialect() == dialect.Postgres {
					b.WriteString("::uuid")
				}
				b.WriteByte(')')
			}
			b.WriteString(") AS ")
			b.Ident("k")
			b.WriteByte(')')
		}))
	}).All(ctx)
	if err != nil {
		return nil, err
	}
	msgs := make([]*store.Message, 0, len(entities))
	for _, e := range entities {
		msgs = append(msgs, entMessageToStore(e))
	}
	return msgs, nil
}
