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

package schemas

import "github.com/GoogleCloudPlatform/scion/pkg/filterquery"

// TriggerEvents is the filter query schema for the project Triggers Events tab.
// Server-class keys map onto existing GET /trigger-events query params
// (status, source/sourceId, since) when expressed as a single positive term;
// multi-value OR, negation, client-class keys, and free text filter the loaded page.
var TriggerEvents = filterquery.Schema{
	View:     "trigger_events",
	TextHelp: "Matches event type, subject, source, or ID",
	Keys: []filterquery.Key{
		{
			Name:        "status",
			Help:        "Event processing status",
			Kind:        filterquery.KindEnum,
			Exec:        filterquery.ExecServer,
			Enum:        []string{"pending", "processed", "failed"},
			MultiValued: false,
		},
		{
			Name:        "type",
			Help:        "Event type (loaded page)",
			Kind:        filterquery.KindString,
			Exec:        filterquery.ExecClient,
			MultiValued: false,
		},
		{
			Name:        "source",
			Help:        "Source kind (queries ?source=) or webhook endpoint name/ID (queries ?sourceId=)",
			Kind:        filterquery.KindString,
			Exec:        filterquery.ExecServer,
			MultiValued: false,
		},
		{
			Name:        "subject",
			Help:        "Event subject (loaded page)",
			Kind:        filterquery.KindString,
			Exec:        filterquery.ExecClient,
			MultiValued: false,
		},
		{
			Name:        "since",
			Help:        "Received within time window",
			Kind:        filterquery.KindEnum,
			Exec:        filterquery.ExecServer,
			Enum:        []string{"1h", "24h", "7d"},
			MultiValued: false,
		},
		{
			Name:        "is",
			Help:        "Match state (is:matched or -is:matched, loaded page)",
			Kind:        filterquery.KindFlagSet,
			Exec:        filterquery.ExecClient,
			Enum:        []string{"matched"},
			MultiValued: false,
		},
	},
}

// TriggerFires is the filter query schema for the project Triggers History tab.
// Server-class keys map onto existing GET /trigger-fires query params
// (status, triggerId, eventId, since) when expressed as a single positive term
// that resolves cleanly; unresolvable refs, multi-value OR, negation,
// client-class keys, and free text filter the loaded page.
var TriggerFires = filterquery.Schema{
	View:     "trigger_fires",
	TextHelp: "Matches rule name, event ID, status, outcome, dialect, error, or result",
	Keys: []filterquery.Key{
		{
			Name: "status",
			Help: "Trigger fire status",
			Kind: filterquery.KindEnum,
			Exec: filterquery.ExecServer,
			Enum: []string{
				"fired",
				"waiting",
				"coalescing",
				"deferred",
				"firing",
				"failed",
				"refused",
				"skipped",
				"expired",
			},
			MultiValued: false,
		},
		{
			Name:        "rule",
			Help:        "Trigger rule name or ID",
			Kind:        filterquery.KindRef,
			Exec:        filterquery.ExecServer,
			MultiValued: false,
		},
		{
			Name:        "event",
			Help:        "Trigger event ID",
			Kind:        filterquery.KindRef,
			Exec:        filterquery.ExecServer,
			MultiValued: false,
		},
		{
			Name:        "source",
			Help:        "Event source kind or ID (loaded page)",
			Kind:        filterquery.KindString,
			Exec:        filterquery.ExecClient,
			MultiValued: false,
		},
		{
			Name:        "since",
			Help:        "Started within time window",
			Kind:        filterquery.KindEnum,
			Exec:        filterquery.ExecServer,
			Enum:        []string{"1h", "24h", "7d"},
			MultiValued: false,
		},
		{
			Name:        "dialect",
			Help:        "Decided match dialect (loaded page)",
			Kind:        filterquery.KindEnum,
			Exec:        filterquery.ExecClient,
			Enum:        []string{"cel", "system_one"},
			MultiValued: false,
		},
	},
}
