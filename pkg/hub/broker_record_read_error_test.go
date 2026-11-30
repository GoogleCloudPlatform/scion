// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type finalizeBrokerReadFaultStore struct {
	store.Store
	fault       *storeFaultSwitch
	err         error
	failOnCallN int32 // 0 = fail every call while armed; >0 = fail only on call N (1-based)
	calls       atomic.Int32
}

func (s *finalizeBrokerReadFaultStore) GetRuntimeBroker(ctx context.Context, id string) (*store.RuntimeBroker, error) {
	if s.fault != nil && s.fault.Active() {
		n := s.calls.Add(1)
		if s.failOnCallN == 0 || n == s.failOnCallN {
			return nil, s.err
		}
	}
	return s.Store.GetRuntimeBroker(ctx, id)
}

func TestFinalizeEnv_BrokerRecordReadFailureReturns503(t *testing.T) {
	const rawBackendLeak = "postgres read timeout on 10.0.0.9:5432"
	cases := []struct {
		name        string
		faultErr    error
		failOnCallN int32
		leakNeedle  string
	}{
		{
			name:        "first broker read fails at placement backstop",
			faultErr:    errors.New(rawBackendLeak),
			failOnCallN: 0,
			leakNeedle:  "10.0.0.9",
		},
		{
			name:        "second broker read fails at getProvisioningBrokerEndpoint in finalizeEnv",
			faultErr:    errors.New(rawBackendLeak),
			failOnCallN: 2,
			leakNeedle:  "10.0.0.9",
		},
		{
			name:        "unpinned agent missing broker record reaches getProvisioningBrokerEndpoint",
			faultErr:    store.ErrNotFound,
			failOnCallN: 0,
			leakNeedle:  "not found",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rawStore, faultStore, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *finalizeBrokerReadFaultStore {
				return &finalizeBrokerReadFaultStore{
					Store:       inner,
					fault:       f,
					err:         tc.faultErr,
					failOnCallN: tc.failOnCallN,
				}
			})

			ctx := context.Background()
			broker := &store.RuntimeBroker{
				ID:       tid("broker-finalize-503"),
				Name:     "finalize-503-broker",
				Slug:     "finalize-503-broker",
				Endpoint: "http://localhost:9800",
				Status:   store.BrokerStatusOnline,
			}
			require.NoError(t, rawStore.CreateRuntimeBroker(ctx, broker))
			project := &store.Project{
				ID:   tid("project-finalize-503"),
				Name: "finalize-503-project",
				Slug: "finalize-503-project",
			}
			require.NoError(t, rawStore.CreateProject(ctx, project))
			require.NoError(t, rawStore.AddProjectProvider(ctx, &store.ProjectProvider{
				ProjectID:  project.ID,
				BrokerID:   broker.ID,
				BrokerName: broker.Name,
				LocalPath:  "/tmp/finalize-503/.scion",
				Status:     store.BrokerStatusOnline,
			}))
			agent := &store.Agent{
				ID:              tid("agent-finalize-503"),
				Slug:            "agent-finalize-503",
				Name:            "agent-finalize-503",
				ProjectID:       project.ID,
				RuntimeBrokerID: broker.ID,
				Phase:           string(state.PhaseProvisioning),
			}
			require.NoError(t, rawStore.CreateAgent(ctx, agent))

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
			mockClient := &mockRuntimeBrokerClient{}
			dispatcher := NewHTTPAgentDispatcherWithClient(faultStore, mockClient, false, logger)
			srv.SetDispatcher(dispatcher)

			fault.Arm()
			rec := doRequest(t, srv, http.MethodPost,
				"/api/v1/projects/"+agent.ProjectID+"/agents/"+agent.ID+"/env",
				SubmitEnvRequest{Env: map[string]string{"API_KEY": "secret-val"}},
			)

			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			var resp ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
			assert.Equal(t, brokerRecordUnreadableMessage("created"), resp.Error.Message)
			assert.NotContains(t, rec.Body.String(), tc.leakNeedle, "underlying store error must not leak to response body")
			assert.NotContains(t, rec.Body.String(), "failed to get runtime broker")
			assert.False(t, mockClient.createCalled, "nothing should be sent to the broker")
			assert.False(t, mockClient.startCalled, "nothing should be sent to the broker")
			assert.Contains(t, logBuf.String(), tc.faultErr.Error(), "underlying error should be logged on the server")
		})
	}
}

func TestPlainCreateDispatch_BrokerRecordReadFailureReturns503(t *testing.T) {
	const rawBackendLeak = "postgres read timeout on 10.0.0.9:5432"
	faultErr := errors.New(rawBackendLeak)

	t.Run("DispatchAgentCreate", func(t *testing.T) {
		ctx := context.Background()
		_, rawStore, faultStore, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *finalizeBrokerReadFaultStore {
			return &finalizeBrokerReadFaultStore{Store: inner, fault: f, err: faultErr}
		})
		agent := setupFinalizeEnvTest(t, ctx, rawStore, nil)

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		mockClient := &mockRuntimeBrokerClient{}
		dispatcher := NewHTTPAgentDispatcherWithClient(faultStore, mockClient, false, logger)

		fault.Arm()
		_, err := dispatcher.DispatchAgentCreate(ctx, agent)
		require.Error(t, err)
		require.ErrorIs(t, err, errBrokerRecordUnreadable)
		assert.Equal(t, brokerRecordUnreadableMessage("created"), err.Error())
		assert.NotContains(t, err.Error(), "10.0.0.9")
		assert.True(t, isConfirmedStartNotActedOnError(err))
		assert.False(t, isUnknownDispatchOutcome(err))
		assert.False(t, mockClient.createCalled, "nothing should be sent to the broker")
		assert.Contains(t, logBuf.String(), rawBackendLeak, "underlying error should be logged on the server")

		rec := httptest.NewRecorder()
		dispatchCreateErrorResponse(rec, err, agent.ID)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
		assert.Equal(t, brokerRecordUnreadableMessage("created"), resp.Error.Message)
		assert.NotContains(t, rec.Body.String(), "10.0.0.9")
	})

	t.Run("DispatchAgentCreateWithGather", func(t *testing.T) {
		ctx := context.Background()
		_, rawStore, faultStore, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *finalizeBrokerReadFaultStore {
			return &finalizeBrokerReadFaultStore{Store: inner, fault: f, err: faultErr}
		})
		agent := setupFinalizeEnvTest(t, ctx, rawStore, nil)

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		mockClient := &mockRuntimeBrokerClient{}
		dispatcher := NewHTTPAgentDispatcherWithClient(faultStore, mockClient, false, logger)

		fault.Arm()
		_, err := dispatcher.DispatchAgentCreateWithGather(ctx, agent)
		require.Error(t, err)
		require.ErrorIs(t, err, errBrokerRecordUnreadable)
		assert.Equal(t, brokerRecordUnreadableMessage("created"), err.Error())
		assert.NotContains(t, err.Error(), "10.0.0.9")
		assert.False(t, mockClient.createCalled, "nothing should be sent to the broker")
		assert.Contains(t, logBuf.String(), rawBackendLeak, "underlying error should be logged on the server")

		rec := httptest.NewRecorder()
		dispatchCreateErrorResponse(rec, err, agent.ID)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
		assert.Equal(t, brokerRecordUnreadableMessage("created"), resp.Error.Message)
		assert.NotContains(t, rec.Body.String(), "10.0.0.9")
	})

	t.Run("HTTP POST /api/v1/agents create dispatch", func(t *testing.T) {
		ctx := context.Background()
		srv, rawStore, _, _ := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *finalizeBrokerReadFaultStore {
			return &finalizeBrokerReadFaultStore{Store: inner, fault: f, err: faultErr}
		})
		broker := &store.RuntimeBroker{
			ID:       tid("broker-plain-create"),
			Name:     "plain-create-broker",
			Slug:     "plain-create-broker",
			Endpoint: "http://localhost:9801",
			Status:   store.BrokerStatusOnline,
		}
		require.NoError(t, rawStore.CreateRuntimeBroker(ctx, broker))
		project := &store.Project{
			ID:   tid("project-plain-create"),
			Name: "plain-create-project",
			Slug: "plain-create-project",
		}
		require.NoError(t, rawStore.CreateProject(ctx, project))
		require.NoError(t, rawStore.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  project.ID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			LocalPath:  "/tmp/plain-create/.scion",
			Status:     store.BrokerStatusOnline,
		}))

		// Fault GetRuntimeBroker on the dispatcher's store so handler-level broker
		// resolution succeeds and the failure occurs inside create dispatch's
		// getProvisioningBrokerEndpoint.
		dispatchFault := &storeFaultSwitch{}
		dispatchFaultStore := &finalizeBrokerReadFaultStore{Store: rawStore, fault: dispatchFault, err: faultErr}
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		mockClient := &mockRuntimeBrokerClient{}
		dispatcher := NewHTTPAgentDispatcherWithClient(dispatchFaultStore, mockClient, false, logger)
		srv.SetDispatcher(dispatcher)

		dispatchFault.Arm()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:            "plain-create-503",
			ProjectID:       project.ID,
			RuntimeBrokerID: broker.ID,
			Task:            "hello",
		})

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
		assert.Equal(t, brokerRecordUnreadableMessage("created"), resp.Error.Message)
		assert.NotContains(t, rec.Body.String(), "10.0.0.9")
		assert.False(t, mockClient.createCalled, "nothing should be sent to the broker")
		assert.Contains(t, logBuf.String(), rawBackendLeak, "underlying error should be logged on the server")
	})
}
