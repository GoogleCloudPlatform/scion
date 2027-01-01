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

package sourceref

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestPermalinks(t *testing.T) {
	t.Run("thread permalink", func(t *testing.T) {
		got := ThreadPermalink("proj-1", "topic-2", "msg-3")
		want := "/chat/space/proj-1/thread/topic-2#msg-msg-3"
		if got != want {
			t.Fatalf("ThreadPermalink = %q, want %q", got, want)
		}
	})

	t.Run("dm permalink encodes colons", func(t *testing.T) {
		got := DMPermalink("dm:agent:a1:user:u1", "msg-9")
		want := "/chat/dm/dm%3Aagent%3Aa1%3Auser%3Au1#msg-msg-9"
		if got != want {
			t.Fatalf("DMPermalink = %q, want %q", got, want)
		}
	})
}

func TestBuildExcerpt(t *testing.T) {
	if got := BuildExcerpt("   \n\t  "); got != "Attachment" {
		t.Fatalf("empty BuildExcerpt = %q, want Attachment", got)
	}
	if got := BuildExcerpt("  hello \n  world\t! "); got != "hello world !" {
		t.Fatalf("collapsed BuildExcerpt = %q, want %q", got, "hello world !")
	}
	long := strings.Repeat("é", MaxExcerptRunes+25)
	got := BuildExcerpt(long)
	if utf8.RuneCountInString(got) != MaxExcerptRunes {
		t.Fatalf("truncated rune count = %d, want %d", utf8.RuneCountInString(got), MaxExcerptRunes)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated excerpt %q missing ellipsis", got)
	}
}

func TestViewToSnake(t *testing.T) {
	var nilView *View
	if nilView.ToSnake() != nil {
		t.Fatal("nil View.ToSnake() must return nil")
	}
	ts := time.Date(2026, 12, 31, 18, 45, 0, 0, time.UTC)
	v := &View{
		ConversationID:   "conv-1",
		MessageID:        "msg-1",
		ConversationKind: KindThread,
		ConversationKey:  "topic-1",
		ProjectID:        "proj-1",
		ProjectSlug:      "scion",
		ConversationName: "release-triage",
		SenderName:       "Alice",
		CreatedAt:        ts,
		Permalink:        ThreadPermalink("proj-1", "topic-1", "msg-1"),
		Excerpt:          "Need approval",
	}
	s := v.ToSnake()
	if s.ConversationID != v.ConversationID ||
		s.MessageID != v.MessageID ||
		s.ConversationKind != v.ConversationKind ||
		s.ConversationKey != v.ConversationKey ||
		s.ProjectID != v.ProjectID ||
		s.ProjectSlug != v.ProjectSlug ||
		s.ConversationName != v.ConversationName ||
		s.SenderName != v.SenderName ||
		s.CreatedAt != "2026-12-31T18:45:00Z" ||
		s.Permalink != v.Permalink ||
		s.Excerpt != v.Excerpt {
		t.Fatalf("ToSnake mismatch: %+v", s)
	}
}
