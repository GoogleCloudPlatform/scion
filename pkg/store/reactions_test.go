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

package store_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildReactionSummaries_TiesAndActorCap(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)

	// Feed rows intentionally out of order with tied timestamps across both
	// emojis and actors, plus 12 actors (> ReactionSummaryActorCap) on 👍.
	rows := []store.ReactionRow{
		// Tied emojis at t0: "🚀" (U+1F680), "🎉" (U+1F389), "👀" (U+1F440).
		// Lexical glyph order: 🎉 < 👀 < 🚀.
		{MessageID: "m1", Emoji: "🚀", ActorKind: "user", ActorID: "u-b", ActorRef: "user:b", ReactedAt: t0},
		{MessageID: "m1", Emoji: "👀", ActorKind: "user", ActorID: "u-b", ActorRef: "user:b", ReactedAt: t0},
		{MessageID: "m1", Emoji: "🎉", ActorKind: "user", ActorID: "u-b", ActorRef: "user:b", ReactedAt: t0},

		// Tied actors at t0 on "👀": user:u-b (above), user:u-a, agent:a-2, agent:a-1.
		// Tie-break order: (kind ASC, id ASC) -> agent:a-1, agent:a-2, user:u-a, user:u-b.
		{MessageID: "m1", Emoji: "👀", ActorKind: "user", ActorID: "u-a", ActorRef: "user:a", ReactedAt: t0},
		{MessageID: "m1", Emoji: "👀", ActorKind: "agent", ActorID: "a-2", ActorRef: "agent:2", ReactedAt: t0},
		{MessageID: "m1", Emoji: "👀", ActorKind: "agent", ActorID: "a-1", ActorRef: "agent:1", ReactedAt: t0},
	}

	// Add 12 actors on 👍 at t1..t1+11s; viewer is the 12th actor (beyond the 10-actor cap).
	for i := 11; i >= 0; i-- {
		rows = append(rows, store.ReactionRow{
			MessageID: "m1",
			Emoji:     "👍",
			ActorKind: "user",
			ActorID:   fmt.Sprintf("u-%02d", i),
			ActorRef:  fmt.Sprintf("user:%02d", i),
			ReactedAt: t1.Add(time.Duration(i) * time.Second),
		})
	}

	nameFn := func(g string) string {
		switch g {
		case "🎉":
			return "tada"
		case "👀":
			return "eyes"
		case "🚀":
			return "rocket"
		case "👍":
			return "+1"
		default:
			return ""
		}
	}

	revs := map[string]int64{
		"m1":    7,
		"m-nil": 3, // all reactions removed: must still appear with empty non-nil Items
	}

	got := store.BuildReactionSummaries(rows, revs, store.ReactionSummaryActorCap, "user", "u-11", nameFn)
	require.Contains(t, got, "m1")
	require.Contains(t, got, "m-nil")

	// Empty-rev message has non-nil empty Items slice.
	assert.Equal(t, int64(3), got["m-nil"].Rev)
	assert.NotNil(t, got["m-nil"].Items)
	assert.Empty(t, got["m-nil"].Items)

	m1 := got["m1"]
	assert.Equal(t, int64(7), m1.Rev)
	require.Len(t, m1.Items, 4)

	// Emoji order: t0 tied emojis sorted by glyph ascending, then 👍 at t1.
	assert.Equal(t, []string{"🎉", "👀", "🚀", "👍"}, []string{
		m1.Items[0].Emoji,
		m1.Items[1].Emoji,
		m1.Items[2].Emoji,
		m1.Items[3].Emoji,
	})
	assert.Equal(t, []string{"tada", "eyes", "rocket", "+1"}, []string{
		m1.Items[0].Name,
		m1.Items[1].Name,
		m1.Items[2].Name,
		m1.Items[3].Name,
	})

	// Tied actors on 👀: sorted by (Kind ASC, ID ASC).
	eyesActors := m1.Items[1].Actors
	require.Len(t, eyesActors, 4)
	assert.Equal(t, []string{"agent:a-1", "agent:a-2", "user:u-a", "user:u-b"}, []string{
		eyesActors[0].Kind + ":" + eyesActors[0].ID,
		eyesActors[1].Kind + ":" + eyesActors[1].ID,
		eyesActors[2].Kind + ":" + eyesActors[2].ID,
		eyesActors[3].Kind + ":" + eyesActors[3].ID,
	})

	// 12 actors on 👍: Count is 12, Actors capped at ReactionSummaryActorCap (10),
	// and Mine is true even though viewer u-11 is outside the first 10.
	thumbs := m1.Items[3]
	assert.Equal(t, 12, thumbs.Count)
	assert.True(t, thumbs.Mine, "Mine must be computed across all actors before truncation")
	require.Len(t, thumbs.Actors, store.ReactionSummaryActorCap)
	assert.Equal(t, "u-00", thumbs.Actors[0].ID)
	assert.Equal(t, "u-09", thumbs.Actors[9].ID)

	// Uncapped detail view (actorCap == 0) returns all 12 actors.
	detail := store.BuildReactionSummary("m1", rows, 7, 0, "user", "u-11", nameFn)
	require.Len(t, detail.Items, 4)
	assert.Len(t, detail.Items[3].Actors, 12)
	assert.Equal(t, "u-11", detail.Items[3].Actors[11].ID)

	// WithoutMine strips Mine without mutating the original summary.
	stripped := m1.WithoutMine()
	assert.Equal(t, m1.Rev, stripped.Rev)
	require.Len(t, stripped.Items, len(m1.Items))
	for _, it := range stripped.Items {
		assert.False(t, it.Mine)
	}
	assert.True(t, m1.Items[3].Mine, "WithoutMine must not mutate original")
}

func TestReactionActorView_SourceSerializationAndPropagation(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)

	rows := []store.ReactionRow{
		{
			MessageID: "m1",
			Emoji:     "👍",
			ActorKind: "user",
			ActorID:   "u-self",
			ActorRef:  "user:alice@example.com",
			Source:    "",
			ReactedAt: t0,
		},
		{
			MessageID: "m1",
			Emoji:     "👍",
			ActorKind: "agent",
			ActorID:   "a-trig",
			ActorRef:  "agent:helper",
			Source:    "trigger:11111111-2222-3333-4444-555555555555",
			ReactedAt: t1,
		},
	}

	got := store.BuildReactionSummaries(rows, map[string]int64{"m1": 2}, store.ReactionSummaryActorCap, "", "", nil)
	require.Contains(t, got, "m1")
	require.Len(t, got["m1"].Items, 1)
	actors := got["m1"].Items[0].Actors
	require.Len(t, actors, 2)

	assert.Equal(t, "", actors[0].Source)
	assert.Equal(t, "trigger:11111111-2222-3333-4444-555555555555", actors[1].Source)

	// Self-placed actor omits "source" in JSON; trigger-placed actor includes it.
	selfJSON, err := json.Marshal(actors[0])
	require.NoError(t, err)
	assert.NotContains(t, string(selfJSON), `"source"`)

	trigJSON, err := json.Marshal(actors[1])
	require.NoError(t, err)
	assert.Contains(t, string(trigJSON), `"source":"trigger:11111111-2222-3333-4444-555555555555"`)

	// WithoutMine preserves Source on every actor.
	stripped := got["m1"].WithoutMine()
	require.Len(t, stripped.Items, 1)
	require.Len(t, stripped.Items[0].Actors, 2)
	assert.Equal(t, "", stripped.Items[0].Actors[0].Source)
	assert.Equal(t, "trigger:11111111-2222-3333-4444-555555555555", stripped.Items[0].Actors[1].Source)
}
