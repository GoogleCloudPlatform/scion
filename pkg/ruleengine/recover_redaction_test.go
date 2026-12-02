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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
)

type recoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *recoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *recoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *recoverLogCapture) Records(t *testing.T) []map[string]any {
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

func captureRecoverLogs(t *testing.T) *recoverLogCapture {
	t.Helper()
	cap := &recoverLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func findRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type ruleenginePanicSecretPayload struct {
	Token string
}

type panicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func panicSentinelCases(secret string) []panicSentinelCase {
	return []panicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("dialect failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: ruleenginePanicSecretPayload{Token: secret}, wantPanicType: "ruleengine.ruleenginePanicSecretPayload"},
	}
}

func assertPanicLogRedacted(t *testing.T, logs *recoverLogCapture, secret, wantMsg, wantDialect, wantPanicType string) {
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

	panicRec := findRecoverLogRecord(records, wantMsg)
	require.NotNil(t, panicRec, "expected panic log record %q; got:\n%s", wantMsg, allLogs)
	assert.Equal(t, "ERROR", panicRec["level"])
	assert.Equal(t, wantDialect, panicRec["dialect"])
	assert.Equal(t, wantPanicType, panicRec["panic_type"])
}

type panicTestDialect struct {
	name           string
	caps           Capabilities
	panicOnCompile any
	panicOnEval    any
}

func (d *panicTestDialect) Name() string           { return d.name }
func (d *panicTestDialect) Declares() Capabilities { return d.caps }
func (d *panicTestDialect) Compile(_ context.Context, expr string, kind Kind, env EnvironmentRef) (Compiled, error) {
	if d.panicOnCompile != nil {
		panic(d.panicOnCompile)
	}
	return NewCompiled(env.Consumer, d.name, kind, expr), nil
}
func (d *panicTestDialect) Evaluate(_ context.Context, _ Compiled, _ Input, _ Budget) (Decision, error) {
	if d.panicOnEval != nil {
		panic(d.panicOnEval)
	}
	return Decision{Kind: KindFilter, Bool: true}, nil
}

func newRecoverTestEngine(t *testing.T, consumer string, d Dialect) *Engine {
	t.Helper()
	eng := NewEngine()
	require.NoError(t, eng.Register(d))
	grant := Grant(d.Name())
	if d.Declares().PerformsIO {
		grant = GrantIO(d.Name())
	}
	require.NoError(t, eng.AllowConsumerDialects(consumer, grant))
	return eng
}

func TestRecoverRedaction_EvaluateBatchCoreSafe(t *testing.T) {
	const secret = "scion_SECRET_BATCH_DIALECT_PANIC_9876543210"
	const dialectName = "batch_panic_redact"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)

			d := newFakeBatchDialect(dialectName, 16)
			d.evalBatchFn = func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
				panic(tc.val)
			}

			eng := newTestBatchEngine(t, d)
			eng.SetBatchingEnabled(func() bool { return true })

			dom := ChainDomains{
				Inline: Domain{Ctx: context.Background()},
				IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
			}
			runs := make([]*ChainRun, 2)
			pending := make([]*PendingStep, 2)
			for i := range runs {
				c := compileFakeSpec(t, eng, dialectName, KindJudgment, fakeBatchSpec{
					name: fmt.Sprintf("p%d", i), compatKey: "k", questions: 1, questionLimit: 16,
				})
				runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
			}

			_, err := eng.EvaluateBatch(pending)
			require.NoError(t, err)
			for i, r := range runs {
				_, err = r.Resume()
				require.NoError(t, err, "Resume[%d]", i)

				res, _ := r.Result()
				require.Len(t, res.Steps, 1)
				assert.Equal(t, StepClassFailed, res.Steps[0].Class)
				assert.Equal(t, ReasonEvalFailed, res.Steps[0].Reason)
				var fe *FailedError
				require.ErrorAs(t, res.Steps[0].Err, &fe)
				assert.ErrorIs(t, fe.Cause, errDialectPanic)
				assert.NotContains(t, res.Steps[0].Err.Error(), secret)
			}

			assertPanicLogRedacted(t, logs, secret, "ruleengine: batch dialect panic recovered", dialectName, tc.wantPanicType)
		})
	}
}

func TestRecoverRedaction_EvaluateInlineSafe(t *testing.T) {
	const secret = "scion_SECRET_INLINE_DIALECT_PANIC_9876543210"
	const dialectName = "inline_panic_redact"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)

			d := &panicTestDialect{
				name: dialectName,
				caps: Capabilities{
					PerformsIO:  false,
					MaxEvalTime: time.Second,
					ResultKinds: []Kind{KindFilter},
				},
				panicOnEval: tc.val,
			}
			consumer := "redact_inline_" + tc.name
			eng := newRecoverTestEngine(t, consumer, d)
			compiled, err := eng.CachedCompile(context.Background(), dialectName, celengine.CacheScope{Consumer: consumer, ID: "r1"}, "true", KindFilter, EnvironmentRef{Consumer: consumer, Name: "env"})
			require.NoError(t, err)

			dom := Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}}
			run, err := eng.NewChainRun(
				ChainDomains{Inline: dom, IO: dom},
				Chain{Elements: []ChainElement{{Index: 1, Compiled: compiled}}},
				Input{Activation: map[string]any{}},
				ChainLimits{MaxElements: 4, MaxTraceBytes: 4096},
				nil, nil, nil,
			)
			require.NoError(t, err)

			out, p, done, err := run.Next()
			require.NoError(t, err)
			assert.Nil(t, p)
			assert.True(t, done)
			require.NotNil(t, out)
			assert.Equal(t, StepClassFailed, out.Class)
			assert.Equal(t, ReasonEvalFailed, out.Reason)
			var fe *FailedError
			require.ErrorAs(t, out.Err, &fe)
			assert.ErrorIs(t, fe.Cause, errDialectPanic)
			assert.NotContains(t, out.Err.Error(), secret)

			assertPanicLogRedacted(t, logs, secret, "ruleengine: inline dialect panic recovered", dialectName, tc.wantPanicType)
		})
	}
}

func TestRecoverRedaction_CompileAndEvaluateSource(t *testing.T) {
	const secret = "scion_SECRET_INLINE_COMPILE_PANIC_9876543210"
	const dialectName = "inline_compile_panic_redact"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)

			d := &panicTestDialect{
				name: dialectName,
				caps: Capabilities{
					PerformsIO:  false,
					MaxEvalTime: time.Second,
					ResultKinds: []Kind{KindFilter},
				},
				panicOnCompile: tc.val,
			}
			consumer := "redact_compile_" + tc.name
			eng := newRecoverTestEngine(t, consumer, d)

			compileBudget := NewBudgetTracker(5 * time.Second)
			var missCount atomic.Int32
			dom := Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}}
			run, err := eng.NewChainRun(
				ChainDomains{Inline: dom, IO: dom},
				Chain{Elements: []ChainElement{{
					Index:   1,
					Dialect: dialectName,
					Kind:    KindFilter,
					Source: &ChainElementSource{
						Expr:          fmt.Sprintf("expr_%s", tc.name),
						Scope:         celengine.CacheScope{Consumer: consumer, ID: "r1"},
						Kind:          KindFilter,
						EnvRef:        EnvironmentRef{Consumer: consumer, Name: "env"},
						CompileBudget: compileBudget,
						OnCompileMiss: func(string) { missCount.Add(1) },
					},
				}}},
				Input{Activation: map[string]any{}},
				ChainLimits{MaxElements: 4, MaxTraceBytes: 4096},
				nil, nil, nil,
			)
			require.NoError(t, err)

			out, p, done, err := run.Next()
			require.NoError(t, err)
			assert.Nil(t, p)
			assert.True(t, done)
			require.NotNil(t, out)
			assert.Equal(t, StepClassFailed, out.Class)
			assert.Equal(t, ReasonEvalFailed, out.Reason)
			assert.Equal(t, int32(1), missCount.Load())
			var fe *FailedError
			require.ErrorAs(t, out.Err, &fe)
			assert.ErrorIs(t, fe.Cause, errDialectPanic)
			assert.NotContains(t, out.Err.Error(), secret)

			assertPanicLogRedacted(t, logs, secret, "ruleengine: inline dialect compile panic recovered", dialectName, tc.wantPanicType)
		})
	}
}

func TestRecoverRedaction_EvaluateCoreSafe(t *testing.T) {
	const secret = "scion_SECRET_IO_DIALECT_PANIC_9876543210"
	const dialectName = "io_panic_redact"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)

			d := &panicTestDialect{
				name: dialectName,
				caps: Capabilities{
					PerformsIO:  true,
					MaxEvalTime: time.Second,
					ResultKinds: []Kind{KindFilter},
				},
				panicOnEval: tc.val,
			}
			consumer := "redact_io_" + tc.name
			eng := newRecoverTestEngine(t, consumer, d)
			compiled, err := eng.CachedCompile(context.Background(), dialectName, celengine.CacheScope{Consumer: consumer, ID: "r1"}, "true", KindFilter, EnvironmentRef{Consumer: consumer, Name: "env"})
			require.NoError(t, err)

			dom := Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}}
			run, err := eng.NewChainRun(
				ChainDomains{Inline: dom, IO: dom},
				Chain{Elements: []ChainElement{{Index: 1, Compiled: compiled}}},
				Input{Activation: map[string]any{}},
				ChainLimits{MaxElements: 4, MaxTraceBytes: 4096},
				nil, nil, nil,
			)
			require.NoError(t, err)

			_, p, done, err := run.Next()
			require.NoError(t, err)
			assert.False(t, done)
			require.NotNil(t, p)

			require.NoError(t, eng.EvaluatePending(p))
			_, err = run.Resume()
			require.NoError(t, err)

			res, _ := run.Result()
			require.Len(t, res.Steps, 1)
			assert.Equal(t, StepClassFailed, res.Steps[0].Class)
			assert.Equal(t, ReasonEvalFailed, res.Steps[0].Reason)
			var fe *FailedError
			require.ErrorAs(t, res.Steps[0].Err, &fe)
			assert.ErrorIs(t, fe.Cause, errDialectPanic)
			assert.NotContains(t, res.Steps[0].Err.Error(), secret)

			assertPanicLogRedacted(t, logs, secret, "ruleengine: dialect panic recovered", dialectName, tc.wantPanicType)
		})
	}
}
