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

package ruleengine

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
)

type panicFuncEnricher struct {
	fn func(step int, j JudgmentView) (map[string]any, error)
}

func (e panicFuncEnricher) Additions(step int, j JudgmentView) (map[string]any, error) {
	return e.fn(step, j)
}

func captureCallbackPanicLogs(t *testing.T) *recoverLogCapture {
	t.Helper()
	cap := &recoverLogCapture{}
	prevSlog := slog.Default()
	prevLogWriter := log.Writer()
	prevLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevLogWriter)
		log.SetFlags(prevLogFlags)
	})
	return cap
}

func mustFinishWithin(t *testing.T, label string, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v (deadlock)", label, d)
	}
}

func TestChainRunNext_ConsumerCallbackPanic(t *testing.T) {
	const (
		consumer    = "callback-panic-consumer"
		dialectName = "callback_panic_inline"
		secretBase  = "PANIC_SECRET_PAYLOAD_9886_"
	)

	cases := []struct {
		name         string
		performsIO   bool
		wantDomain   ChainDomainName
		wantCallback string
		secret       string
		enricher     func(secret string) Enricher
		policy       func(secret string) StepPolicy
		beforeNext   func(t *testing.T, eng *Engine)
	}{
		{
			name:         "enricher_panics",
			wantDomain:   DomainInline,
			wantCallback: "enricher",
			secret:       secretBase + "ENRICHER",
			enricher: func(secret string) Enricher {
				return panicFuncEnricher{fn: func(int, JudgmentView) (map[string]any, error) {
					panic(secret)
				}}
			},
		},
		{
			name:         "enricher_panics_io_domain",
			performsIO:   true,
			wantDomain:   DomainIO,
			wantCallback: "enricher",
			secret:       secretBase + "ENRICHER_IO",
			enricher: func(secret string) Enricher {
				return panicFuncEnricher{fn: func(int, JudgmentView) (map[string]any, error) {
					panic(secret)
				}}
			},
		},
		{
			name:         "policy_panics_after_inline_eval",
			wantDomain:   DomainInline,
			wantCallback: "policy",
			secret:       secretBase + "POLICY_INLINE",
			policy: func(secret string) StepPolicy {
				return func(StepOutcome) Control {
					panic(secret)
				}
			},
		},
		{
			name:         "policy_panics_on_enricher_error",
			wantDomain:   DomainInline,
			wantCallback: "policy",
			secret:       secretBase + "POLICY_ENRICHER_ERR",
			enricher: func(string) Enricher {
				return panicFuncEnricher{fn: func(int, JudgmentView) (map[string]any, error) {
					return nil, errors.New("enricher failed")
				}}
			},
			policy: func(secret string) StepPolicy {
				return func(StepOutcome) Control {
					panic(secret)
				}
			},
		},
		{
			name:         "policy_panics_on_dialect_readmission_error",
			wantDomain:   DomainInline,
			wantCallback: "policy",
			secret:       secretBase + "POLICY_READMISSION",
			policy: func(secret string) StepPolicy {
				return func(StepOutcome) Control {
					panic(secret)
				}
			},
			beforeNext: func(t *testing.T, eng *Engine) {
				t.Helper()
				require.NoError(t, eng.AllowConsumerDialects(consumer))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureCallbackPanicLogs(t)

			d := &panicTestDialect{
				name: dialectName,
				caps: Capabilities{
					PerformsIO:  tc.performsIO,
					ResultKinds: []Kind{KindFilter},
				},
			}
			eng := newRecoverTestEngine(t, consumer, d)
			c0, err := eng.Compile(context.Background(), dialectName, "step0", KindFilter, EnvironmentRef{Consumer: consumer})
			require.NoError(t, err)
			c1, err := eng.Compile(context.Background(), dialectName, "step1", KindFilter, EnvironmentRef{Consumer: consumer})
			require.NoError(t, err)

			var enr Enricher
			if tc.enricher != nil {
				enr = tc.enricher(tc.secret)
			}
			var pol StepPolicy
			if tc.policy != nil {
				pol = tc.policy(tc.secret)
			}

			dom := ChainDomains{
				Inline: Domain{Ctx: context.Background()},
				IO:     Domain{Ctx: context.Background()},
			}
			run, err := eng.NewChainRun(
				dom,
				Chain{Elements: []ChainElement{
					{Index: 0, Dialect: dialectName, Kind: KindFilter, Compiled: c0},
					{Index: 1, Dialect: dialectName, Kind: KindFilter, Compiled: c1},
				}},
				Input{},
				ChainLimits{},
				pol,
				enr,
				nil,
			)
			require.NoError(t, err)

			if tc.beforeNext != nil {
				tc.beforeNext(t, eng)
			}

			var (
				out      *StepOutcome
				pending  *PendingStep
				done     bool
				nextErr  error
				panicked any
			)
			func() {
				defer func() {
					panicked = recover()
				}()
				out, pending, done, nextErr = run.Next()
			}()
			require.Nil(t, panicked, "ChainRun.Next must not propagate consumer callback panic")
			require.NoError(t, nextErr)
			require.Nil(t, pending)
			require.True(t, done)
			require.NotNil(t, out)

			assert.Equal(t, 0, out.Index)
			assert.Equal(t, StepClassFailed, out.Class)
			assert.Equal(t, celengine.ReasonRuntime, out.Reason)
			assert.Equal(t, tc.wantDomain, out.Domain)
			assert.NotContains(t, out.Reason, tc.secret)
			assert.NotContains(t, out.RawTrace, tc.secret)

			var fErr *FailedError
			require.ErrorAs(t, out.Err, &fErr)
			assert.Equal(t, celengine.ReasonRuntime, fErr.Reason)
			require.Error(t, fErr.Cause)
			assert.Equal(t, "ruleengine: consumer callback panicked", fErr.Cause.Error())
			assert.NotContains(t, out.Err.Error(), tc.secret)
			assert.NotContains(t, fErr.Cause.Error(), tc.secret)

			// Follow-up calls must not deadlock on r.mu.
			mustFinishWithin(t, "second Next()", 2*time.Second, func() {
				out2, p2, done2, err2 := run.Next()
				assert.NoError(t, err2)
				assert.Nil(t, out2)
				assert.Nil(t, p2)
				assert.True(t, done2)
			})
			mustFinishWithin(t, "Resume()", 2*time.Second, func() {
				_, resErr := run.Resume()
				assert.Error(t, resErr)
			})
			mustFinishWithin(t, "Judgments()", 2*time.Second, func() {
				jv := run.Judgments()
				assert.Empty(t, jv.Steps())
			})
			mustFinishWithin(t, "Result()", 2*time.Second, func() {
				res, trace := run.Result()
				assert.True(t, res.Stopped)
				assert.Equal(t, 1, res.Through)
				require.Len(t, res.Steps, 1)
				assert.Equal(t, StepClassFailed, res.Steps[0].Class)
				assert.Equal(t, celengine.ReasonRuntime, res.Steps[0].Reason)
				assert.Equal(t, tc.wantDomain, res.Steps[0].Domain)
				assert.Equal(t, StepClassFailed, res.Deciding.Class)
				assert.Equal(t, celengine.ReasonRuntime, res.Deciding.Reason)
				assert.Equal(t, []int{1}, res.Unexecuted)

				encoded, encErr := EncodeChainTrace(trace, map[string]Capabilities{dialectName: d.caps}, 4096)
				require.NoError(t, encErr)
				assert.NotContains(t, string(encoded), tc.secret)
			})

			// Content-free server-side error log emitted once with identifiers only.
			allLogs := logs.String()
			assert.NotContains(t, allLogs, tc.secret, "logs must never contain panic payload")
			assert.NotContains(t, allLogs, "goroutine ", "logs must never contain stack trace")

			records := logs.Records(t)
			var matched []map[string]any
			for _, rec := range records {
				if msg, _ := rec["msg"].(string); msg == "ruleengine: consumer callback panic recovered" {
					matched = append(matched, rec)
				}
			}
			require.Len(t, matched, 1, "expected exactly one callback panic log record; got:\n%s", allLogs)
			assert.Equal(t, "ERROR", matched[0]["level"])
			assert.Equal(t, tc.wantCallback, matched[0]["callback"])
			assert.Equal(t, float64(0), matched[0]["step"])
			assert.Equal(t, dialectName, matched[0]["dialect"])
			assert.Equal(t, "string", matched[0]["panic_type"])
			_, hasPanic := matched[0]["panic"]
			assert.False(t, hasPanic)
			_, hasStack := matched[0]["stack"]
			assert.False(t, hasStack)
		})
	}
}

func TestChainRunNext_ConsumerCallbackPanic_PayloadTypes(t *testing.T) {
	const (
		consumer    = "callback-panic-types-consumer"
		dialectName = "callback_panic_types_inline"
		secret      = "PANIC_SECRET_NONSTRING_9886"
	)

	payloadCases := append(panicSentinelCases(secret), panicSentinelCase{
		name:          "nil_panic",
		val:           nil,
		wantPanicType: "*runtime.PanicNilError",
	})

	for _, tc := range payloadCases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureCallbackPanicLogs(t)
			d := &panicTestDialect{
				name: dialectName,
				caps: Capabilities{
					PerformsIO:  false,
					ResultKinds: []Kind{KindFilter},
				},
			}
			eng := newRecoverTestEngine(t, consumer, d)
			c0, err := eng.Compile(context.Background(), dialectName, "step0", KindFilter, EnvironmentRef{Consumer: consumer})
			require.NoError(t, err)

			run, err := eng.NewChainRun(
				ChainDomains{
					Inline: Domain{Ctx: context.Background()},
					IO:     Domain{Ctx: context.Background()},
				},
				Chain{Elements: []ChainElement{
					{Index: 0, Dialect: dialectName, Kind: KindFilter, Compiled: c0},
				}},
				Input{},
				ChainLimits{},
				func(StepOutcome) Control { panic(tc.val) },
				nil,
				nil,
			)
			require.NoError(t, err)

			out, pending, done, nextErr := run.Next()
			require.NoError(t, nextErr)
			require.Nil(t, pending)
			require.True(t, done)
			require.NotNil(t, out)
			assert.Equal(t, StepClassFailed, out.Class)
			assert.Equal(t, celengine.ReasonRuntime, out.Reason)

			var fErr *FailedError
			require.ErrorAs(t, out.Err, &fErr)
			assert.Equal(t, "ruleengine: consumer callback panicked", fErr.Cause.Error())
			assert.NotContains(t, out.Err.Error(), secret)
			assert.NotContains(t, fErr.Cause.Error(), secret)

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret)
			assert.NotContains(t, allLogs, "goroutine ")

			rec := findRecoverLogRecord(logs.Records(t), "ruleengine: consumer callback panic recovered")
			require.NotNil(t, rec)
			assert.Equal(t, tc.wantPanicType, rec["panic_type"])
		})
	}
}

func TestChainRunResume_ConsumerCallbackPanic(t *testing.T) {
	const (
		consumer    = "callback-panic-resume-consumer"
		dialectName = "callback_panic_io"
		secret      = "PANIC_SECRET_PAYLOAD_9886_RESUME_POLICY"
	)

	logs := captureCallbackPanicLogs(t)

	d := &panicTestDialect{
		name: dialectName,
		caps: Capabilities{
			PerformsIO:  true,
			ResultKinds: []Kind{KindFilter},
		},
	}
	eng := newRecoverTestEngine(t, consumer, d)
	c0, err := eng.Compile(context.Background(), dialectName, "step0", KindFilter, EnvironmentRef{Consumer: consumer})
	require.NoError(t, err)
	c1, err := eng.Compile(context.Background(), dialectName, "step1", KindFilter, EnvironmentRef{Consumer: consumer})
	require.NoError(t, err)

	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background()},
	}
	run, err := eng.NewChainRun(
		dom,
		Chain{Elements: []ChainElement{
			{Index: 0, Dialect: dialectName, Kind: KindFilter, Compiled: c0},
			{Index: 1, Dialect: dialectName, Kind: KindFilter, Compiled: c1},
		}},
		Input{},
		ChainLimits{},
		func(StepOutcome) Control {
			panic(secret)
		},
		nil,
		nil,
	)
	require.NoError(t, err)

	out, pending, done, nextErr := run.Next()
	require.NoError(t, nextErr)
	require.Nil(t, out)
	require.NotNil(t, pending)
	require.False(t, done)

	require.NoError(t, eng.EvaluatePending(pending))

	var (
		ctrl      Control
		resumeErr error
		panicked  any
	)
	func() {
		defer func() {
			panicked = recover()
		}()
		ctrl, resumeErr = run.Resume()
	}()
	require.Nil(t, panicked, "ChainRun.Resume must not propagate consumer callback panic")
	require.NoError(t, resumeErr)
	assert.True(t, ctrl.Stop)

	// Run must be done afterwards and follow-up calls must not block.
	mustFinishWithin(t, "Next() after Resume panic", 2*time.Second, func() {
		out2, p2, done2, err2 := run.Next()
		assert.NoError(t, err2)
		assert.Nil(t, out2)
		assert.Nil(t, p2)
		assert.True(t, done2)
	})
	mustFinishWithin(t, "second Resume()", 2*time.Second, func() {
		_, resErr := run.Resume()
		assert.Error(t, resErr)
	})
	mustFinishWithin(t, "Judgments()", 2*time.Second, func() {
		jv := run.Judgments()
		assert.Empty(t, jv.Steps())
	})
	mustFinishWithin(t, "Result()", 2*time.Second, func() {
		res, trace := run.Result()
		assert.True(t, res.Stopped)
		assert.Equal(t, 1, res.Through)
		require.Len(t, res.Steps, 1)

		step := res.Steps[0]
		assert.Equal(t, 0, step.Index)
		assert.Equal(t, StepClassFailed, step.Class)
		assert.Equal(t, celengine.ReasonRuntime, step.Reason)
		assert.Equal(t, DomainIO, step.Domain)
		assert.NotContains(t, step.Reason, secret)
		assert.NotContains(t, step.RawTrace, secret)

		var fErr *FailedError
		require.ErrorAs(t, step.Err, &fErr)
		assert.Equal(t, celengine.ReasonRuntime, fErr.Reason)
		require.Error(t, fErr.Cause)
		assert.Equal(t, "ruleengine: consumer callback panicked", fErr.Cause.Error())
		assert.NotContains(t, step.Err.Error(), secret)
		assert.NotContains(t, fErr.Cause.Error(), secret)

		assert.Equal(t, StepClassFailed, res.Deciding.Class)
		assert.Equal(t, celengine.ReasonRuntime, res.Deciding.Reason)
		assert.Equal(t, []int{1}, res.Unexecuted)

		encoded, encErr := EncodeChainTrace(trace, map[string]Capabilities{dialectName: d.caps}, 4096)
		require.NoError(t, encErr)
		assert.NotContains(t, string(encoded), secret)
	})

	// Content-free server-side error log emitted once with identifiers only.
	allLogs := logs.String()
	assert.NotContains(t, allLogs, secret, "logs must never contain panic payload")
	assert.NotContains(t, allLogs, "goroutine ", "logs must never contain stack trace")

	records := logs.Records(t)
	var matched []map[string]any
	for _, rec := range records {
		if msg, _ := rec["msg"].(string); msg == "ruleengine: consumer callback panic recovered" {
			matched = append(matched, rec)
		}
	}
	require.Len(t, matched, 1, "expected exactly one callback panic log record; got:\n%s", allLogs)
	assert.Equal(t, "ERROR", matched[0]["level"])
	assert.Equal(t, "policy", matched[0]["callback"])
	assert.Equal(t, float64(0), matched[0]["step"])
	assert.Equal(t, dialectName, matched[0]["dialect"])
	assert.Equal(t, "string", matched[0]["panic_type"])
	_, hasPanic := matched[0]["panic"]
	assert.False(t, hasPanic)
	_, hasStack := matched[0]["stack"]
	assert.False(t, hasStack)
}
