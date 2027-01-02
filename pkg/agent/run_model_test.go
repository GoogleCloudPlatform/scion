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

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// builtinAlias returns the embedded harness's concrete model for alias,
// failing the test when the table does not resolve it, so the assertions
// below cannot pass vacuously and survive routine model bumps.
func builtinAlias(t *testing.T, harnessName, alias string) string {
	t.Helper()
	v := harness.DefaultModelAliases(harnessName)[alias]
	if v == "" || v == alias {
		t.Fatalf("built-in %s alias %q = %q, want a concrete model", harnessName, alias, v)
	}
	return v
}

// TestResolveEffectiveModel: the one effective model (ptone/scion#3914) is
// SCION_MODEL from the start env when set, else the broker's config model,
// with any size alias resolved. The broker's config model never replaces a
// SCION_MODEL value.
func TestResolveEffectiveModel(t *testing.T) {
	claudeLarge := builtinAlias(t, "claude", "large")
	claudeMedium := builtinAlias(t, "claude", "medium")
	hcAliases := map[string]string{"large": "hc-large-model", "medium": "hc-medium-model"}

	tests := []struct {
		name        string
		envModel    string
		cfg         *api.ScionConfig
		hcAliases   map[string]string
		harnessName string
		want        string
	}{
		{
			name:     "hub-resolved SCION_MODEL beats a broker harness-config default",
			envModel: "project-model",
			cfg:      &api.ScionConfig{Model: "broker-default-model"},
			want:     "project-model",
		},
		{
			name:     "explicit --env SCION_MODEL beats the config model",
			envModel: "env-model",
			cfg:      &api.ScionConfig{Model: "template-model"},
			want:     "env-model",
		},
		{
			name: "no SCION_MODEL: the broker config model (no hub-resolved model)",
			cfg:  &api.ScionConfig{Model: "template-model"},
			want: "template-model",
		},
		{
			name:        "no SCION_MODEL: a config alias is resolved",
			cfg:         &api.ScionConfig{Model: "large"},
			harnessName: "claude",
			want:        claudeLarge,
		},
		{
			name: "nothing set: no model",
			cfg:  &api.ScionConfig{},
			want: "",
		},
		{
			name: "nil config, no env: no model",
			want: "",
		},
		{
			name:      "leaked alias resolves through the on-disk harness-config aliases",
			envModel:  "large",
			cfg:       &api.ScionConfig{Model: "large"},
			hcAliases: hcAliases,
			want:      "hc-large-model",
		},
		{
			// The pre-#3914 safety net swapped in cfg.Model here, which
			// was the broker's medium default: the wrong tier.
			name:        "leaked alias never takes a differing broker config model",
			envModel:    "large",
			cfg:         &api.ScionConfig{Model: claudeMedium},
			harnessName: "claude",
			want:        claudeLarge,
		},
		{
			name:        "uppercase shorthand alias resolves through the built-in table",
			envModel:    "L",
			harnessName: "claude",
			want:        claudeLarge,
		},
		{
			name:        "on-disk aliases take precedence over the built-in table",
			envModel:    "medium",
			hcAliases:   hcAliases,
			harnessName: "claude",
			want:        "hc-medium-model",
		},
		{
			name:        "alias missing from on-disk aliases falls back to the built-in table",
			envModel:    "large",
			hcAliases:   map[string]string{"small": "hc-small"},
			harnessName: "claude",
			want:        claudeLarge,
		},
		{
			// A non-canonical spelling must not stop at the partial
			// on-disk table's normalized miss.
			name:        "shorthand alias missing from on-disk aliases falls back to the built-in table",
			envModel:    "L",
			hcAliases:   map[string]string{"small": "hc-small"},
			harnessName: "claude",
			want:        claudeLarge,
		},
		{
			name:        "XL shorthand resolves through the built-in table",
			envModel:    "XL",
			hcAliases:   map[string]string{"small": "hc-small"},
			harnessName: "claude",
			want:        builtinAlias(t, "claude", "extra-large"),
		},
		{
			name:        "unresolvable alias is returned normalized",
			envModel:    "L",
			harnessName: "not-a-real-harness",
			want:        "large",
		},
		{
			name:        "unresolvable alias is returned unchanged",
			envModel:    "large",
			harnessName: "not-a-real-harness",
			want:        "large",
		},
		{
			name:     "concrete model is never altered",
			envModel: "gemini-3.6-flash",
			cfg:      &api.ScionConfig{Model: "gemini-3.1-pro-preview"},
			want:     "gemini-3.6-flash",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveEffectiveModel(tt.envModel, tt.cfg, tt.hcAliases, tt.harnessName); got != tt.want {
				t.Errorf("resolveEffectiveModel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveEffectiveModelWithLevel_AndFillBrokerThinkingLevel(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	t.Run("builtin antigravity alias resolves model and level", func(t *testing.T) {
		model, lvl := resolveEffectiveModelWithLevel("xl", nil, "", nil, nil, "antigravity")
		if model != "gemini-4-neon" {
			t.Fatalf("model = %q, want gemini-4-neon", model)
		}
		if lvl == nil || *lvl != 75 {
			t.Fatalf("level = %v, want 75", lvl)
		}
	})

	t.Run("on-disk aliases without levels do not borrow builtin levels (pairing rule)", func(t *testing.T) {
		hcAliases := map[string]string{"extra-large": "gemini-4-neon-high"}
		model, lvl := resolveEffectiveModelWithLevel("xl", nil, "", hcAliases, nil, "antigravity")
		if model != "gemini-4-neon-high" {
			t.Fatalf("model = %q, want gemini-4-neon-high", model)
		}
		if lvl != nil {
			t.Fatalf("level = %d, want nil", *lvl)
		}
	})

	t.Run("on-disk aliases paired with on-disk levels", func(t *testing.T) {
		hcAliases := map[string]string{"extra-large": "custom-neon"}
		hcLevels := map[string]int{"extra-large": 80}
		model, lvl := resolveEffectiveModelWithLevel("xl", nil, "", hcAliases, hcLevels, "antigravity")
		if model != "custom-neon" {
			t.Fatalf("model = %q, want custom-neon", model)
		}
		if lvl == nil || *lvl != 80 {
			t.Fatalf("level = %v, want 80", lvl)
		}
	})

	t.Run("concrete model returns nil level", func(t *testing.T) {
		model, lvl := resolveEffectiveModelWithLevel("gemini-4-neon", nil, "", nil, nil, "antigravity")
		if model != "gemini-4-neon" || lvl != nil {
			t.Fatalf("got (%q, %v), want (gemini-4-neon, nil)", model, lvl)
		}
	})

	t.Run("empty envModel and cfg.Model fall back to hcDefaultModel resolved through hcAliases", func(t *testing.T) {
		hcAliases := map[string]string{"medium": "custom-helium"}
		hcLevels := map[string]int{"medium": 50}
		model, lvl := resolveEffectiveModelWithLevel("", &api.ScionConfig{}, "medium", hcAliases, hcLevels, "antigravity")
		if model != "custom-helium" {
			t.Fatalf("model = %q, want custom-helium", model)
		}
		if lvl == nil || *lvl != 50 {
			t.Fatalf("level = %v, want 50", lvl)
		}
	})

	t.Run("cfg.Model takes precedence over hcDefaultModel", func(t *testing.T) {
		hcAliases := map[string]string{"medium": "custom-helium", "large": "custom-neon"}
		model, _ := resolveEffectiveModelWithLevel("", &api.ScionConfig{Model: "large"}, "medium", hcAliases, nil, "antigravity")
		if model != "custom-neon" {
			t.Fatalf("model = %q, want custom-neon", model)
		}
	})

	t.Run("envModel takes precedence over hcDefaultModel", func(t *testing.T) {
		hcAliases := map[string]string{"medium": "custom-helium"}
		model, _ := resolveEffectiveModelWithLevel("gemini-4-neon", &api.ScionConfig{}, "medium", hcAliases, nil, "antigravity")
		if model != "gemini-4-neon" {
			t.Fatalf("model = %q, want gemini-4-neon", model)
		}
	})

	t.Run("fillBrokerThinkingLevelEnv fills when empty", func(t *testing.T) {
		env := map[string]string{}
		fillBrokerThinkingLevelEnv(env, nil, intPtr(75))
		if env["SCION_THINKING_LEVEL"] != "75" {
			t.Fatalf("SCION_THINKING_LEVEL = %q, want 75", env["SCION_THINKING_LEVEL"])
		}
	})

	t.Run("fillBrokerThinkingLevelEnv never overrides hub-sent SCION_THINKING_LEVEL", func(t *testing.T) {
		env := map[string]string{"SCION_THINKING_LEVEL": "25"}
		fillBrokerThinkingLevelEnv(env, &api.ScionConfig{ThinkingLevel: intPtr(50)}, intPtr(75))
		if env["SCION_THINKING_LEVEL"] != "25" {
			t.Fatalf("SCION_THINKING_LEVEL = %q, want 25 (hub-sent must win)", env["SCION_THINKING_LEVEL"])
		}
	})

	t.Run("fillBrokerThinkingLevelEnv keeps finalScionCfg.ThinkingLevel over alias floor", func(t *testing.T) {
		env := map[string]string{}
		fillBrokerThinkingLevelEnv(env, &api.ScionConfig{ThinkingLevel: intPtr(50)}, intPtr(75))
		if env["SCION_THINKING_LEVEL"] != "50" {
			t.Fatalf("SCION_THINKING_LEVEL = %q, want 50", env["SCION_THINKING_LEVEL"])
		}
	})
}

func TestModelCommandArgs(t *testing.T) {
	if got := modelCommandArgs("", []string{"--x"}); len(got) != 1 || got[0] != "--x" {
		t.Errorf("empty model: got %v, want [--x]", got)
	}
	got := modelCommandArgs("m1", []string{"--x"})
	want := []string{"--model", "m1", "--x"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// TestHarnessArgvModelMatchesSCIONModel: for claude, codex, gemini-cli and
// antigravity, the --model value in the harness command line equals
// SCION_MODEL, including when the broker's own config carries a different
// (default) model.
func TestHarnessArgvModelMatchesSCIONModel(t *testing.T) {
	for _, name := range []string{"claude", "codex", "gemini-cli", "antigravity"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := config.SeedHarnessConfigFromDir(dir, harnessesEmbed.FS, name, false); err != nil {
				t.Fatalf("SeedHarnessConfigFromDir: %v", err)
			}
			resolved, err := harness.Resolve(context.Background(), harness.ResolveOptions{Name: name, ConfigDirPath: dir})
			if err != nil {
				t.Fatalf("harness.Resolve: %v", err)
			}
			brokerCfg := &api.ScionConfig{Model: "broker-default-model", CommandArgs: []string{"--user-arg"}}
			cases := map[string]string{
				"hub-resolved model":  "hub-resolved-model",
				"leaked alias":        "large",
				"broker config model": "",
			}
			for label, hubModel := range cases {
				env := map[string]string{}
				if hubModel != "" {
					env["SCION_MODEL"] = hubModel
				}
				model := resolveEffectiveModel(env["SCION_MODEL"], brokerCfg, resolved.Config.ModelAliases, name)
				if model != "" {
					env["SCION_MODEL"] = model
				}
				argv := resolved.Harness.GetCommand("do the task", false, modelCommandArgs(model, brokerCfg.CommandArgs))
				got, ok := argvModel(argv)
				if !ok {
					t.Fatalf("%s: no --model in argv %v", label, argv)
				}
				if got != env["SCION_MODEL"] {
					t.Errorf("%s: argv --model %q != SCION_MODEL %q (argv %v)", label, got, env["SCION_MODEL"], argv)
				}
				if got == "large" {
					t.Errorf("%s: alias reached the harness verbatim", label)
				}
				if hubModel != "" && got == "broker-default-model" {
					t.Errorf("%s: broker default overrode the hub-resolved model", label)
				}
			}
		})
	}
}

func TestResumeEffectiveModelFallback_CarriesModelFlag(t *testing.T) {
	dir := t.TempDir()
	if err := config.SeedHarnessConfigFromDir(dir, harnessesEmbed.FS, "antigravity", false); err != nil {
		t.Fatalf("SeedHarnessConfigFromDir: %v", err)
	}
	resolved, err := harness.Resolve(context.Background(), harness.ResolveOptions{Name: "antigravity", ConfigDirPath: dir})
	if err != nil {
		t.Fatalf("harness.Resolve: %v", err)
	}
	if resolved.Config.Model == "" {
		t.Fatal("expected antigravity harness config to declare a default model")
	}
	wantModel := config.ResolveModelAlias(resolved.Config.Model, resolved.Config.ModelAliases)
	if wantModel == "" || wantModel == resolved.Config.Model {
		t.Fatalf("expected antigravity default model %q to resolve to a concrete model, got %q", resolved.Config.Model, wantModel)
	}

	// Simulate resume with empty SCION_MODEL and legacy scion-agent.json lacking model.
	effectiveModel, _ := resolveEffectiveModelWithLevel(
		"",
		&api.ScionConfig{},
		resolved.Config.Model,
		resolved.Config.ModelAliases,
		resolved.Config.ModelAliasThinkingLevels,
		"antigravity",
	)
	if effectiveModel != wantModel {
		t.Fatalf("effectiveModel = %q, want %q", effectiveModel, wantModel)
	}

	argv := resolved.Harness.GetCommand("", true, modelCommandArgs(effectiveModel, nil))
	gotModel, ok := argvModel(argv)
	if !ok {
		t.Fatalf("resume argv %v missing --model flag", argv)
	}
	if gotModel != wantModel {
		t.Errorf("resume argv --model = %q, want %q (argv=%v)", gotModel, wantModel, argv)
	}
	hasContinue := false
	for _, arg := range argv {
		if arg == "-continue" {
			hasContinue = true
			break
		}
	}
	if !hasContinue {
		t.Errorf("resume argv %v missing -continue", argv)
	}
}

// argvModel returns the value following the single --model flag in argv.
func argvModel(argv []string) (string, bool) {
	val, found := "", false
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "--model" {
			if found {
				return "", false
			}
			val, found = argv[i+1], true
		}
	}
	return val, found
}

// modelTestHC is a project harness-config whose own model (the broker's
// harness-config default) differs from every hub-resolved model below.
// It uses a non-generic declarative CLI with command.base so --model is passed
// on argv (generic/shell harnesses do not take --model).
const modelTestHC = "harness: custom-cli\nimage: scion-base:test\nuser: scion\ncommand:\n  base: [\"custom-cli\"]\nmodel: broker-default-model\nmodel_aliases:\n  large: hc-large-model\n"

// TestStart_ArgvModelAndSCIONModelAgree runs Start and captures the
// runtime.RunConfig it launches: the harness argv --model (CommandArgs) and
// the container env SCION_MODEL carry the same model, the hub-resolved one
// when the start env has it (ptone/scion#3914). Before the fix, argv was
// built from the broker's own config (here the harness-config default).
func TestStart_ArgvModelAndSCIONModelAgree(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "hub-resolved SCION_MODEL", env: map[string]string{"SCION_MODEL": "hub-model"}, want: "hub-model"},
		{name: "explicit --env SCION_MODEL", env: map[string]string{"SCION_MODEL": "env-model"}, want: "env-model"},
		{name: "broker config only (no SCION_MODEL)", want: "broker-default-model"},
		{name: "leaked alias resolved through the harness-config aliases", env: map[string]string{"SCION_MODEL": "large"}, want: "hc-large-model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newPolicyTestEnv(t)
			e.projectHC(t, "hc-model", modelTestHC)
			var runCfg runtime.RunConfig
			runs := 0
			mgr := NewManager(&runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
					runs++
					runCfg = cfg
					return "mock-id", nil
				},
			})
			env := map[string]string{}
			for k, v := range tc.env {
				env[k] = v
			}
			const name = "model-agent"
			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name: name, ProjectPath: e.scion, HarnessConfig: "hc-model", NoAuth: true, Env: env,
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if runs != 1 {
				t.Fatalf("runtime Run called %d times, want 1", runs)
			}
			argv, ok := argvModel(runCfg.CommandArgs)
			if !ok {
				t.Fatalf("no single --model in CommandArgs %v", runCfg.CommandArgs)
			}
			envModel, found := "", 0
			for _, kv := range runCfg.Env {
				if v, ok := strings.CutPrefix(kv, "SCION_MODEL="); ok {
					envModel = v
					found++
				}
			}
			if found != 1 {
				t.Fatalf("SCION_MODEL appears %d times in the run env, want 1", found)
			}
			if argv != tc.want || envModel != tc.want {
				t.Errorf("argv --model = %q, SCION_MODEL = %q; want both %q", argv, envModel, tc.want)
			}

			// The effective model is not written into the agent's stored
			// config: a hub-resolved value never becomes agent config.
			if tc.env["SCION_MODEL"] != "" {
				data, err := os.ReadFile(filepath.Join(e.scion, "agents", name, "scion-agent.json"))
				if err != nil {
					t.Fatalf("read scion-agent.json: %v", err)
				}
				var stored struct {
					Model string `json:"model"`
				}
				if err := json.Unmarshal(data, &stored); err != nil {
					t.Fatalf("parse scion-agent.json: %v", err)
				}
				if stored.Model == tc.want {
					t.Errorf("scion-agent.json model = %q: the effective model was persisted", stored.Model)
				}
			}
		})
	}
}

// TestStart_AntigravityDefaultModelAndPrecedence guards ptone/scion#9679:
// starting an Antigravity agent with the embedded harness-config passes
// --model <medium alias> on argv even when no --model is supplied, while an
// explicit model (SCION_MODEL) still wins over template and harness defaults.
func TestStart_AntigravityDefaultModelAndPrecedence(t *testing.T) {
	wantMedium := builtinAlias(t, "antigravity", "medium")
	wantLarge := builtinAlias(t, "antigravity", "large")

	cases := []struct {
		name      string
		env       map[string]string
		template  string
		wantModel string
	}{
		{
			name:      "default passes medium alias via --model",
			wantModel: wantMedium,
		},
		{
			name:      "explicit SCION_MODEL alias wins over default",
			env:       map[string]string{"SCION_MODEL": "large"},
			wantModel: wantLarge,
		},
		{
			name:      "explicit SCION_MODEL concrete ID wins over default",
			env:       map[string]string{"SCION_MODEL": "gemini-custom-model"},
			wantModel: "gemini-custom-model",
		},
		{
			name:      "template model wins over harness default",
			template:  "model: large\n",
			wantModel: wantLarge,
		},
		{
			name:      "explicit SCION_MODEL wins over template model",
			env:       map[string]string{"SCION_MODEL": "gemini-explicit-model"},
			template:  "model: large\n",
			wantModel: "gemini-explicit-model",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newPolicyTestEnv(t)
			hcDir := filepath.Join(e.scion, "harness-configs", "antigravity")
			if err := config.SeedHarnessConfigFromDir(hcDir, harnessesEmbed.FS, "antigravity", false); err != nil {
				t.Fatalf("SeedHarnessConfigFromDir(antigravity): %v", err)
			}
			tplName := ""
			if tc.template != "" {
				tplName = "custom-tpl"
				tplDir := filepath.Join(e.scion, "templates", tplName)
				if err := os.MkdirAll(tplDir, 0755); err != nil {
					t.Fatalf("mkdir template: %v", err)
				}
				if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte(tc.template), 0644); err != nil {
					t.Fatalf("write scion-agent.yaml: %v", err)
				}
			}

			var runCfg runtime.RunConfig
			runs := 0
			mgr := NewManager(&runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
					runs++
					runCfg = cfg
					return "mock-id", nil
				},
			})
			env := map[string]string{}
			for k, v := range tc.env {
				env[k] = v
			}
			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name:          "agy-model-agent",
				ProjectPath:   e.scion,
				HarnessConfig: "antigravity",
				Template:      tplName,
				NoAuth:        true,
				Env:           env,
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if runs != 1 {
				t.Fatalf("runtime Run called %d times, want 1", runs)
			}
			gotArgv, ok := argvModel(runCfg.CommandArgs)
			if !ok {
				t.Fatalf("no single --model in CommandArgs %v", runCfg.CommandArgs)
			}
			gotEnv := ""
			for _, kv := range runCfg.Env {
				if v, ok := strings.CutPrefix(kv, "SCION_MODEL="); ok {
					gotEnv = v
				}
			}
			if gotArgv != tc.wantModel || gotEnv != tc.wantModel {
				t.Errorf("argv --model = %q, SCION_MODEL = %q; want both %q (CommandArgs=%v)",
					gotArgv, gotEnv, tc.wantModel, runCfg.CommandArgs)
			}
		})
	}
}

func TestResolveEffectiveModelWithLevel_AutoNativeAndFallback(t *testing.T) {
	t.Run("copilot native auto resolves to explicit --model auto", func(t *testing.T) {
		model, lvl := resolveEffectiveModelWithLevel("auto", nil, "auto", nil, nil, "copilot")
		if model != "auto" || lvl != nil {
			t.Fatalf("copilot auto = (%q, %v), want (%q, nil)", model, lvl, "auto")
		}
		args := modelCommandArgs(model, []string{"-i", "hi"})
		if len(args) < 2 || args[0] != "--model" || args[1] != "auto" {
			t.Fatalf("modelCommandArgs(auto) = %v, want [--model auto ...]", args)
		}
	})

	t.Run("gemini-cli native auto resolves to auto", func(t *testing.T) {
		model, lvl := resolveEffectiveModelWithLevel("", nil, "auto", nil, nil, "gemini-cli")
		if model != "auto" || lvl != nil {
			t.Fatalf("gemini-cli auto = (%q, %v), want (%q, nil)", model, lvl, "auto")
		}
	})

	t.Run("antigravity auto falls back to medium with medium thinking level", func(t *testing.T) {
		wantModel := harness.DefaultModelAliases("antigravity")["medium"]
		model, lvl := resolveEffectiveModelWithLevel("auto", nil, "", nil, nil, "antigravity")
		if model != wantModel {
			t.Fatalf("antigravity auto model = %q, want %q", model, wantModel)
		}
		if lvl == nil || *lvl != 50 {
			t.Fatalf("antigravity auto thinking level = %v, want 50", lvl)
		}
	})

	t.Run("explicit on-disk auto:auto is not overwritten by built-in medium fallback", func(t *testing.T) {
		hcAliases := map[string]string{"auto": "auto", "medium": "custom-medium"}
		model, lvl := resolveEffectiveModelWithLevel("auto", nil, "", hcAliases, nil, "claude")
		if model != "auto" || lvl != nil {
			t.Fatalf("explicit on-disk auto:auto = (%q, %v), want (%q, nil)", model, lvl, "auto")
		}
	})

	t.Run("stale on-disk table without auto preserves native auto on gemini-cli and copilot", func(t *testing.T) {
		for _, tc := range []struct {
			harness string
			medium  string
		}{
			{harness: "gemini-cli", medium: "gemini-3.6-flash"},
			{harness: "copilot", medium: "claude-sonnet-5.5"},
		} {
			stale := map[string]string{"small": "s", "medium": tc.medium, "large": "l"}
			model, lvl := resolveEffectiveModelWithLevel("auto", nil, "", stale, nil, tc.harness)
			if model != "auto" || lvl != nil {
				t.Errorf("%s stale on-disk auto = (%q, %v), want (%q, nil)", tc.harness, model, lvl, "auto")
			}
		}
	})

	t.Run("stale on-disk table without auto falls back to medium on claude and antigravity", func(t *testing.T) {
		claudeStale := map[string]string{"medium": "custom-claude-medium"}
		model, lvl := resolveEffectiveModelWithLevel("auto", nil, "", claudeStale, nil, "claude")
		if model != "custom-claude-medium" || lvl != nil {
			t.Errorf("claude stale on-disk auto = (%q, %v), want (%q, nil)", model, lvl, "custom-claude-medium")
		}

		agyStale := map[string]string{"medium": "custom-agy-medium"}
		agyLevels := map[string]int{"medium": 45}
		model, lvl = resolveEffectiveModelWithLevel("auto", nil, "", agyStale, agyLevels, "antigravity")
		if model != "custom-agy-medium" || lvl == nil || *lvl != 45 {
			t.Errorf("antigravity stale on-disk auto = (%q, %v), want (%q, 45)", model, lvl, "custom-agy-medium")
		}
	})

	t.Run("explicit on-disk auto override wins over built-in auto", func(t *testing.T) {
		hcAliases := map[string]string{"auto": "custom-gemini-router", "medium": "gemini-3.6-flash"}
		model, lvl := resolveEffectiveModelWithLevel("auto", nil, "", hcAliases, nil, "gemini-cli")
		if model != "custom-gemini-router" || lvl != nil {
			t.Fatalf("explicit on-disk auto override = (%q, %v), want (%q, nil)", model, lvl, "custom-gemini-router")
		}
	})
}

// TestStart_OpenCodeSkipsModelFlag verifies that starting the bundled OpenCode
// harness never appends a top-level "--model" flag to the generated command
// (which OpenCode 2.6.x rejects), while still forwarding SCION_MODEL in the
// container environment so provision.py writes it into opencode.json.
func TestStart_OpenCodeSkipsModelFlag(t *testing.T) {
	cases := []struct {
		name         string
		env          map[string]string
		inlineModel  string
		task         string
		wantEnvModel string
		wantCmd      []string
	}{
		{
			name:         "explicit model via SCION_MODEL",
			env:          map[string]string{"SCION_MODEL": "anthropic/claude-sonnet-5-5"},
			task:         "say hello",
			wantEnvModel: "anthropic/claude-sonnet-5-5",
			wantCmd:      []string{"sh", "/home/scion/.local/bin/opencode-launch.sh", "--prompt", "say hello"},
		},
		{
			name:         "explicit model alias via InlineConfig",
			inlineModel:  "medium",
			task:         "say hello",
			wantEnvModel: "anthropic/claude-sonnet-5-5",
			wantCmd:      []string{"sh", "/home/scion/.local/bin/opencode-launch.sh", "--prompt", "say hello"},
		},
		{
			name:    "without explicit model",
			task:    "",
			wantCmd: []string{"sh", "/home/scion/.local/bin/opencode-launch.sh"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newPolicyTestEnv(t)
			hcDir := filepath.Join(e.scion, "harness-configs", "opencode")
			if err := config.SeedHarnessConfigFromDir(hcDir, harnessesEmbed.FS, "opencode", false); err != nil {
				t.Fatalf("SeedHarnessConfigFromDir(opencode): %v", err)
			}

			var runCfg runtime.RunConfig
			var gotCmd []string
			runs := 0
			mgr := NewManager(&runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
					runs++
					runCfg = cfg
					gotCmd = cfg.Harness.GetCommand(cfg.Task, cfg.Resume, cfg.CommandArgs)
					return "mock-id", nil
				},
			})

			opts := api.StartOptions{
				Name:          "opencode-agent",
				ProjectPath:   e.scion,
				HarnessConfig: "opencode",
				NoAuth:        true,
				Task:          tc.task,
				Env:           tc.env,
			}
			if tc.inlineModel != "" {
				opts.InlineConfig = &api.ScionConfig{Model: tc.inlineModel}
			}
			if _, err := mgr.Start(context.Background(), opts); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if runs != 1 {
				t.Fatalf("runtime Run called %d times, want 1", runs)
			}
			for _, arg := range gotCmd {
				if arg == "--model" || strings.HasPrefix(arg, "--model=") {
					t.Fatalf("generated command must not include --model flag: %v", gotCmd)
				}
			}
			if len(gotCmd) != len(tc.wantCmd) {
				t.Fatalf("GetCommand() = %v, want %v", gotCmd, tc.wantCmd)
			}
			for i := range tc.wantCmd {
				if gotCmd[i] != tc.wantCmd[i] {
					t.Errorf("GetCommand()[%d] = %q, want %q (full=%v)", i, gotCmd[i], tc.wantCmd[i], gotCmd)
				}
			}
			if tc.wantEnvModel != "" {
				found := ""
				for _, kv := range runCfg.Env {
					if v, ok := strings.CutPrefix(kv, "SCION_MODEL="); ok {
						found = v
					}
				}
				if found != tc.wantEnvModel {
					t.Errorf("SCION_MODEL in run env = %q, want %q", found, tc.wantEnvModel)
				}
			}
		})
	}
}
