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

// Aliases for symbols moved to
// github.com/GoogleCloudPlatform/scion/pkg/hub/webchat
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"context"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	AttachmentMeta               = webchat.AttachmentMeta
	ChatDMLifecycleEvent         = webchat.ChatDMLifecycleEvent
	ChatMessageDeletedEvent      = webchat.ChatMessageDeletedEvent
	ChatMessageEditedEvent       = webchat.ChatMessageEditedEvent
	ChatMessageReactionsEvent    = webchat.ChatMessageReactionsEvent
	ChatReactionEventActor       = webchat.ChatReactionEventActor
	ChatReadStateEvent           = webchat.ChatReadStateEvent
	ChatSearchFilter             = webchat.ChatSearchFilter
	ChatSearchResult             = webchat.ChatSearchResult
	DMPromotedEvent              = webchat.DMPromotedEvent
	DeleteTopicOptions           = webchat.DeleteTopicOptions
	MessagePosition              = webchat.MessagePosition
	MessageStarStore             = webchat.MessageStarStore
	PromoteKeys                  = webchat.PromoteKeys
	ScheduledChatMessage         = webchat.ScheduledChatMessage
	ScheduledMessageStore        = webchat.ScheduledMessageStore
	StarCandidatePage            = webchat.StarCandidatePage
	StarCleanupPosition          = webchat.StarCleanupPosition
	StarCleanupResult            = webchat.StarCleanupResult
	StarFilter                   = webchat.StarFilter
	StarHistoryPage              = webchat.StarHistoryPage
	StarHistoryQuery             = webchat.StarHistoryQuery
	StarPosition                 = webchat.StarPosition
	StarRecord                   = webchat.StarRecord
	StarSelector                 = webchat.StarSelector
	StarTarget                   = webchat.StarTarget
	StarredConversationCandidate = webchat.StarredConversationCandidate
	StarredConversationFilter    = webchat.StarredConversationFilter
	StarredConversationPage      = webchat.StarredConversationPage
	StarredConversationPosition  = webchat.StarredConversationPosition
	StarredMessageRef            = webchat.StarredMessageRef
	ThreadPrefs                  = webchat.ThreadPrefs
	TopicEvent                   = webchat.TopicEvent
	TopicUpdate                  = webchat.TopicUpdate
	WebChatDM                    = webchat.WebChatDM
	WebChatMessageExt            = webchat.WebChatMessageExt
	WebChatReadState             = webchat.WebChatReadState
	WebChatStore                 = webchat.WebChatStore
	WebChatStoreOption           = webchat.WebChatStoreOption
	WebChatThread                = webchat.WebChatThread
	WebChatTopic                 = webchat.WebChatTopic
	WebChatUserPrefs             = webchat.WebChatUserPrefs
	messageStarReconcileLimits   = webchat.MessageStarReconcileLimits
	messageStarSweep             = webchat.MessageStarSweep
	pgWebChatStore               = webchat.PgWebChatStore
)

const (
	DefaultChatSearchTimeout         = webchat.DefaultChatSearchTimeout
	DefaultMigrationBatchSize        = webchat.DefaultMigrationBatchSize
	ScheduledFailureConversationGone = webchat.ScheduledFailureConversationGone
	ScheduledFailureDeliveryError    = webchat.ScheduledFailureDeliveryError
	ScheduledFailureInterrupted      = webchat.ScheduledFailureInterrupted
	ScheduledFailureMissed           = webchat.ScheduledFailureMissed
	ScheduledFailureNoAccess         = webchat.ScheduledFailureNoAccess
	ScheduledFailureRecipientGone    = webchat.ScheduledFailureRecipientGone
	ScheduledFailureSenderInactive   = webchat.ScheduledFailureSenderInactive
	ScheduledFailureWakeFailed       = webchat.ScheduledFailureWakeFailed
	ScheduledFailureWakeRefused      = webchat.ScheduledFailureWakeRefused
	ScheduledMessageCancelled        = webchat.ScheduledMessageCancelled
	ScheduledMessageFailed           = webchat.ScheduledMessageFailed
	ScheduledMessagePending          = webchat.ScheduledMessagePending
	ScheduledMessageSending          = webchat.ScheduledMessageSending
	ScheduledMessageSent             = webchat.ScheduledMessageSent
	StarredConversationsByActivity   = webchat.StarredConversationsByActivity
	StarredConversationsByName       = webchat.StarredConversationsByName
	starLabelAgent                   = webchat.StarLabelAgent
	starLabelDM                      = webchat.StarLabelDM
	starLabelDeletedAgent            = webchat.StarLabelDeletedAgent
	starLabelSomeone                 = webchat.StarLabelSomeone
	starLabelUser                    = webchat.StarLabelUser
	starTimePrecision                = webchat.StarTimePrecision
)

var (
	ErrConversationNotLinked = webchat.ErrConversationNotLinked
	ErrLastThread            = webchat.ErrLastThread
	ErrLifecycleSkipped      = webchat.ErrLifecycleSkipped
	NewWebChannelBus         = webchat.NewWebChannelBus
	NewWebChatStore          = webchat.NewWebChatStore
	WithSearchDB             = webchat.WithSearchDB
)

func messageStarStoreFrom(p0 webchat.WebChatStore) webchat.MessageStarStore {
	return webchat.MessageStarStoreFrom(p0)
}

func messageReactionStoreFrom(p0 webchat.WebChatStore) webchat.MessageReactionStore {
	return webchat.MessageReactionStoreFrom(p0)
}

func parseStarActivityKey(p0 string) (time.Time, error) {
	return webchat.ParseStarActivityKey(p0)
}

func reconcileMessageStars(p0 context.Context, p1 webchat.MessageStarStore, p2 webchat.MessageStarReconcileLimits, p3 func(int, webchat.MessageStarSweep)) (webchat.MessageStarReconcileReport, error) {
	return webchat.ReconcileMessageStars(p0, p1, p2, p3)
}

func registerDMParticipants(p0 context.Context, p1 webchat.WebChatStore, p2 string) {
	webchat.RegisterDMParticipants(p0, p1, p2)
}

func scheduledMessageStoreFrom(p0 webchat.WebChatStore) webchat.ScheduledMessageStore {
	return webchat.ScheduledMessageStoreFrom(p0)
}

func starUserLabel(p0 *store.User) string {
	return webchat.StarUserLabel(p0)
}
