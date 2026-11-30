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

package enttest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

func TestNewClient_ForwardsEntOptions(t *testing.T) {
	var captured []string
	client := NewClient(t,
		ent.Log(func(args ...any) { captured = append(captured, fmt.Sprint(args...)) }),
		ent.Debug(),
	)

	// Reset anything logged during schema migration so the assertion proves
	// query-time SQL capture works with forwarded ent.Log/ent.Debug options.
	captured = nil

	if _, err := client.User.Query().Count(context.Background()); err != nil {
		t.Fatalf("count users: %v", err)
	}

	var sawSelect bool
	for _, line := range captured {
		if strings.Contains(line, "SELECT") && strings.Contains(line, "users") {
			sawSelect = true
			break
		}
	}
	if !sawSelect {
		t.Fatalf("expected ent.Debug/ent.Log options to capture SELECT on users; got %d log lines: %v", len(captured), captured)
	}
}
