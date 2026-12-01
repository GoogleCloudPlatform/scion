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
	"maps"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type clientTimezoneContextKey struct{}

// withClientTimezone attaches a client-supplied IANA time zone to ctx for
// downstream send helpers (handleGroupMessage, broadcastDirect,
// processMentions) without altering their signatures.
func withClientTimezone(ctx context.Context, tz string) context.Context {
	if tz == "" {
		return ctx
	}
	return context.WithValue(ctx, clientTimezoneContextKey{}, tz)
}

// clientTimezoneFromContext retrieves the client-supplied time zone attached
// by withClientTimezone, or "" if none was set.
func clientTimezoneFromContext(ctx context.Context) string {
	if tz, ok := ctx.Value(clientTimezoneContextKey{}).(string); ok {
		return tz
	}
	return ""
}

// applySenderTimezone returns md with MetadataSenderTimezone (and, when
// source is non-empty, MetadataSenderTimezoneSource) set, or both keys
// removed when tz is empty. It never mutates md.
func applySenderTimezone(md map[string]string, tz, source string) map[string]string {
	if tz == "" {
		_, hasTZ := md[messages.MetadataSenderTimezone]
		_, hasSrc := md[messages.MetadataSenderTimezoneSource]
		if !hasTZ && !hasSrc {
			return md
		}
		out := maps.Clone(md)
		delete(out, messages.MetadataSenderTimezone)
		delete(out, messages.MetadataSenderTimezoneSource)
		return out
	}
	extra := 1
	if source != "" {
		extra = 2
	}
	out := make(map[string]string, len(md)+extra)
	maps.Copy(out, md)
	out[messages.MetadataSenderTimezone] = tz
	if source != "" {
		out[messages.MetadataSenderTimezoneSource] = source
	} else {
		delete(out, messages.MetadataSenderTimezoneSource)
	}
	return out
}

// resolveSenderTimezoneForUser resolves the effective sender time zone and
// its source for an already-loaded human user record:
//  1. A pinned profile time zone always wins (source is "").
//  2. Otherwise, a valid portable IANA clientTZ is used with source "auto".
//  3. Otherwise, returns ("", "").
//
// Invalid clientTZ values (including non-portable names such as "Local",
// "localtime", "posixrules", "Factory", "right/*", and "posix/*") are ignored.
func resolveSenderTimezoneForUser(user *store.User, clientTZ string) (tz, source string) {
	if user == nil {
		return "", ""
	}
	if user.Preferences != nil && user.Preferences.Timezone != "" {
		return user.Preferences.Timezone, ""
	}
	clientTZ = strings.TrimSpace(clientTZ)
	if clientTZ != "" && validateIANATimezone(clientTZ) == nil {
		return clientTZ, messages.SenderTimezoneSourceAuto
	}
	return "", ""
}

// stampSenderTimezoneForUser applies the resolved sender time zone for an
// already-loaded human user record to md without performing a store read.
// Non-human senders or a nil user always have the sender timezone keys
// removed. It never mutates md.
func stampSenderTimezoneForUser(md map[string]string, sender string, user *store.User, clientTZ string) map[string]string {
	if !strings.HasPrefix(sender, "user:") || user == nil {
		return applySenderTimezone(md, "", "")
	}
	tz, source := resolveSenderTimezoneForUser(user, clientTZ)
	return applySenderTimezone(md, tz, source)
}

// resolveSenderTimezone resolves the sender time zone and source for a sender
// by loading the human user's profile from the store. Non-human senders,
// missing senderIDs, and unreadable users return ("", "").
func (s *Server) resolveSenderTimezone(ctx context.Context, sender, senderID, clientTZ string) (tz, source string) {
	if !strings.HasPrefix(sender, "user:") || senderID == "" {
		return "", ""
	}
	user, err := s.store.GetUser(ctx, senderID)
	if err != nil || user == nil {
		return "", ""
	}
	return resolveSenderTimezoneForUser(user, clientTZ)
}

// stampSenderTimezone returns md with messages.MetadataSenderTimezone (and
// messages.MetadataSenderTimezoneSource="auto" when auto-detected) set for a
// human user sender: a pinned profile time zone always takes precedence;
// otherwise a validated IANA clientTZ is used. Otherwise it returns md
// without those keys: no pinned zone and no valid clientTZ, the user cannot
// be read, or the sender is not a human user. md must already be stripped of
// hub-reserved keys (messaging.StripReservedMetadata). It never mutates md.
func (s *Server) stampSenderTimezone(ctx context.Context, md map[string]string, sender, senderID, clientTZ string) map[string]string {
	tz, source := s.resolveSenderTimezone(ctx, sender, senderID, clientTZ)
	return applySenderTimezone(md, tz, source)
}
