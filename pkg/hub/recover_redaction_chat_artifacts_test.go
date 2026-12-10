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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type chatArtifactsRecoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *chatArtifactsRecoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *chatArtifactsRecoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *chatArtifactsRecoverLogCapture) Records(t *testing.T) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(c.String())
	if raw == "" {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "invalid JSON log line: %s", line)
		out = append(out, rec)
	}
	return out
}

func newChatArtifactsRecoverLogger() (*slog.Logger, *chatArtifactsRecoverLogCapture) {
	cap := &chatArtifactsRecoverLogCapture{}
	logger := slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, cap
}

func captureChatArtifactsDefaultLogs(t *testing.T) *chatArtifactsRecoverLogCapture {
	t.Helper()
	logger, cap := newChatArtifactsRecoverLogger()
	prev := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func findChatArtifactsRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type chatArtifactsPanicSecretPayload struct {
	Token string
}

type chatArtifactsPanicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func chatArtifactsPanicSentinelCases(secret string) []chatArtifactsPanicSentinelCase {
	return []chatArtifactsPanicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: chatArtifactsPanicSecretPayload{Token: secret}, wantPanicType: "hub.chatArtifactsPanicSecretPayload"},
	}
}

func assertChatArtifactsPanicRedacted(t *testing.T, logs *chatArtifactsRecoverLogCapture, secret, wantMsg, wantPanicType string) map[string]any {
	t.Helper()
	allLogs := logs.String()
	assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
	assert.NotContains(t, allLogs, "goroutine ", "captured logs must never contain raw debug.Stack() output")

	records := logs.Records(t)
	for i, rec := range records {
		_, hasPanic := rec["panic"]
		assert.False(t, hasPanic, "log record %d must not carry raw panic attribute", i)
		_, hasStack := rec["stack"]
		assert.False(t, hasStack, "log record %d must not carry stack attribute", i)
	}

	panicRec := findChatArtifactsRecoverLogRecord(records, wantMsg)
	require.NotNil(t, panicRec, "expected panic log record %q; got:\n%s", wantMsg, allLogs)
	assert.Equal(t, wantPanicType, panicRec["panic_type"])
	return panicRec
}

type chatArtifactsPanicWebChatStore struct {
	WebChatStore
	onGetTopic func(ctx context.Context, topicID string) (*WebChatTopic, error)
}

func (s *chatArtifactsPanicWebChatStore) GetTopic(ctx context.Context, topicID string) (*WebChatTopic, error) {
	if s.onGetTopic != nil {
		return s.onGetTopic(ctx, topicID)
	}
	return nil, store.ErrNotFound
}

type chatArtifactsStubScheduledMessageStore struct {
	ScheduledMessageStore
	mu           sync.Mutex
	failedID     string
	failedReason string
}

func (s *chatArtifactsStubScheduledMessageStore) MarkScheduledMessageFailed(_ context.Context, id, reason string, _, _ time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failedID = id
	s.failedReason = reason
	return true, nil
}

type chatArtifactsPanicDispatcher struct {
	AgentDispatcher
	val any
}

func (d *chatArtifactsPanicDispatcher) DispatchAgentMessage(context.Context, *store.Agent, string, bool, *messages.StructuredMessage) error {
	panic(d.val)
}

func enableDecisionsExperimentForTest(t *testing.T, srv *Server) {
	t.Helper()
	exp, ok := experiments.Default().Lookup(experiments.Decisions)
	require.True(t, ok)
	exp.Default = true
	reg, err := experiments.NewRegistry([]experiments.Experiment{exp}, nil)
	require.NoError(t, err)
	srv.setExperimentRegistry(reg)
}

func allowAllAuthzHookStore(st *hubstorefakes.HookStore, userID string) {
	role := &store.RoleDefinition{
		ID:          "role-super-admin",
		Name:        store.SystemRoleSuperAdmin,
		ScopeType:   store.RoleScopeSystem,
		Permissions: allPermissionIDs(),
		System:      true,
	}
	if st.OnGetUser == nil {
		st.OnGetUser = func(_ context.Context, id string) (*store.User, error) {
			return &store.User{
				ID:          id,
				Email:       "admin@example.com",
				DisplayName: "Admin",
				Role:        "admin",
				Status:      store.UserStatusActive,
			}, nil
		}
	}
	st.OnGetEffectiveGroups = func(context.Context, string) ([]string, error) {
		return nil, nil
	}
	st.OnListRoleBindingsForPrincipals = func(context.Context, []store.PrincipalRef, []string, []string) ([]*store.RoleBinding, error) {
		return []*store.RoleBinding{
			{
				ID:               "rb-super-admin",
				RoleDefinitionID: role.ID,
				PrincipalType:    "user",
				PrincipalID:      userID,
				ScopeType:        "system",
			},
		}, nil
	}
	st.OnGetRoleDefinition = func(context.Context, string) (*store.RoleDefinition, error) {
		return role, nil
	}
	st.OnGetRoleDefinitionsByIDs = func(context.Context, []string) (map[string]*store.RoleDefinition, error) {
		return map[string]*store.RoleDefinition{role.ID: role}, nil
	}
	st.OnListAccessConstraints = func(context.Context, int, int) ([]*store.AccessConstraint, error) {
		return nil, nil
	}
}

func TestRecoverRedaction_ArtifactReviewDeferredWake(t *testing.T) {
	const secret = "scion_SECRET_ARTIFACT_REVIEW_DEFERRED_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			var claimHeld atomic.Bool
			st := &hubstorefakes.HookStore{
				OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
					if claimHeld.Load() {
						panic(tc.val)
					}
					return &store.Agent{
						ID:              id,
						Slug:            "owner-agent",
						OwnerID:         "u-admin",
						ProjectID:       "proj-1",
						RuntimeBrokerID: "broker-1",
						Phase:           string(state.PhaseSuspended),
					}, nil
				},
				OnGetProject: func(_ context.Context, id string) (*store.Project, error) {
					return &store.Project{ID: id, Name: "p1"}, nil
				},
				OnGetRuntimeBroker: func(_ context.Context, id string) (*store.RuntimeBroker, error) {
					return &store.RuntimeBroker{ID: id, Status: store.BrokerStatusOnline}, nil
				},
				OnHasActiveAgentHold: func(context.Context, string) (bool, error) {
					return false, nil
				},
				OnHasOutstandingBrokerDispatch: func(context.Context, string, string) (bool, error) {
					return false, nil
				},
				OnGetDelegationEdgesForDelegate: func(context.Context, string, string) ([]*store.DelegationEdge, error) {
					return nil, nil
				},
				OnClaimAgentStart: func(context.Context, string, string, store.StartClaimKind, string, time.Duration) (store.StartClaim, error) {
					claimHeld.Store(true)
					return store.StartClaim{}, &store.ClaimHeldError{Kind: store.StartClaimWake}
				},
			}
			allowAllAuthzHookStore(st, "u-admin")
			srv := &Server{
				store:         st,
				authzService:  NewAuthzService(st, slog.Default()),
				messageLog:    slog.Default(),
				startClaimsOn: true,
			}
			srv.SetDispatcher(&chatArtifactsPanicDispatcher{val: tc.val})
			admin := NewAuthenticatedUser("u-admin", "admin@example.com", "Admin", "admin", "web")
			ctx := contextWithIdentity(context.Background(), admin)
			notice := artifacts.ReviewNotice{
				ArtifactID: "art-1",
				Seq:        2,
				OwnerKind:  artifacts.PrincipalKindAgent,
				OwnerRef:   "agent-1",
				Wake:       true,
			}

			info := srv.notifyArtifactReviewWithDelivery(ctx, nil, notice)
			require.NotNil(t, info)
			require.Equal(t, artifacts.ReviewDeliveryWaking, info.Status, "delivery message: %s", info.Message)

			require.Eventually(t, func() bool {
				return findChatArtifactsRecoverLogRecord(logs.Records(t), "artifacts: panic delivering review notice after deferred wake") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected deferred wake panic log record")

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"artifacts: panic delivering review notice after deferred wake", tc.wantPanicType)
			assert.Equal(t, "art-1", rec["artifact_id"])
			assert.Equal(t, float64(2), rec["seq"])
			assert.Equal(t, "agent-1", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_ArtifactReviewDirect(t *testing.T) {
	const secret = "scion_SECRET_ARTIFACT_REVIEW_DIRECT_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			var getAgentCalls atomic.Int32
			st := &hubstorefakes.HookStore{
				OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
					if getAgentCalls.Add(1) >= 2 {
						panic(tc.val)
					}
					return &store.Agent{
						ID:        id,
						Slug:      "owner-agent",
						ProjectID: "proj-1",
						Phase:     string(state.PhaseRunning),
					}, nil
				},
				OnHasActiveAgentHold: func(context.Context, string) (bool, error) {
					return false, nil
				},
			}
			srv := &Server{store: st, messageLog: slog.Default()}
			notice := artifacts.ReviewNotice{
				ArtifactID: "art-2",
				Seq:        3,
				OwnerKind:  artifacts.PrincipalKindAgent,
				OwnerRef:   "agent-2",
			}

			info := srv.notifyArtifactReviewWithDelivery(context.Background(), nil, notice)
			assert.Nil(t, info)

			require.Eventually(t, func() bool {
				return findChatArtifactsRecoverLogRecord(logs.Records(t), "artifacts: review notice panicked") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected review notice panic log record")

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"artifacts: review notice panicked", tc.wantPanicType)
			assert.Equal(t, "art-2", rec["artifact_id"])
			assert.Equal(t, float64(3), rec["seq"])
			assert.Equal(t, "agent-2", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_ArtifactReviewDismissOuter(t *testing.T) {
	const secret = "scion_SECRET_ARTIFACT_DISMISS_OUTER_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetAgent: func(context.Context, string) (*store.Agent, error) {
					panic(tc.val)
				},
			}
			srv := &Server{store: st}
			notice := artifacts.ReviewRequestDismissNotice{ArtifactID: "art-3"}

			var delivered bool
			assert.NotPanics(t, func() {
				delivered = srv.deliverReviewRequestDismissToAgent(context.Background(), notice, "agent-3", false)
			})
			assert.False(t, delivered)

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"artifacts: review request dismiss notice panicked", tc.wantPanicType)
			assert.Equal(t, "art-3", rec["artifact_id"])
			assert.Equal(t, "agent-3", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_ArtifactReviewDismissAsync(t *testing.T) {
	const secret = "scion_SECRET_ARTIFACT_DISMISS_ASYNC_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			now := time.Now().UTC()
			st := &hubstorefakes.HookStore{
				OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
					return &store.Agent{
						ID:             id,
						Slug:           "owner-agent",
						ProjectID:      "proj-1",
						Phase:          string(state.PhaseRunning),
						LastDeliveryAt: &now,
					}, nil
				},
				OnHasActiveAgentHold: func(context.Context, string) (bool, error) {
					return false, nil
				},
				OnCreateMessage: func(context.Context, *store.Message) error {
					return nil
				},
				OnHasAgentDeliveryHold: func(context.Context, string) (bool, error) {
					return false, nil
				},
				OnMarkAgentDelivery: func(_ context.Context, id string) (*store.Agent, bool, error) {
					return &store.Agent{
						ID:             id,
						Slug:           "owner-agent",
						ProjectID:      "proj-1",
						Phase:          string(state.PhaseRunning),
						LastDeliveryAt: &now,
					}, false, nil
				},
			}
			srv := &Server{store: st, messageLog: slog.Default()}
			srv.SetDispatcher(&chatArtifactsPanicDispatcher{val: tc.val})
			notice := artifacts.ReviewRequestDismissNotice{
				ArtifactID:    "art-4",
				ArtifactTitle: "Design Doc",
			}

			delivered := srv.deliverReviewRequestDismissToAgent(context.Background(), notice, "agent-4", false)
			assert.True(t, delivered)

			require.Eventually(t, func() bool {
				return findChatArtifactsRecoverLogRecord(logs.Records(t), "artifacts: review request dismiss notice panicked") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected async dismiss notice panic log record")

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"artifacts: review request dismiss notice panicked", tc.wantPanicType)
			assert.Equal(t, "art-4", rec["artifact_id"])
			assert.Equal(t, "agent-4", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_ArtifactTransferNotice(t *testing.T) {
	const secret = "scion_SECRET_ARTIFACT_TRANSFER_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetAgent: func(context.Context, string) (*store.Agent, error) {
					panic(tc.val)
				},
			}
			srv := &Server{store: st}

			var delivered bool
			assert.NotPanics(t, func() {
				delivered = srv.deliverTransferNoticeToAgent(context.Background(), "art-5", "agent-5", "transferred")
			})
			assert.False(t, delivered)

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"artifacts: transfer notice panicked", tc.wantPanicType)
			assert.Equal(t, "art-5", rec["artifact_id"])
			assert.Equal(t, "agent-5", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_ChatMemberFanOutAsync(t *testing.T) {
	const secret = "scion_SECRET_CHAT_MEMBER_FANOUT_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newChatArtifactsRecoverLogger()
			st := &hubstorefakes.HookStore{
				OnGetConversation: func(context.Context, string) (*store.Conversation, error) {
					panic(tc.val)
				},
			}
			srv := &Server{
				store:        st,
				messageLog:   logger,
				webChatStore: &chatArtifactsPanicWebChatStore{},
				authzService: NewAuthzService(nil, nil),
			}
			msg := &store.Message{
				ID:             "msg-1",
				Channel:        "web",
				ProjectID:      "proj-1",
				ConversationID: "conv-1",
			}

			srv.fanOutThreadMessageToMembersAsync(context.Background(), msg, nil, nil)

			require.Eventually(t, func() bool {
				return findChatArtifactsRecoverLogRecord(logs.Records(t), "chat member fan-out: panic") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected chat member fan-out panic log record")

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"chat member fan-out: panic", tc.wantPanicType)
			assert.Equal(t, "conv-1", rec["conversation_id"])
		})
	}
}

func TestRecoverRedaction_RecordThreadMembersThenFanOutAsync(t *testing.T) {
	const secret = "scion_SECRET_THREAD_MEMBERS_FANOUT_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newChatArtifactsRecoverLogger()
			srv := &Server{
				store:      &hubstorefakes.HookStore{},
				messageLog: logger,
				webChatStore: &chatArtifactsPanicWebChatStore{
					onGetTopic: func(context.Context, string) (*WebChatTopic, error) {
						panic(tc.val)
					},
				},
			}
			m := threadMembership{
				ThreadKey: "thread-fanout-2",
				ProjectID: "proj-1",
				UserID:    "user-1",
			}

			srv.recordThreadMembersThenFanOutAsync(context.Background(), m, nil, nil, nil)

			require.Eventually(t, func() bool {
				return findChatArtifactsRecoverLogRecord(logs.Records(t), "thread membership and fan-out: panic") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected thread membership and fan-out panic log record")

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"thread membership and fan-out: panic", tc.wantPanicType)
			assert.Equal(t, "thread-fanout-2", rec["thread"])
		})
	}
}

func TestRecoverRedaction_RecordThreadMembersThenFanOutStagedAsync(t *testing.T) {
	const secret = "scion_SECRET_THREAD_MEMBERS_STAGED_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newChatArtifactsRecoverLogger()
			srv := &Server{
				store:      &hubstorefakes.HookStore{},
				messageLog: logger,
				webChatStore: &chatArtifactsPanicWebChatStore{
					onGetTopic: func(context.Context, string) (*WebChatTopic, error) {
						panic(tc.val)
					},
				},
			}
			m := threadMembership{
				ThreadKey: "thread-fanout-3",
				ProjectID: "proj-1",
				UserID:    "user-1",
			}
			pendingMsg := &store.Message{
				ID:             "msg-staged-1",
				Channel:        "web",
				ProjectID:      "proj-1",
				ConversationID: "conv-1",
			}

			settle := srv.recordThreadMembersThenFanOutStagedAsync(context.Background(), m, pendingMsg, nil, nil)
			require.NotNil(t, settle)
			defer settle(nil)

			require.Eventually(t, func() bool {
				return findChatArtifactsRecoverLogRecord(logs.Records(t), "thread membership and staged fan-out: panic") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected staged fan-out panic log record")

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"thread membership and staged fan-out: panic", tc.wantPanicType)
			assert.Equal(t, "thread-fanout-3", rec["thread"])
		})
	}
}

func TestRecoverRedaction_ChatScheduledSendFire(t *testing.T) {
	const secret = "scion_SECRET_SCHEDULED_SEND_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			var topicCalls atomic.Int32
			st := &hubstorefakes.HookStore{
				OnGetUser: func(_ context.Context, id string) (*store.User, error) {
					return &store.User{
						ID:          id,
						Email:       "admin@example.com",
						DisplayName: "Admin",
						Role:        "admin",
						Status:      store.UserStatusActive,
					}, nil
				},
				OnGetProject: func(_ context.Context, id string) (*store.Project, error) {
					return &store.Project{ID: id, Name: "p1"}, nil
				},
			}
			allowAllAuthzHookStore(st, "user-admin")
			wcs := &chatArtifactsPanicWebChatStore{
				onGetTopic: func(_ context.Context, topicID string) (*WebChatTopic, error) {
					if topicCalls.Add(1) >= 2 {
						panic(tc.val)
					}
					return &WebChatTopic{
						ID:             topicID,
						ProjectID:      "proj-1",
						ConversationID: "conv-1",
					}, nil
				},
			}
			sms := &chatArtifactsStubScheduledMessageStore{}
			srv := &Server{
				store:        st,
				authzService: NewAuthzService(st, slog.Default()),
				webChatStore: wcs,
				messageLog:   slog.Default(),
			}
			now := time.Now().UTC()
			m := &ScheduledChatMessage{
				ID:              "sched-msg-1",
				SenderUserID:    "user-admin",
				ConversationKey: "topic-1",
				Content:         "hello",
				FireAt:          now,
				ClaimedAt:       &now,
			}

			var released bool
			assert.NotPanics(t, func() {
				released = srv.fireScheduledMessage(context.Background(), sms, m)
			})
			assert.False(t, released)
			assert.Equal(t, "sched-msg-1", sms.failedID)
			assert.Equal(t, ScheduledFailureDeliveryError, sms.failedReason)

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"scheduled send: panic during delivery", tc.wantPanicType)
			assert.Equal(t, "sched-msg-1", rec["id"])
		})
	}
}

func TestRecoverRedaction_DecisionsBellTopicWorker(t *testing.T) {
	const secret = "scion_SECRET_DECISIONS_BELL_TOPIC_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetProject: func(context.Context, string) (*store.Project, error) {
					panic(tc.val)
				},
			}
			srv := &Server{
				store:        st,
				webChatStore: &chatArtifactsPanicWebChatStore{},
			}
			enableDecisionsExperimentForTest(t, srv)

			assert.NotPanics(t, func() {
				srv.executeDecisionBellWorkItem(decisionBellWorkItem{
					isTopic: true,
					topic: decisionBellTopicKey{
						projectID: "proj-bell-1",
						chatKey:   "topic-bell-1",
					},
				})
			})

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"decisions bell: topic worker panic", tc.wantPanicType)
			assert.Equal(t, "proj-bell-1", rec["project_id"])
			assert.Equal(t, "topic-bell-1", rec["chat_key"])
		})
	}
}

func TestRecoverRedaction_DecisionsBellUserWorker(t *testing.T) {
	const secret = "scion_SECRET_DECISIONS_BELL_USER_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetUser: func(context.Context, string) (*store.User, error) {
					panic(tc.val)
				},
			}
			srv := &Server{store: st}
			enableDecisionsExperimentForTest(t, srv)

			assert.NotPanics(t, func() {
				srv.executeDecisionBellWorkItem(decisionBellWorkItem{
					userID: "user-bell-1",
				})
			})

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"decisions bell: worker panic", tc.wantPanicType)
			assert.Equal(t, "user-bell-1", rec["user_id"])
		})
	}
}

func TestRecoverRedaction_DecisionsBellInlineReconcile(t *testing.T) {
	const secret = "scion_SECRET_DECISIONS_BELL_INLINE_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureChatArtifactsDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetNotification: func(context.Context, string) (*store.Notification, error) {
					panic(tc.val)
				},
			}
			srv := &Server{store: st}

			assert.NotPanics(t, func() {
				srv.reconcileDecisionBellInline("user-bell-2", 2, 1, 0)
			})

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"decisions bell: inline reconcile panic", tc.wantPanicType)
			assert.Equal(t, "user-bell-2", rec["user_id"])
		})
	}
}

func TestRecoverRedaction_RecordThreadMembersAsync(t *testing.T) {
	const secret = "scion_SECRET_RECORD_THREAD_MEMBERS_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newChatArtifactsRecoverLogger()
			srv := &Server{
				store:      &hubstorefakes.HookStore{},
				messageLog: logger,
				webChatStore: &chatArtifactsPanicWebChatStore{
					onGetTopic: func(context.Context, string) (*WebChatTopic, error) {
						panic(tc.val)
					},
				},
			}
			m := threadMembership{
				ThreadKey: "thread-members-1",
				ProjectID: "proj-1",
				UserID:    "user-1",
			}

			srv.recordThreadMembersAsync(context.Background(), m)

			require.Eventually(t, func() bool {
				return findChatArtifactsRecoverLogRecord(logs.Records(t), "thread membership: panic recording members") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected recordThreadMembersAsync panic log record")

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"thread membership: panic recording members", tc.wantPanicType)
			assert.Equal(t, "thread-members-1", rec["thread"])
		})
	}
}

func TestRecoverRedaction_WebPrefetchHubGET(t *testing.T) {
	const secret = "scion_SECRET_WEB_PREFETCH_9876543210"

	for _, tc := range chatArtifactsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newChatArtifactsRecoverLogger()
			ws := &WebServer{
				log: logger,
				hubHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					panic(tc.val)
				}),
			}

			var (
				body []byte
				ok   bool
			)
			assert.NotPanics(t, func() {
				body, ok = ws.prefetchHubGET(context.Background(), "/api/v1/projects", "tok-secret")
			})
			assert.False(t, ok)
			assert.Nil(t, body)

			rec := assertChatArtifactsPanicRedacted(t, logs, secret,
				"SPA shell page data prefetch panicked; rendering the shell without it", tc.wantPanicType)
			assert.Equal(t, "/api/v1/projects", rec["path"])
		})
	}
}
