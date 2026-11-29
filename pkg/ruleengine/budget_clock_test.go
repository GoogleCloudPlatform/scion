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
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubClockDialect struct {
	onEval func()
}

func (s *stubClockDialect) Name() string { return "stub_clock" }
func (s *stubClockDialect) Declares() Capabilities {
	return Capabilities{ResultKinds: []Kind{KindFilter}}
}
func (s *stubClockDialect) Compile(_ context.Context, _ string, k Kind, env EnvironmentRef) (Compiled, error) {
	return NewCompiled(env.Consumer, s.Name(), k, "ok"), nil
}
func (s *stubClockDialect) Evaluate(_ context.Context, _ Compiled, _ Input, _ Budget) (Decision, error) {
	if s.onEval != nil {
		s.onEval()
	}
	return Decision{Kind: KindFilter, Bool: true}, nil
}

// TestBudgetNowFn_DefaultAndInjectedClock pins that a zero Budget defaults
// nowFn() to time.Now and that an injected Budget.Now clock is what
// evaluateCore charges to BudgetTracker (triggers-arch optional on G2).
func TestBudgetNowFn_DefaultAndInjectedClock(t *testing.T) {
	defaultFn := (Budget{}).nowFn()
	assert.Equal(t,
		reflect.ValueOf(time.Now).Pointer(),
		reflect.ValueOf(defaultFn).Pointer(),
		"zero Budget.nowFn() must default to time.Now",
	)

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	d := &stubClockDialect{
		onEval: func() {
			now = now.Add(37 * time.Millisecond)
		},
	}

	eng := NewEngine()
	require.NoError(t, eng.Register(d))
	require.NoError(t, eng.AllowConsumerDialects("clock_test", Grant(d.Name())))

	compiled, err := eng.Compile(context.Background(), d.Name(), "true", KindFilter, EnvironmentRef{Consumer: "clock_test"})
	require.NoError(t, err)

	tracker := NewBudgetTracker(time.Second)
	dec, err := eng.Evaluate(context.Background(), compiled, Input{}, Budget{
		Tracker: tracker,
		Now:     func() time.Time { return now },
	})
	require.NoError(t, err)
	assert.True(t, dec.Bool)
	assert.Equal(t, 37*time.Millisecond, tracker.Spent(), "BudgetTracker must be charged from injected Budget.Now")
}
