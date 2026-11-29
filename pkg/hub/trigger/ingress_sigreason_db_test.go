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

//go:build !no_sqlite

package trigger_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type teeAuditSink struct {
	mem  *memAuditSink
	slog *trigger.SlogAuditSink
}

func (s *teeAuditSink) RecordReceipt(ctx context.Context, rec trigger.ReceiptAuditRecord) {
	s.mem.RecordReceipt(ctx, rec)
	s.slog.RecordReceipt(ctx, rec)
}

func (s *teeAuditSink) RecordSignatureFailure(ctx context.Context, rec trigger.SignatureFailureAuditRecord) {
	s.mem.RecordSignatureFailure(ctx, rec)
	s.slog.RecordSignatureFailure(ctx, rec)
}

type sigReasonTestEnv struct {
	ing      *trigger.Ingress
	now      time.Time
	auditMem *memAuditSink
	auditBuf *bytes.Buffer
	logBuf   *bytes.Buffer
	epScion  *store.WebhookEndpoint
	epStripe *store.WebhookEndpoint
	epGitHub *store.WebhookEndpoint
	secret   string
}

func newSigReasonTestEnv(t *testing.T, secret string) *sigReasonTestEnv {
	t.Helper()
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	env := &sigReasonTestEnv{
		now:      time.Date(2026, 11, 29, 7, 30, 0, 0, time.UTC),
		auditMem: &memAuditSink{},
		auditBuf: &bytes.Buffer{},
		logBuf:   &bytes.Buffer{},
		secret:   secret,
	}

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sigreason-proj",
		Slug: "sigreason-" + projID[:8],
	}))

	makeEP := func(name, sigMode string) *store.WebhookEndpoint {
		ep := &store.WebhookEndpoint{
			ID:                  uuid.NewString(),
			ProjectID:           projID,
			Name:                name,
			OwnerPrincipalKind:  store.DelegationPrincipalUser,
			OwnerPrincipalID:    uuid.NewString(),
			OwnerCredentialKind: "session",
			SecretVersion:       1,
			SignatureMode:       sigMode,
			Status:              store.WebhookEndpointStatusActive,
			CreatedBy:           "user-1",
		}
		require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep))
		return ep
	}
	env.epScion = makeEP("ep-scion", store.WebhookSignatureModeScionV1)
	env.epStripe = makeEP("ep-stripe", store.WebhookSignatureModeStripeV1)
	env.epGitHub = makeEP("ep-github", store.WebhookSignatureModeGitHubV1)

	nowFn := func() time.Time { return env.now }
	q := durablequeue.NewQueue(cs, durablequeue.WithQueueClock(nowFn))
	auditLogger := slog.New(slog.NewJSONHandler(env.auditBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	appLogger := slog.New(slog.NewJSONHandler(env.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	env.ing = trigger.NewIngress(trigger.IngressConfig{
		Store:      cs,
		QueueStore: cs,
		Queue:      q,
		LoadSecret: func(_ context.Context, pID, eID string, ver int) (string, error) {
			if pID == projID && ver == 1 {
				return env.secret, nil
			}
			return "", errors.New("secret not found")
		},
		ClientIP: func(_ *http.Request) string { return "198.51.100.77" },
		Enabled:  func() bool { return true },
		Audit: &teeAuditSink{
			mem: env.auditMem,
			slog: trigger.NewSlogAuditSink(trigger.SlogAuditConfig{
				Logger:          auditLogger,
				FailureInterval: time.Minute,
				Now:             nowFn,
			}),
		},
		Logger: appLogger,
		Now:    nowFn,
	})
	return env
}

func (e *sigReasonTestEnv) post(epID string, headers map[string]string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/"+epID, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ing.ServeHTTP(rec, req)
	return rec
}

func TestIngress_SignatureFailureReasons_AuditAndLog(t *testing.T) {
	const (
		secret      = "test-webhook-secret-sigreason"
		wrongSecret = "wrong-webhook-secret-sigreason"
	)
	body := []byte(`{"event":"deploy","ok":true}`)

	cases := []struct {
		name       string
		endpointFn func(*sigReasonTestEnv) string
		headersFn  func(*sigReasonTestEnv) map[string]string
		wantReason string
	}{
		{
			name:       "scion_v1_precheck_missing_header",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epScion.ID },
			headersFn:  func(e *sigReasonTestEnv) map[string]string { return nil },
			wantReason: trigger.SignatureFailureReasonPrecheck,
		},
		{
			name:       "scion_v1_precheck_malformed_header",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epScion.ID },
			headersFn: func(e *sigReasonTestEnv) map[string]string {
				return map[string]string{trigger.HeaderSignature: "t=abc,v1=not-hex"}
			},
			wantReason: trigger.SignatureFailureReasonPrecheck,
		},
		{
			name:       "scion_v1_replay_stale_timestamp",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epScion.ID },
			headersFn: func(e *sigReasonTestEnv) map[string]string {
				sig := trigger.SignScionV1(secret, e.now.Unix()-301, "", "", "", body)
				return map[string]string{trigger.HeaderSignature: sig}
			},
			wantReason: trigger.SignatureFailureReasonReplay,
		},
		{
			name:       "scion_v1_mismatch_wrong_secret",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epScion.ID },
			headersFn: func(e *sigReasonTestEnv) map[string]string {
				sig := trigger.SignScionV1(wrongSecret, e.now.Unix(), "", "", "", body)
				return map[string]string{trigger.HeaderSignature: sig}
			},
			wantReason: trigger.SignatureFailureReasonMismatch,
		},
		{
			name:       "stripe_v1_precheck_malformed",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epStripe.ID },
			headersFn: func(e *sigReasonTestEnv) map[string]string {
				return map[string]string{trigger.HeaderStripeSignature: "malformed"}
			},
			wantReason: trigger.SignatureFailureReasonPrecheck,
		},
		{
			name:       "stripe_v1_replay_stale_timestamp",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epStripe.ID },
			headersFn: func(e *sigReasonTestEnv) map[string]string {
				sig := trigger.SignStripeV1(secret, e.now.Unix()-301, body)
				return map[string]string{trigger.HeaderStripeSignature: sig}
			},
			wantReason: trigger.SignatureFailureReasonReplay,
		},
		{
			name:       "stripe_v1_mismatch_wrong_secret",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epStripe.ID },
			headersFn: func(e *sigReasonTestEnv) map[string]string {
				sig := trigger.SignStripeV1(wrongSecret, e.now.Unix(), body)
				return map[string]string{trigger.HeaderStripeSignature: sig}
			},
			wantReason: trigger.SignatureFailureReasonMismatch,
		},
		{
			name:       "github_v1_precheck_bad_scheme",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epGitHub.ID },
			headersFn: func(e *sigReasonTestEnv) map[string]string {
				return map[string]string{trigger.HeaderGitHubSignature256: "sha1=deadbeef"}
			},
			wantReason: trigger.SignatureFailureReasonPrecheck,
		},
		{
			name:       "github_v1_mismatch_wrong_secret",
			endpointFn: func(e *sigReasonTestEnv) string { return e.epGitHub.ID },
			headersFn: func(e *sigReasonTestEnv) map[string]string {
				return map[string]string{trigger.HeaderGitHubSignature256: signGitHubTestBody(wrongSecret, body)}
			},
			wantReason: trigger.SignatureFailureReasonMismatch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newSigReasonTestEnv(t, secret)
			rec := env.post(tc.endpointFn(env), tc.headersFn(env), body)
			require.Equal(t, http.StatusUnauthorized, rec.Code)

			// 1. Audit record struct carries the closed reason.
			require.Len(t, env.auditMem.failures, 1)
			assert.Equal(t, tc.wantReason, env.auditMem.failures[0].Reason)

			// 2. Hub audit slog line carries event_type and closed reason.
			var auditEntry map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(env.auditBuf.Bytes()), &auditEntry))
			assert.Equal(t, trigger.AuditEventSignatureFailed, auditEntry["event_type"])
			assert.Equal(t, tc.wantReason, auditEntry["reason"])

			// 3. Hub triggers debug log line carries the closed reason.
			var logEntry map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(env.logBuf.Bytes()), &logEntry))
			assert.Equal(t, tc.wantReason, logEntry["reason"])
		})
	}
}

func TestIngress_SignatureFailure_Uniform401Response(t *testing.T) {
	const (
		secret      = "uniform-401-secret"
		wrongSecret = "uniform-401-wrong-secret"
	)
	body := []byte(`{"ping":true}`)
	env := newSigReasonTestEnv(t, secret)

	// Collect responses across all three reason classes on scion_v1, stripe_v1,
	// and both applicable classes on github_v1.
	responses := []struct {
		label string
		rec   *httptest.ResponseRecorder
	}{
		{
			label: "scion_v1/precheck",
			rec:   env.post(env.epScion.ID, map[string]string{trigger.HeaderSignature: "bad"}, body),
		},
		{
			label: "scion_v1/replay",
			rec: env.post(env.epScion.ID, map[string]string{
				trigger.HeaderSignature: trigger.SignScionV1(secret, env.now.Unix()-301, "", "", "", body),
			}, body),
		},
		{
			label: "scion_v1/mismatch",
			rec: env.post(env.epScion.ID, map[string]string{
				trigger.HeaderSignature: trigger.SignScionV1(wrongSecret, env.now.Unix(), "", "", "", body),
			}, body),
		},
		{
			label: "stripe_v1/precheck",
			rec:   env.post(env.epStripe.ID, nil, body),
		},
		{
			label: "stripe_v1/replay",
			rec: env.post(env.epStripe.ID, map[string]string{
				trigger.HeaderStripeSignature: trigger.SignStripeV1(secret, env.now.Unix()-301, body),
			}, body),
		},
		{
			label: "stripe_v1/mismatch",
			rec: env.post(env.epStripe.ID, map[string]string{
				trigger.HeaderStripeSignature: trigger.SignStripeV1(wrongSecret, env.now.Unix(), body),
			}, body),
		},
		{
			label: "github_v1/precheck",
			rec:   env.post(env.epGitHub.ID, map[string]string{trigger.HeaderGitHubSignature256: "sha256=short"}, body),
		},
		{
			label: "github_v1/mismatch",
			rec: env.post(env.epGitHub.ID, map[string]string{
				trigger.HeaderGitHubSignature256: signGitHubTestBody(wrongSecret, body),
			}, body),
		},
	}

	baseline := responses[0].rec
	require.Equal(t, http.StatusUnauthorized, baseline.Code)
	baselineBody := baseline.Body.Bytes()
	require.Contains(t, string(baselineBody), "invalid_signature")
	for _, reason := range []string{
		trigger.SignatureFailureReasonPrecheck,
		trigger.SignatureFailureReasonReplay,
		trigger.SignatureFailureReasonMismatch,
	} {
		assert.NotContains(t, string(baselineBody), reason, "HTTP 401 body must never expose failure reason")
	}

	for _, item := range responses[1:] {
		assert.Equal(t, baseline.Code, item.rec.Code, "%s status must match baseline", item.label)
		assert.Equal(t, baselineBody, item.rec.Body.Bytes(), "%s body must be byte-identical to baseline", item.label)
		assert.Equal(t, baseline.Header(), item.rec.Header(), "%s headers must match baseline", item.label)
	}
}

func TestIngress_SignatureFailure_NoSecretOrPayloadCanaries(t *testing.T) {
	const (
		secretCanary      = "CANARY_SECRET_9879_DO_NOT_LOG"
		wrongSecretCanary = "CANARY_WRONG_SECRET_9879"
		payloadCanary     = "CANARY_PAYLOAD_CONTENT_9879_PRIVATE"
		deliveryCanary    = "CANARY_DELIVERY_HDR_9879"
		eventCanary       = "canary.event.9879"
		subjectCanary     = "CANARY_SUBJECT_HDR_9879"
		malformedSig      = "CANARY_MALFORMED_SIG_HEADER_9879"
	)
	body := []byte(`{"secret_field":"` + payloadCanary + `"}`)

	reasons := []struct {
		name      string
		headersFn func(*sigReasonTestEnv) (map[string]string, []string)
		want      string
	}{
		{
			name: "precheck",
			headersFn: func(_ *sigReasonTestEnv) (map[string]string, []string) {
				return map[string]string{
					trigger.HeaderSignature: malformedSig,
					trigger.HeaderDelivery:  deliveryCanary,
					trigger.HeaderEvent:     eventCanary,
					trigger.HeaderSubject:   subjectCanary,
				}, []string{malformedSig}
			},
			want: trigger.SignatureFailureReasonPrecheck,
		},
		{
			name: "replay",
			headersFn: func(e *sigReasonTestEnv) (map[string]string, []string) {
				sig := trigger.SignScionV1(secretCanary, e.now.Unix()-301, deliveryCanary, eventCanary, subjectCanary, body)
				_, v1Hex, _ := strings.Cut(sig, "v1=")
				return map[string]string{
					trigger.HeaderSignature: sig,
					trigger.HeaderDelivery:  deliveryCanary,
					trigger.HeaderEvent:     eventCanary,
					trigger.HeaderSubject:   subjectCanary,
				}, []string{sig, v1Hex}
			},
			want: trigger.SignatureFailureReasonReplay,
		},
		{
			name: "mismatch",
			headersFn: func(e *sigReasonTestEnv) (map[string]string, []string) {
				sig := trigger.SignScionV1(wrongSecretCanary, e.now.Unix(), deliveryCanary, eventCanary, subjectCanary, body)
				_, v1Hex, _ := strings.Cut(sig, "v1=")
				realSig := trigger.SignScionV1(secretCanary, e.now.Unix(), deliveryCanary, eventCanary, subjectCanary, body)
				_, realHex, _ := strings.Cut(realSig, "v1=")
				return map[string]string{
					trigger.HeaderSignature: sig,
					trigger.HeaderDelivery:  deliveryCanary,
					trigger.HeaderEvent:     eventCanary,
					trigger.HeaderSubject:   subjectCanary,
				}, []string{sig, v1Hex, realHex}
			},
			want: trigger.SignatureFailureReasonMismatch,
		},
	}

	for _, tc := range reasons {
		t.Run(tc.name, func(t *testing.T) {
			env := newSigReasonTestEnv(t, secretCanary)
			hdrs, extraCanaries := tc.headersFn(env)
			rec := env.post(env.epScion.ID, hdrs, body)
			require.Equal(t, http.StatusUnauthorized, rec.Code)

			require.Len(t, env.auditMem.failures, 1)
			assert.Equal(t, tc.want, env.auditMem.failures[0].Reason)

			canaries := append([]string{
				secretCanary,
				wrongSecretCanary,
				payloadCanary,
				deliveryCanary,
				eventCanary,
				subjectCanary,
			}, extraCanaries...)

			outputs := map[string]string{
				"audit_log": env.auditBuf.String(),
				"app_log":   env.logBuf.String(),
				"http_body": rec.Body.String(),
			}
			for outName, outVal := range outputs {
				for _, canary := range canaries {
					require.NotEmpty(t, canary)
					assert.NotContains(t, outVal, canary, "%s must never contain canary %q", outName, canary)
				}
			}
		})
	}
}
