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

package source_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

type fakeVerifier struct {
	deliv    source.Delivery
	err      error
	dedupKey string
	dedupFn  func(d source.Delivery, body []byte) string
	calls    int
}

func (f *fakeVerifier) Verify(_ *http.Request, _ []byte, _ source.SecretSource) (source.Delivery, error) {
	f.calls++
	return f.deliv, f.err
}

func (f *fakeVerifier) DedupKey(d source.Delivery, body []byte) string {
	if f.dedupFn != nil {
		return f.dedupFn(d, body)
	}
	if f.dedupKey != "" {
		return f.dedupKey
	}
	sum := sha256.Sum256(body)
	return d.ID + ":" + hex.EncodeToString(sum[:])
}

type fakeResolver struct {
	lifecycleHandled bool
	lifecycleErr     error
	lifecycleCalls   int

	inst        source.Installation
	instErr     error
	instCalls   int
	instPayload any

	targets        []source.Target
	targetsErr     error
	targetsCalls   int
	targetsPayload any
}

func (f *fakeResolver) Installation(_ context.Context, _ source.Delivery, payload any) (source.Installation, error) {
	f.instCalls++
	f.instPayload = payload
	return f.inst, f.instErr
}

func (f *fakeResolver) Targets(_ context.Context, _ source.Installation, payload any) ([]source.Target, error) {
	f.targetsCalls++
	f.targetsPayload = payload
	return f.targets, f.targetsErr
}

func (f *fakeResolver) OnLifecycle(_ context.Context, _ source.Delivery, _ any) (bool, error) {
	f.lifecycleCalls++
	return f.lifecycleHandled, f.lifecycleErr
}

type fakeNormalizer struct {
	ev    source.Event
	err   error
	calls int

	finalizeEv    *source.Event
	finalizeErr   error
	finalizeCalls int
}

func (f *fakeNormalizer) Normalize(_ context.Context, _ source.Delivery, _ any, _ source.Target) (source.Event, error) {
	f.calls++
	return f.ev, f.err
}

func (f *fakeNormalizer) Finalize(_ context.Context, _ source.Delivery, _ any, ev source.Event) (source.Event, error) {
	f.finalizeCalls++
	if f.finalizeErr != nil {
		return ev, f.finalizeErr
	}
	if f.finalizeEv != nil {
		return *f.finalizeEv, nil
	}
	return ev, nil
}

type fakeActor struct {
	isSelf bool
	calls  int
	seen   source.Principal
}

func (f *fakeActor) IsSelf(_ context.Context, sender source.Principal) bool {
	f.calls++
	f.seen = sender
	return f.isSelf
}

type fakeSink struct {
	results    []source.TargetResult
	err        error
	calls      int
	gotEvent   source.Event
	gotBodySHA string
	gotTargets []source.Target
}

func (f *fakeSink) EnqueueForTargets(_ context.Context, ev source.Event, bodySHA256 string, targets []source.Target) ([]source.TargetResult, error) {
	f.calls++
	f.gotEvent = ev
	f.gotBodySHA = bodySHA256
	f.gotTargets = append([]source.Target(nil), targets...)
	return f.results, f.err
}

type fakeLimiter struct {
	allow bool
	calls int
}

func (f *fakeLimiter) Allow(_ time.Time) bool {
	f.calls++
	return f.allow
}

type fakeAudit struct {
	receipts       []source.ReceiptAuditRecord
	sigFailures    []string
	targetMismatch int
	selfIgnored    int
}

func (f *fakeAudit) RecordReceipt(_ context.Context, rec source.ReceiptAuditRecord) {
	f.receipts = append(f.receipts, rec)
}

func (f *fakeAudit) RecordSignatureFailure(_ context.Context, _ time.Time, reason string) {
	f.sigFailures = append(f.sigFailures, reason)
}

func (f *fakeAudit) RecordTargetMismatch(_ context.Context, _ time.Time) {
	f.targetMismatch++
}

func (f *fakeAudit) RecordSelfIgnored(_ context.Context) {
	f.selfIgnored++
}

type fakeMetrics struct {
	deliveries []string // "kind:result"
}

func (f *fakeMetrics) RecordDelivery(kind, result string) {
	f.deliveries = append(f.deliveries, kind+":"+result)
}

func newTestRouteHarness() (source.RouteDeps, *fakeVerifier, *fakeResolver, *fakeNormalizer, *fakeActor, *fakeSink, *fakeLimiter, *fakeAudit, *fakeMetrics) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	v := &fakeVerifier{
		deliv: source.Delivery{
			ID:         "deliv-1",
			Event:      "issue_comment",
			Headers:    map[string]string{"X-Test": "1"},
			ReceivedAt: now,
		},
	}
	res := &fakeResolver{
		inst: source.Installation{ID: "42", Account: "acme", Active: true},
		targets: []source.Target{
			{ProjectID: "proj-1", InstallationID: "42", Resource: "acme/widgets", RoutingStatus: "none"},
		},
	}
	norm := &fakeNormalizer{
		ev: source.Event{
			Handled:    true,
			SourceKind: "fake",
			SourceID:   "42",
			DeliveryID: "deliv-1",
			Type:       "fake.issue_comment.created",
			Action:     "created",
			Resource:   "acme/widgets",
			Subject:    "fake:acme/widgets#1",
			Sender:     source.Principal{Login: "alice", Type: "User"},
			Payload:    []byte(`{"ok":true}`),
		},
	}
	actor := &fakeActor{}
	sink := &fakeSink{
		results: []source.TargetResult{
			{ProjectID: "proj-1", EventID: "ev-1", Status: source.TargetStatusQueued},
		},
	}
	lim := &fakeLimiter{allow: true}
	aud := &fakeAudit{}
	met := &fakeMetrics{}

	deps := source.RouteDeps{
		Kind:       "fake",
		Verifier:   v,
		Resolver:   res,
		Normalizer: norm,
		Actor:      actor,
		Sink:       sink,
		Limiter:    lim,
		Audit:      aud,
		Metrics:    met,
		Now:        func() time.Time { return now },
		PingEvent:  "ping",
	}
	return deps, v, res, norm, actor, sink, lim, aud, met
}

func postTestBody(deps source.RouteDeps, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/fake", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	deps.ServeHTTP(rec, req)
	return rec
}

func TestRouteDeps_MethodNotAllowed(t *testing.T) {
	deps, v, _, _, _, _, _, _, _ := newTestRouteHarness()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/webhooks/fake", nil)
	rec := httptest.NewRecorder()
	deps.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != http.MethodPost {
		t.Errorf("Allow = %q, want POST", got)
	}
	if v.calls != 0 {
		t.Errorf("verifier called %d times on GET, want 0", v.calls)
	}
}

func TestRouteDeps_VerifyFailures(t *testing.T) {
	cases := []struct {
		name               string
		verifyErr          error
		wantStatus         int
		wantBodySubstr     string
		wantTargetMismatch int
		wantSecretHook     int
		wantMetric         string
	}{
		{
			name:           "secret not configured",
			verifyErr:      source.ErrSecretNotConfigured,
			wantStatus:     http.StatusServiceUnavailable,
			wantBodySubstr: "webhook is not configured",
			wantSecretHook: 1,
			wantMetric:     "fake:error",
		},
		{
			name:           "invalid signature defaults to mismatch audit",
			verifyErr:      source.ErrInvalidSignature,
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: "invalid webhook signature",
			wantMetric:     "fake:error",
		},
		{
			name:           "invalid signature precheck records precheck audit",
			verifyErr:      &source.SignatureFailureError{Reason: source.SignatureFailureReasonPrecheck, Err: source.ErrInvalidSignature},
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: "invalid webhook signature",
			wantMetric:     "fake:error",
		},
		{
			name:               "target mismatch records audit",
			verifyErr:          source.ErrTargetMismatch,
			wantStatus:         http.StatusBadRequest,
			wantBodySubstr:     "wrong target",
			wantTargetMismatch: 1,
			wantMetric:         "fake:target_mismatch",
		},
		{
			name:           "invalid headers",
			verifyErr:      source.ErrInvalidHeaders,
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "invalid event header",
			wantMetric:     "fake:error",
		},
		{
			name:           "invalid delivery id",
			verifyErr:      source.ErrInvalidDeliveryID,
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "invalid delivery id",
			wantMetric:     "fake:error",
		},
		{
			name:           "verifier ErrSkip returns 202 and audits",
			verifyErr:      source.ErrSkip{Reason: "filtered"},
			wantStatus:     http.StatusAccepted,
			wantBodySubstr: `"reason":"filtered"`,
			wantMetric:     "fake:skipped",
		},
		{
			name:           "unclassified verifier error returns 500",
			verifyErr:      errors.New("transient secret backend timeout"),
			wantStatus:     http.StatusInternalServerError,
			wantBodySubstr: "internal server error",
			wantMetric:     "fake:error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, v, res, norm, _, sink, _, aud, met := newTestRouteHarness()
			v.err = tc.verifyErr
			secretHookCalls := 0
			deps.OnSecretNotConfigured = func() { secretHookCalls++ }

			rec := postTestBody(deps, []byte(`{}`))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBodySubstr) {
				t.Errorf("body = %q, want substring %q", rec.Body.String(), tc.wantBodySubstr)
			}
			if aud.targetMismatch != tc.wantTargetMismatch {
				t.Errorf("targetMismatch = %d, want %d", aud.targetMismatch, tc.wantTargetMismatch)
			}
			if secretHookCalls != tc.wantSecretHook {
				t.Errorf("secretHookCalls = %d, want %d", secretHookCalls, tc.wantSecretHook)
			}
			if errors.Is(tc.verifyErr, source.ErrInvalidSignature) {
				wantReason := source.SignatureFailureReason(tc.verifyErr)
				if len(aud.sigFailures) != 1 || aud.sigFailures[0] != wantReason {
					t.Errorf("sigFailures = %v, want [%s]", aud.sigFailures, wantReason)
				}
			}
			var skipErr source.ErrSkip
			if errors.As(tc.verifyErr, &skipErr) {
				if len(aud.receipts) != 1 || aud.receipts[0].Result != source.RouteStatusSkipped || aud.receipts[0].Delivery != "deliv-1" {
					t.Errorf("verifier ErrSkip must emit skipped receipt audit with delivery, got %+v", aud.receipts)
				}
			}
			if res.lifecycleCalls != 0 || norm.calls != 0 || sink.calls != 0 {
				t.Errorf("downstream stages should not run after verify failure")
			}
			if len(met.deliveries) != 1 || met.deliveries[0] != tc.wantMetric {
				t.Errorf("metrics = %v, want [%s]", met.deliveries, tc.wantMetric)
			}
		})
	}
}

func TestRouteDeps_WriteErrorHookAndUnhandledEventAndLogSemantics(t *testing.T) {
	t.Run("injectable WriteError is invoked on error exits", func(t *testing.T) {
		deps, _, _, _, _, _, lim, _, _ := newTestRouteHarness()
		lim.allow = false
		var gotStatus int
		var gotCode, gotMsg string
		deps.WriteError = func(w http.ResponseWriter, status int, code, message string) {
			gotStatus, gotCode, gotMsg = status, code, message
			w.WriteHeader(status)
		}

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if gotStatus != http.StatusServiceUnavailable || gotCode != "unavailable" || gotMsg != "rate limit exceeded" {
			t.Errorf("WriteError got (%d, %q, %q), want (503, unavailable, rate limit exceeded)", gotStatus, gotCode, gotMsg)
		}
	})

	t.Run("normalizer Handled=false returns 200 ignored without resolving or enqueuing", func(t *testing.T) {
		deps, _, res, norm, actor, sink, _, aud, met := newTestRouteHarness()
		norm.ev.Handled = false

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ignored"`) {
			t.Fatalf("got %d %s, want 200 ignored", rec.Code, rec.Body.String())
		}
		if res.instCalls != 0 || actor.calls != 0 || res.targetsCalls != 0 || sink.calls != 0 || len(aud.receipts) != 0 {
			t.Errorf("unhandled event must stop before Installation/Actor/Targets/Sink")
		}
		if len(met.deliveries) != 1 || met.deliveries[0] != "fake:unsupported" {
			t.Errorf("metrics = %v, want [fake:unsupported]", met.deliveries)
		}
	})

	t.Run("RouteDeps.Kind overrides Event.SourceKind and Resolver receives normalized Event", func(t *testing.T) {
		deps, _, res, norm, _, sink, _, _, _ := newTestRouteHarness()
		deps.Kind = "canonical-kind"
		norm.ev.SourceKind = "different-kind"

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		if sink.gotEvent.SourceKind != "canonical-kind" {
			t.Errorf("sink Event.SourceKind = %q, want canonical-kind", sink.gotEvent.SourceKind)
		}
		if _, ok := res.instPayload.(source.Event); !ok {
			t.Errorf("Resolver.Installation received %T, want source.Event", res.instPayload)
		}
		if _, ok := res.targetsPayload.(source.Event); !ok {
			t.Errorf("Resolver.Targets received %T, want source.Event", res.targetsPayload)
		}
	})

	t.Run("received log fires before target rejection with RawID casing and never on invalid signature", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
		t.Cleanup(func() { slog.SetDefault(prev) })

		deps, v, _, _, _, _, _, _, _ := newTestRouteHarness()
		v.deliv.ID = "aaaa-bbbb"
		v.deliv.RawID = "AAAA-BBBB"
		v.err = source.ErrInvalidSignature

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		if strings.Contains(buf.String(), "Source webhook received") {
			t.Errorf("must not log received on invalid signature: %s", buf.String())
		}

		buf.Reset()
		v.err = source.ErrTargetMismatch
		rec = postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		if !strings.Contains(buf.String(), "Source webhook received") || !strings.Contains(buf.String(), "delivery_id=AAAA-BBBB") {
			t.Errorf("expected received log with original RawID casing on target mismatch, got: %s", buf.String())
		}
	})
}

func TestRouteDeps_LifecycleHandled(t *testing.T) {
	t.Run("lifecycle ok", func(t *testing.T) {
		deps, _, res, norm, _, sink, _, aud, _ := newTestRouteHarness()
		res.lifecycleHandled = true

		rec := postTestBody(deps, []byte(`{"action":"created"}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"status":"ok"`) {
			t.Errorf("body = %q, want status ok", rec.Body.String())
		}
		if norm.calls != 0 || sink.calls != 0 || len(aud.receipts) != 0 {
			t.Errorf("lifecycle delivery must not normalize, enqueue, or emit receipt audit")
		}
	})

	t.Run("ping returns pong", func(t *testing.T) {
		deps, v, res, _, _, sink, _, _, _ := newTestRouteHarness()
		v.deliv.Event = "ping"
		res.lifecycleHandled = true

		rec := postTestBody(deps, []byte(`{"zen":"ok"}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"status":"pong"`) {
			t.Errorf("body = %q, want status pong", rec.Body.String())
		}
		if sink.calls != 0 {
			t.Errorf("ping must not call sink")
		}
	})

	t.Run("lifecycle error returns 400", func(t *testing.T) {
		deps, _, res, _, _, sink, _, _, _ := newTestRouteHarness()
		res.lifecycleHandled = true
		res.lifecycleErr = errors.New("bad json")

		rec := postTestBody(deps, []byte(`{bad`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
		}
		if sink.calls != 0 {
			t.Errorf("failed lifecycle must not call sink")
		}
	})
}

func TestRouteDeps_ContentDisabledUnsupportedAndRateLimited(t *testing.T) {
	t.Run("content disabled returns 200 ignored", func(t *testing.T) {
		deps, _, _, norm, _, sink, lim, _, _ := newTestRouteHarness()
		deps.ContentEnabled = func(context.Context) bool { return false }

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ignored"`) {
			t.Fatalf("got %d %s, want 200 ignored", rec.Code, rec.Body.String())
		}
		if lim.calls != 0 || norm.calls != 0 || sink.calls != 0 {
			t.Errorf("disabled content must not hit limiter/normalizer/sink")
		}
	})

	t.Run("content disabled suppresses target/header/delivery/skip errors with 200 ignored and single gate read", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"target_mismatch", source.ErrTargetMismatch},
			{"invalid_headers", source.ErrInvalidHeaders},
			{"invalid_delivery_id", source.ErrInvalidDeliveryID},
			{"verifier_skip", source.ErrSkip{Reason: "filtered"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deps, v, _, norm, _, sink, _, aud, met := newTestRouteHarness()
				v.err = tc.err
				gateReads := 0
				deps.ContentEnabled = func(context.Context) bool {
					gateReads++
					return false
				}

				rec := postTestBody(deps, []byte(`{}`))
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ignored"`) {
					t.Fatalf("got %d %s, want 200 ignored", rec.Code, rec.Body.String())
				}
				if gateReads != 1 {
					t.Errorf("gateReads = %d, want 1", gateReads)
				}
				if aud.targetMismatch != 0 || len(aud.receipts) != 0 || len(met.deliveries) != 0 {
					t.Errorf("gate-off must emit no audit/metrics, got targetMismatch=%d receipts=%d metrics=%v",
						aud.targetMismatch, len(aud.receipts), met.deliveries)
				}
				if norm.calls != 0 || sink.calls != 0 {
					t.Errorf("gate-off must not call normalizer/sink")
				}
			})
		}
	})

	t.Run("unsupported event returns 200 ignored before limiter", func(t *testing.T) {
		deps, v, _, norm, _, sink, lim, _, met := newTestRouteHarness()
		v.deliv.Unsupported = true

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ignored"`) {
			t.Fatalf("got %d %s, want 200 ignored", rec.Code, rec.Body.String())
		}
		if lim.calls != 0 || norm.calls != 0 || sink.calls != 0 {
			t.Errorf("unsupported event must not consume limiter tokens or call normalizer/sink")
		}
		if len(met.deliveries) != 1 || met.deliveries[0] != "fake:unsupported" {
			t.Errorf("metrics = %v, want [fake:unsupported]", met.deliveries)
		}
	})

	t.Run("rate limited returns 503 with Retry-After", func(t *testing.T) {
		deps, _, _, norm, _, sink, lim, _, met := newTestRouteHarness()
		lim.allow = false

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if rec.Header().Get("Retry-After") != "5" {
			t.Errorf("Retry-After = %q, want 5", rec.Header().Get("Retry-After"))
		}
		if norm.calls != 0 || sink.calls != 0 {
			t.Errorf("rate limited request must not normalize or enqueue")
		}
		if len(met.deliveries) != 1 || met.deliveries[0] != "fake:rate_limited" {
			t.Errorf("metrics = %v, want [fake:rate_limited]", met.deliveries)
		}
	})
}

func TestRouteDeps_ErrSkipAndNormalizeErrors(t *testing.T) {
	t.Run("held ErrSkip after targets emits 202 skipped with per-target reasons and audit", func(t *testing.T) {
		deps, _, res, norm, _, sink, _, aud, met := newTestRouteHarness()
		res.targets = []source.Target{
			{ProjectID: "proj-a", InstallationID: "42", Resource: "acme/widgets", RoutingStatus: "ok", BypassedProjectIDs: []string{"proj-c"}},
			{ProjectID: "proj-b", InstallationID: "42", Resource: "acme/widgets", RoutingStatus: "ok", BypassedProjectIDs: []string{"proj-c"}},
		}
		norm.err = source.ErrSkip{Reason: "attributes_ceiling"}

		rec := postTestBody(deps, []byte(`{"big":true}`))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		var resp source.AcceptedResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Status != source.RouteStatusSkipped || len(resp.SkippedProjects) != 2 {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if resp.SkippedProjects[0].Reason != "attributes_ceiling" || resp.SkippedProjects[1].Reason != "attributes_ceiling" {
			t.Errorf("unexpected skipped reasons: %+v", resp.SkippedProjects)
		}
		if sink.calls != 0 {
			t.Errorf("ErrSkip must not call sink")
		}
		if len(aud.receipts) != 1 || aud.receipts[0].Result != source.RouteStatusSkipped || aud.receipts[0].Routing != source.RoutingRoutedToPrimary {
			t.Errorf("unexpected audit receipts: %+v", aud.receipts)
		}
		if len(met.deliveries) != 1 || met.deliveries[0] != "fake:skipped" {
			t.Errorf("metrics = %v, want [fake:skipped]", met.deliveries)
		}
	})

	t.Run("envelope normalize error fails immediately with 400", func(t *testing.T) {
		deps, _, res, norm, _, sink, _, aud, _ := newTestRouteHarness()
		norm.ev = source.Event{}
		norm.err = errors.New("malformed json")

		rec := postTestBody(deps, []byte(`{bad`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		if res.instCalls != 0 || sink.calls != 0 || len(aud.receipts) != 0 {
			t.Errorf("envelope error must stop before installation lookup")
		}
	})
}

func TestRouteDeps_OwnActorAndNoTargetsAndUnknownInstallation(t *testing.T) {
	t.Run("own-actor ignored with 202 and no receipt audit", func(t *testing.T) {
		deps, _, res, _, actor, sink, _, aud, met := newTestRouteHarness()
		actor.isSelf = true

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		var resp source.AcceptedResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Status != source.RouteStatusIgnored || resp.Reason != "self" {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if aud.selfIgnored != 1 || len(aud.receipts) != 0 {
			t.Errorf("expected selfIgnored=1 and 0 receipts, got selfIgnored=%d receipts=%d", aud.selfIgnored, len(aud.receipts))
		}
		if res.targetsCalls != 0 || sink.calls != 0 {
			t.Errorf("own-actor must stop before Targets/Sink")
		}
		if len(met.deliveries) != 1 || met.deliveries[0] != "fake:self_ignored" {
			t.Errorf("metrics = %v, want [fake:self_ignored]", met.deliveries)
		}
	})

	t.Run("no targets returns 202 no_project with receipt audit", func(t *testing.T) {
		deps, _, res, _, _, sink, _, aud, _ := newTestRouteHarness()
		res.targets = nil

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		var resp source.AcceptedResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Status != source.RouteStatusNoProject {
			t.Fatalf("status = %q, want no_project", resp.Status)
		}
		if len(aud.receipts) != 1 || aud.receipts[0].Result != source.RouteStatusNoProject {
			t.Errorf("unexpected receipts: %+v", aud.receipts)
		}
		if sink.calls != 0 {
			t.Errorf("no targets must not call sink")
		}
	})

	t.Run("unknown installation returns 202 unknown_installation with audit", func(t *testing.T) {
		deps, _, res, _, actor, sink, _, aud, _ := newTestRouteHarness()
		res.instErr = source.ErrInstallationNotFound

		rec := postTestBody(deps, []byte(`{}`))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		var resp source.AcceptedResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Status != source.RouteStatusUnknownInstallation {
			t.Fatalf("status = %q, want unknown_installation", resp.Status)
		}
		if len(aud.receipts) != 1 || aud.receipts[0].Result != source.RouteStatusUnknownInstallation {
			t.Errorf("unexpected receipts: %+v", aud.receipts)
		}
		if actor.calls != 0 || sink.calls != 0 {
			t.Errorf("unknown installation must stop before Actor/Sink")
		}
	})
}

func TestRouteDeps_SinkErrorAndPartialAuditAndHappyPath(t *testing.T) {
	t.Run("sink error with no committed events returns 500 and no receipt audit", func(t *testing.T) {
		deps, _, _, _, _, sink, _, aud, met := newTestRouteHarness()
		sink.results = nil
		sink.err = errors.New("db down")

		rec := postTestBody(deps, []byte(`{"hello":"world"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
		if len(aud.receipts) != 0 {
			t.Errorf("expected 0 receipts when nothing committed, got %+v", aud.receipts)
		}
		if len(met.deliveries) != 1 || met.deliveries[0] != "fake:error" {
			t.Errorf("metrics = %v, want [fake:error]", met.deliveries)
		}
	})

	t.Run("sink partial error after queued target returns 500 and emits error receipt audit", func(t *testing.T) {
		deps, _, _, _, _, sink, _, aud, _ := newTestRouteHarness()
		sink.results = []source.TargetResult{
			{ProjectID: "proj-1", EventID: "ev-1", Status: source.TargetStatusQueued},
		}
		sink.err = errors.New("second tx failed")

		rec := postTestBody(deps, []byte(`{"hello":"world"}`))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if len(aud.receipts) != 1 || aud.receipts[0].Result != source.RouteStatusError || len(aud.receipts[0].Events) != 1 {
			t.Errorf("expected error receipt audit with partial event, got %+v", aud.receipts)
		}
	})

	t.Run("happy path propagates body SHA-256, headers, finalize, and receipt audit", func(t *testing.T) {
		deps, _, _, norm, _, sink, _, aud, met := newTestRouteHarness()
		finalized := norm.ev
		finalized.Attributes = map[string]string{"finalized": "yes"}
		norm.finalizeEv = &finalized

		body := []byte(`{"hello":"world"}`)
		wantSum := sha256.Sum256(body)
		wantSHA := hex.EncodeToString(wantSum[:])

		rec := postTestBody(deps, body)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		var resp source.AcceptedResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Status != source.RouteStatusQueued || len(resp.Events) != 1 || resp.Events[0].EventID != "ev-1" {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if norm.finalizeCalls != 1 {
			t.Errorf("finalizeCalls = %d, want 1", norm.finalizeCalls)
		}
		if sink.gotBodySHA != wantSHA {
			t.Errorf("bodySHA = %q, want %q", sink.gotBodySHA, wantSHA)
		}
		if sink.gotEvent.Headers["X-Test"] != "1" {
			t.Errorf("headers not propagated to sink: %+v", sink.gotEvent.Headers)
		}
		if sink.gotEvent.Attributes["finalized"] != "yes" {
			t.Errorf("finalized attributes not passed to sink: %+v", sink.gotEvent.Attributes)
		}
		if len(aud.receipts) != 1 || aud.receipts[0].Result != source.RouteStatusQueued || aud.receipts[0].Kind != "fake" {
			t.Errorf("unexpected receipt audit: %+v", aud.receipts)
		}
		if len(met.deliveries) != 1 || met.deliveries[0] != "fake:accepted" {
			t.Errorf("metrics = %v, want [fake:accepted]", met.deliveries)
		}
	})
}

func TestRouteDeps_DedupKeyContract(t *testing.T) {
	t.Run("empty Delivery.ID and empty Event.DedupKey uses WireVerifier.DedupKey across differing bodies", func(t *testing.T) {
		deps, v, _, norm, _, sink, _, _, _ := newTestRouteHarness()
		v.deliv.ID = ""
		norm.ev.DeliveryID = ""
		norm.ev.DedupKey = ""
		v.dedupFn = func(_ source.Delivery, _ []byte) string {
			return "jira-composite-hash-42"
		}

		rec1 := postTestBody(deps, []byte(`{"issue":"PROJ-42","seq":1}`))
		if rec1.Code != http.StatusAccepted {
			t.Fatalf("first delivery status = %d, want 202: %s", rec1.Code, rec1.Body.String())
		}
		key1 := sink.gotEvent.DedupKey

		rec2 := postTestBody(deps, []byte(`{"issue":"PROJ-42","seq":2}`))
		if rec2.Code != http.StatusAccepted {
			t.Fatalf("second delivery status = %d, want 202: %s", rec2.Code, rec2.Body.String())
		}
		key2 := sink.gotEvent.DedupKey

		if key1 != "jira-composite-hash-42" || key2 != "jira-composite-hash-42" {
			t.Errorf("sink DedupKey = (%q, %q), want both %q", key1, key2, "jira-composite-hash-42")
		}
	})

	t.Run("Normalizer Event.DedupKey takes precedence over WireVerifier.DedupKey", func(t *testing.T) {
		deps, v, _, norm, _, sink, _, _, _ := newTestRouteHarness()
		v.dedupKey = "verifier-key-should-not-override"
		norm.ev.DedupKey = "normalizer-delivery-key"

		rec := postTestBody(deps, []byte(`{"ok":true}`))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		if sink.gotEvent.DedupKey != "normalizer-delivery-key" {
			t.Errorf("sink DedupKey = %q, want normalizer-delivery-key", sink.gotEvent.DedupKey)
		}
	})

	t.Run("empty Normalizer and empty WireVerifier.DedupKey falls back to Delivery.ID", func(t *testing.T) {
		deps, v, _, norm, _, sink, _, _, _ := newTestRouteHarness()
		v.deliv.ID = "fallback-deliv-id"
		norm.ev.DedupKey = ""
		v.dedupFn = func(_ source.Delivery, _ []byte) string { return "" }

		rec := postTestBody(deps, []byte(`{"ok":true}`))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		if sink.gotEvent.DedupKey != "fallback-deliv-id" {
			t.Errorf("sink DedupKey = %q, want fallback-deliv-id", sink.gotEvent.DedupKey)
		}
	})
}

func TestRouteDeps_OversizedBodyReturns413WithoutEchoingBody(t *testing.T) {
	const canary = "CANARY_OVERSIZED_BODY_SECRET_9460"
	deps, v, res, norm, _, sink, _, _, met := newTestRouteHarness()
	deps.MaxBody = 32

	oversized := []byte(canary + "-extra-bytes-past-limit")
	rec := postTestBody(deps, oversized)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "payload_too_large") {
		t.Errorf("body = %q, want payload_too_large", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), canary) {
		t.Errorf("413 response echoed request body canary: %s", rec.Body.String())
	}
	if v.calls != 0 || res.lifecycleCalls != 0 || norm.calls != 0 || sink.calls != 0 {
		t.Errorf("oversized body must stop before Verify/Resolver/Normalizer/Sink")
	}
	if len(met.deliveries) != 1 || met.deliveries[0] != "fake:error" {
		t.Errorf("metrics = %v, want [fake:error]", met.deliveries)
	}

	// Exact boundary size must still be accepted.
	depsExact, _, _, _, _, _, _, _, _ := newTestRouteHarness()
	depsExact.MaxBody = int64(len(`{"ok":true}`))
	recExact := postTestBody(depsExact, []byte(`{"ok":true}`))
	if recExact.Code != http.StatusAccepted {
		t.Fatalf("exact MaxBody status = %d, want 202: %s", recExact.Code, recExact.Body.String())
	}
}

func TestRouteDeps_LogsErrorClassWithoutPayloadOrSecret(t *testing.T) {
	const canary = "CANARY_PAYLOAD_SECRET_9460"

	cases := []struct {
		name           string
		setup          func(res *fakeResolver, norm *fakeNormalizer)
		wantMsgSubstr  string
		wantClassValue string
	}{
		{
			name: "lifecycle error logs error_class without error text",
			setup: func(res *fakeResolver, _ *fakeNormalizer) {
				res.lifecycleHandled = true
				res.lifecycleErr = errors.New("bad json containing " + canary)
			},
			wantMsgSubstr:  "Source trigger lifecycle processing failed",
			wantClassValue: "error_class=*errors.errorString",
		},
		{
			name: "envelope normalize error logs json_syntax class without error text",
			setup: func(_ *fakeResolver, norm *fakeNormalizer) {
				norm.ev = source.Event{}
				var out map[string]any
				norm.err = json.Unmarshal([]byte("{bad:"+canary), &out)
			},
			wantMsgSubstr:  "Source trigger normalization failed",
			wantClassValue: "error_class=json_syntax",
		},
		{
			name: "finalization error logs error_class without error text",
			setup: func(_ *fakeResolver, norm *fakeNormalizer) {
				norm.finalizeErr = errors.New("secret=" + canary)
			},
			wantMsgSubstr:  "Source trigger finalization failed",
			wantClassValue: "error_class=*errors.errorString",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			deps, _, res, norm, _, _, _, _, _ := newTestRouteHarness()
			tc.setup(res, norm)

			rec := postTestBody(deps, []byte(`{"secret":"`+canary+`"}`))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
			}

			logs := logBuf.String()
			if !strings.Contains(logs, tc.wantMsgSubstr) {
				t.Errorf("expected warn log %q, got: %s", tc.wantMsgSubstr, logs)
			}
			if !strings.Contains(logs, tc.wantClassValue) {
				t.Errorf("expected %q in logs, got: %s", tc.wantClassValue, logs)
			}
			if !strings.Contains(logs, "source_kind=fake") || !strings.Contains(logs, "delivery_id=deliv-1") {
				t.Errorf("expected source_kind and delivery_id in logs, got: %s", logs)
			}
			if strings.Contains(logs, canary) {
				t.Errorf("log leaked canary payload/secret: %s", logs)
			}
			if strings.Contains(rec.Body.String(), canary) {
				t.Errorf("HTTP response leaked canary payload/secret: %s", rec.Body.String())
			}
		})
	}
}

func TestRouteDeps_UnclassifiedVerifyErrorReturns500NoDetailNoSigAudit(t *testing.T) {
	const canary = "CANARY_SECRET_BACKEND_DETAIL_9460"
	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	deps, v, res, norm, _, sink, _, aud, met := newTestRouteHarness()
	v.err = errors.New("secret store unreachable: " + canary)

	rec := postTestBody(deps, []byte(`{"ok":true}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"internal_error"`) || !strings.Contains(rec.Body.String(), `"message":"internal server error"`) {
		t.Errorf("unexpected 500 body: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), canary) {
		t.Errorf("500 response leaked canary detail: %s", rec.Body.String())
	}
	if len(aud.sigFailures) != 0 || len(aud.receipts) != 0 {
		t.Errorf("unclassified verify error must not emit signature-failure or receipt audit, got sigFailures=%v receipts=%v", aud.sigFailures, aud.receipts)
	}
	if res.lifecycleCalls != 0 || norm.calls != 0 || sink.calls != 0 {
		t.Errorf("downstream stages must not run after verify failure")
	}
	if len(met.deliveries) != 1 || met.deliveries[0] != "fake:error" {
		t.Errorf("metrics = %v, want [fake:error]", met.deliveries)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "Source trigger verification failed") || !strings.Contains(logs, "error_class=*errors.errorString") {
		t.Errorf("expected warn log with error_class, got: %s", logs)
	}
	if strings.Contains(logs, canary) {
		t.Errorf("warn log leaked canary detail: %s", logs)
	}
}
