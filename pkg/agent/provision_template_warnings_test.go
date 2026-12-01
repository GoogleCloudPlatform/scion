/*
Copyright 2026 The Scion Authors.
*/

package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func warningsContaining(ws []string, sub string) []string {
	var out []string
	for _, w := range ws {
		if strings.Contains(w, sub) {
			out = append(out, w)
		}
	}
	return out
}

// The deprecated-field warnings cover only what the template chain sets: a
// harness-config image (which every harness-config has) or an inline value
// is not reported as set by the template.
func TestResolveTemplate_TemplateWarningsIgnoreHarnessConfig(t *testing.T) {
	e := newPolicyTestEnv(t)
	e.projectHC(t, "hc-img", policyTestDecl)
	e.template(t, "plain", "model: small\n")
	e.template(t, "concrete", "model: tpl-model\n")

	cases := []struct {
		name     string
		template string
		inline   *api.ScionConfig
		sub      string
		want     int
	}{
		{"harness-config image is not a template field", "plain", nil, "'image'", 0},
		{"inline image is not a template field", "plain", &api.ScionConfig{Image: "inline:1"}, "'image'", 0},
		{"inline model is not a template field", "plain", &api.ScionConfig{Model: "inline-model"}, "'model'", 0},
		{"template model is reported once", "concrete", nil, "'model'", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := resolveTemplateAndHarnessConfig(context.Background(), tc.template, "hc-img", e.scion, e.scion, "", nil, tc.inline)
			if err != nil {
				t.Fatalf("resolveTemplateAndHarnessConfig: %v", err)
			}
			if got := warningsContaining(rt.TemplateWarnings, tc.sub); len(got) != tc.want {
				t.Errorf("%s warnings = %v (all: %v), want %d", tc.sub, got, rt.TemplateWarnings, tc.want)
			}
		})
	}
}

// TestProvisionAgent_TemplateWarningsStderr pins the end-to-end stderr output
// of ProvisionAgent for deprecated template-field warnings (ptone/scion#6030):
// dispatching from a stock or plain template with a harness-config that sets
// an image must emit no deprecated-field warning on stderr, while a template
// that sets a deprecated field still prints one.
func TestProvisionAgent_TemplateWarningsStderr(t *testing.T) {
	e := newPolicyTestEnv(t)
	e.projectHC(t, "hc-img", policyTestDecl)
	e.template(t, "plain", "model: small\n")
	e.template(t, "deprecated-model", "model: tpl-model\n")

	cases := []struct {
		name        string
		agentName   string
		template    string
		wantSub     string
		wantWarning bool
	}{
		{
			name:        "stock default template with harness-config image emits no warning",
			agentName:   "warn-stock-default",
			template:    "default",
			wantWarning: false,
		},
		{
			name:        "plain template with harness-config image emits no warning",
			agentName:   "warn-plain",
			template:    "plain",
			wantWarning: false,
		},
		{
			name:        "template with deprecated model field prints warning on stderr",
			agentName:   "warn-deprecated-model",
			template:    "deprecated-model",
			wantSub:     "'model'",
			wantWarning: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var provErr error
			stderr := refLogCaptureStderr(t, func() {
				_, _, _, provErr = ProvisionAgent(context.Background(), tc.agentName, tc.template, "", "hc-img", e.scion, "", "", "", "")
			})
			if provErr != nil {
				t.Fatalf("ProvisionAgent(%q): %v (stderr=%q)", tc.template, provErr, stderr)
			}
			if tc.wantWarning {
				if !strings.Contains(stderr, "Warning:") || !strings.Contains(stderr, tc.wantSub) {
					t.Errorf("expected stderr to contain Warning and %s, got %q", tc.wantSub, stderr)
				}
				return
			}
			if strings.Contains(stderr, "Warning:") || strings.Contains(stderr, "deprecated") {
				t.Errorf("expected no template deprecation warning on stderr, got %q", stderr)
			}
		})
	}
}
