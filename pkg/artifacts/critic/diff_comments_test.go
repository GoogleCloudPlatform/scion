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

package critic

import (
	"reflect"
	"testing"
)

func TestDiffNewComments(t *testing.T) {
	tests := []struct {
		name     string
		base     string
		reviewed string
		want     []CommentEntry
	}{
		{
			name:     "publish to review extracts comment only",
			base:     "Hello @alice world.\n",
			reviewed: "Hello @alice {++@bob ++}{--@carol --}{~~@dave~>@eve~~}{==@frank==}{>>Please check @grace<<} world.\n",
			want: []CommentEntry{
				{Index: 1, Text: "Please check @grace"},
			},
		},
		{
			name:     "ignores comments inside inline code and fenced code blocks",
			base:     "Intro\n",
			reviewed: "Intro `{>>@alice in inline code<<}`\n\n```md\n{>>@bob in fence<<}\n```\n\nReal {>>@carol real<<}\n",
			want: []CommentEntry{
				{Index: 1, Text: "@carol real"},
			},
		},
		{
			name:     "review of review excludes unchanged carried-over comments",
			base:     "Line 1{>>@alice old<<}\nLine 2\n",
			reviewed: "Line 1{>>@alice old<<}\nLine 2{>>@bob new<<}\n",
			want: []CommentEntry{
				{Index: 2, Text: "@bob new"},
			},
		},
		{
			name:     "review of review detects edited comment",
			base:     "Line 1{>>@alice check<<}\nLine 2{>>@carol ok<<}\n",
			reviewed: "Line 1{>>@alice check with @bob<<}\nLine 2{>>@carol ok<<}\n",
			want: []CommentEntry{
				{Index: 1, Text: "@alice check with @bob"},
			},
		},
		{
			name:     "duplicate comment text added at second location yields one new comment",
			base:     "A{>>@alice check<<}\nB\n",
			reviewed: "A{>>@alice check<<}\nB{>>@alice check<<}\n",
			want: []CommentEntry{
				{Index: 2, Text: "@alice check"},
			},
		},
		{
			name:     "deleting an old comment yields zero new comments",
			base:     "A{>>@alice old<<}\nB{>>@bob keep<<}\n",
			reviewed: "A\nB{>>@bob keep<<}\n",
			want:     nil,
		},
		{
			name:     "whitespace normalization matches unchanged comment",
			base:     "A{>>  @alice check  <<}\n",
			reviewed: "A{>>@alice check<<}\n",
			want:     nil,
		},
		{
			name:     "inserting before and after existing comments preserves 1-based indices",
			base:     "A{>>c1<<}\nB{>>c2<<}\n",
			reviewed: "0{>>c0<<}\nA{>>c1<<}\nB{>>c2<<}\nC{>>c3<<}\n",
			want: []CommentEntry{
				{Index: 1, Text: "c0"},
				{Index: 4, Text: "c3"},
			},
		},
		{
			name:     "empty comment advances index but is omitted from diff",
			base:     "A\nB\n",
			reviewed: "A{>>   <<}\nB{>>@alice look<<}\n",
			want: []CommentEntry{
				{Index: 2, Text: "@alice look"},
			},
		},
		{
			name:     "publish with literal comment already in base is excluded",
			base:     "Doc {>>@alice pre-existing<<}\n",
			reviewed: "Doc {>>@alice pre-existing<<}\n",
			want:     nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DiffNewCommentEntries([]byte(tc.base), []byte(tc.reviewed))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("DiffNewCommentEntries() = %#v, want %#v", got, tc.want)
			}
			gotTexts := DiffNewComments([]byte(tc.base), []byte(tc.reviewed))
			var wantTexts []string
			for _, e := range tc.want {
				wantTexts = append(wantTexts, e.Text)
			}
			if !reflect.DeepEqual(gotTexts, wantTexts) {
				t.Fatalf("DiffNewComments() = %#v, want %#v", gotTexts, wantTexts)
			}
		})
	}
}
