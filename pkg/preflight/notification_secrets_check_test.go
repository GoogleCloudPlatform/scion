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

package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
)

type notifPreflightFakeDB struct {
	rows []HubSettingRow
	err  error
}

func (f *notifPreflightFakeDB) HubSettings(_ context.Context, sections []string) ([]HubSettingRow, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []HubSettingRow
	for _, r := range f.rows {
		for _, s := range sections {
			if r.Section == s {
				out = append(out, r)
				break
			}
		}
	}
	return out, nil
}

func (f *notifPreflightFakeDB) Agents(context.Context) ([]agent.ProfileRefAgentRow, int, error) {
	return nil, 0, nil
}

func (f *notifPreflightFakeDB) Projects(context.Context) ([]agent.ProfileRefProject, error) {
	return nil, nil
}

func (f *notifPreflightFakeDB) Providers(context.Context, string) ([]agent.ProfileRefProvider, error) {
	return nil, nil
}

func (f *notifPreflightFakeDB) Broker(context.Context, string) (bool, bool, error) {
	return false, false, nil
}

func runNotifSecretsCheck(t *testing.T, db ReadOnlyQueries) Report {
	t.Helper()
	reg := NewRegistry()
	reg.Register(NotificationSecretsCheck())
	return reg.RunAll(context.Background(), Env{DB: db})
}

func TestNotificationSecretsCheck_CleanAndMigrated(t *testing.T) {
	t.Run("nil DB", func(t *testing.T) {
		rep := runNotifSecretsCheck(t, nil)
		if len(rep.Findings) != 0 {
			t.Fatalf("findings = %+v, want none", rep.Findings)
		}
	})

	t.Run("no notifications row", func(t *testing.T) {
		rep := runNotifSecretsCheck(t, &notifPreflightFakeDB{})
		if len(rep.Findings) != 0 {
			t.Fatalf("findings = %+v, want none", rep.Findings)
		}
	})

	t.Run("already migrated row", func(t *testing.T) {
		raw, err := json.Marshal(opsettings.NotificationsSettings{
			NotificationChannels: []config.V1NotificationChannelConfig{
				{ID: "ops-slack", Type: "slack", Params: map[string]string{"channel": "#ops"}},
				{ID: "ops-email", Type: "email", Params: map[string]string{"host": "smtp.example.test", "from": "a@b"}},
			},
			SecretVersions: map[string]map[string]int{
				"ops-slack": {"webhook_url": 1},
				"ops-email": {"password": 2},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		rep := runNotifSecretsCheck(t, &notifPreflightFakeDB{
			rows: []HubSettingRow{{Section: "notifications", Origin: opsettings.OriginManaged, Value: raw}},
		})
		if len(rep.Findings) != 0 {
			t.Fatalf("findings = %+v, want none", rep.Findings)
		}
	})
}

func TestNotificationSecretsCheck_FlagsUnmigratedPlaintextWithoutLeakingValues(t *testing.T) {
	secrets := []string{
		"https://hooks.slack.com/services/T00/B00/PREFLIGHTSECRET1",
		"Authorization: Bearer PREFLIGHTSECRET2",
		"PREFLIGHTSECRET3-UNKNOWN",
	}
	raw, err := json.Marshal(opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{
				Type: "slack",
				Params: map[string]string{
					"channel":     "#ops",
					"webhook_url": secrets[0],
				},
			},
			{
				ID:   "ops-hook",
				Type: "webhook",
				Params: map[string]string{
					"method":  "POST",
					"headers": secrets[1],
					"custom":  secrets[2],
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	origSlog := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	var logBuf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	}()

	rep := runNotifSecretsCheck(t, &notifPreflightFakeDB{
		rows: []HubSettingRow{{Section: "notifications", Origin: opsettings.OriginManaged, Value: raw}},
	})

	if rep.Blocking != 0 {
		t.Fatalf("blocking = %d, want 0 (unmigrated plaintext must warn, not block)", rep.Blocking)
	}
	if rep.Warnings != 1 || len(rep.Findings) != 1 {
		t.Fatalf("warnings=%d findings=%+v, want 1 warning", rep.Warnings, rep.Findings)
	}
	f := rep.Findings[0]
	if f.Code != NotificationSecretsCheckName+".plaintext_params" {
		t.Fatalf("code = %q, want %q", f.Code, NotificationSecretsCheckName+".plaintext_params")
	}
	if f.Severity != SeverityWarn {
		t.Fatalf("severity = %q, want %q", f.Severity, SeverityWarn)
	}
	wantSubjects := []string{
		"channel[0](slack):webhook_url",
		"ops-hook(webhook):custom",
		"ops-hook(webhook):headers",
	}
	if len(f.Subjects) != len(wantSubjects) {
		t.Fatalf("subjects = %v, want %v", f.Subjects, wantSubjects)
	}
	for i, w := range wantSubjects {
		if f.Subjects[i] != w {
			t.Fatalf("subjects[%d] = %q, want %q", i, f.Subjects[i], w)
		}
	}

	repJSON, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets {
		if bytes.Contains(repJSON, []byte(s)) {
			t.Fatalf("preflight report leaked secret %q", s)
		}
		if bytes.Contains(logBuf.Bytes(), []byte(s)) {
			t.Fatalf("preflight logs leaked secret %q", s)
		}
	}
}

func TestNotificationSecretsCheck_MalformedAndReadError(t *testing.T) {
	t.Run("malformed JSON warns without quoting raw value", func(t *testing.T) {
		const secretVal = "SUPER_SECRET_IN_MALFORMED_JSON"
		rep := runNotifSecretsCheck(t, &notifPreflightFakeDB{
			rows: []HubSettingRow{{
				Section: "notifications",
				Origin:  opsettings.OriginManaged,
				Value:   json.RawMessage(`{"notification_channels": "` + secretVal + `"`),
			}},
		})
		if rep.Blocking != 0 || rep.Warnings != 1 {
			t.Fatalf("blocking=%d warnings=%d findings=%+v, want 0/1", rep.Blocking, rep.Warnings, rep.Findings)
		}
		if rep.Findings[0].Code != NotificationSecretsCheckName+".malformed" {
			t.Fatalf("code = %q", rep.Findings[0].Code)
		}
		repJSON, _ := json.Marshal(rep)
		if bytes.Contains(repJSON, []byte(secretVal)) {
			t.Fatalf("report leaked raw malformed payload")
		}
	})

	t.Run("DB read error produces could_not_run", func(t *testing.T) {
		rep := runNotifSecretsCheck(t, &notifPreflightFakeDB{err: errors.New("db offline: sensitive-dsn-text")})
		if rep.Blocking != 1 || len(rep.Findings) != 1 {
			t.Fatalf("findings = %+v, want 1 block", rep.Findings)
		}
		if rep.Findings[0].Code != NotificationSecretsCheckName+".could_not_run" {
			t.Fatalf("code = %q", rep.Findings[0].Code)
		}
		repJSON, _ := json.Marshal(rep)
		if bytes.Contains(repJSON, []byte("sensitive-dsn-text")) {
			t.Fatalf("report leaked DB error text")
		}
	})
}
