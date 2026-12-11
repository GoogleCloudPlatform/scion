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

package runtime

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/substratecaps"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

// -----------------------------------------------------------------------
// egress_trust_bundle: golden template, off
// -----------------------------------------------------------------------

// TestBuildActorTemplate_EgressTrustBundleUnset_MatchesPreChangeGolden pins
// buildActorTemplate's output with EgressTrustBundle unset (the default)
// against the template shape the function produced before
// egress_trust_bundle existed (no system-info volume, no /run/ate mount,
// Env nil), plus the container's wakeup probe on the serve healthz, which
// every template carries since it was added. This is the "off means exact
// current behaviour" golden test — want is hand-built, with literal values,
// not derived from the function under test, so a regression that silently
// changes the unset-case shape is caught here rather than compared against
// itself.
func TestBuildActorTemplate_EgressTrustBundleUnset_MatchesPreChangeGolden(t *testing.T) {
	image := "repo/image@sha256:" + strings.Repeat("c", 64)
	sc := config.V1SubstrateConfig{
		WorkerSelector:  map[string]string{"pool": "x"},
		SnapshotStorage: "gs://bucket/prefix/",
	}
	resources := &api.ResourceSpec{Limits: api.ResourceList{CPU: "2", Memory: "4Gi"}}

	got := mustBuildActorTemplate(t, "scion-test", "scion-abc123", image, sc, resources)

	want := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-test", Name: "scion-abc123"},
		Containers: []*ateapipb.Container{
			{
				Name:    "scion-agent",
				Image:   image,
				Command: []string{"/usr/local/bin/sciontool", "substrate-serve"},
				Env: []*ateapipb.EnvVar{
					{Name: substrateenv.EnvBootstrapAllowFirstWins, Value: "1"},
				},
				VolumeMounts: []*ateapipb.VolumeMount{
					{Name: "workspace", MountPath: "/workspace"},
				},
				SecurityContext: &ateapipb.SecurityContext{
					Capabilities: &ateapipb.Capabilities{Add: slices.Clone(substratecaps.Names())},
				},
				WakeupProbe: &ateapipb.WakeupProbe{
					HttpGet:        &ateapipb.HttpGetAction{Path: "/scion/v1/healthz", Port: 80},
					TimeoutSeconds: 120,
				},
			},
		},
		Volumes: []*ateapipb.Volume{
			{Name: "workspace", DurableDir: &ateapipb.DurableDirVolumeSource{}},
		},
		SnapshotConfig: &ateapipb.SnapshotConfig{
			StorageLocation:   sc.SnapshotStorage,
			PreferredFidelity: ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
			GoldenSnapshotConfig: &ateapipb.GoldenSnapshotConfig{
				Mode: ateapipb.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED,
			},
		},
		Resources: &ateapipb.ResourceRequirements{Limits: &ateapipb.Resources{
			CpuMillicores: 2000,
			MemoryBytes:   4 << 30,
		}},
		WorkerSelector: &ateapipb.Selector{MatchLabels: sc.WorkerSelector},
	}

	if !proto.Equal(got, want) {
		t.Errorf("buildActorTemplate() with EgressTrustBundle unset differs from the golden template:\ngot:  %s\nwant: %s", got, want)
	}
}

// TestBuildActorTemplate_EgressTrustBundleSet confirms the exact volume,
// mount, and seven env vars buildActorTemplate adds when EgressTrustBundle
// is set — mirroring demos/egress/egress-template.yaml.tmpl
// (agent-substrate/substrate v1.0.0) and docs/guides/egress-trust-bundle.md.
func TestBuildActorTemplate_EgressTrustBundleSet(t *testing.T) {
	image := "repo/image@sha256:" + strings.Repeat("d", 64)
	sc := config.V1SubstrateConfig{EgressTrustBundle: "egress-mitm.ate.dev"}

	tmpl := mustBuildActorTemplate(t, "scion-test", "scion-def456", image, sc, nil)

	wantVolumes := []*ateapipb.Volume{
		{Name: "workspace", DurableDir: &ateapipb.DurableDirVolumeSource{}},
		{
			Name: "system-info",
			SystemInfo: &ateapipb.SystemInfoVolumeSource{
				DataSources: []*ateapipb.SystemInfoDataSource{
					{
						TrustBundle: &ateapipb.TrustBundleDataSource{
							Names: []string{"egress-mitm.ate.dev"},
							Path:  "trust-bundle.pem",
						},
					},
				},
			},
		},
	}
	if len(tmpl.GetVolumes()) != len(wantVolumes) {
		t.Fatalf("Volumes = %d, want %d: %v", len(tmpl.GetVolumes()), len(wantVolumes), tmpl.GetVolumes())
	}
	for i, want := range wantVolumes {
		if !proto.Equal(tmpl.GetVolumes()[i], want) {
			t.Errorf("Volumes[%d] = %s, want %s", i, tmpl.GetVolumes()[i], want)
		}
	}

	wantMounts := []*ateapipb.VolumeMount{
		{Name: "workspace", MountPath: "/workspace"},
		{Name: "system-info", MountPath: "/run/ate"},
	}
	if len(tmpl.GetContainers()) != 1 {
		t.Fatalf("Containers = %d, want 1", len(tmpl.GetContainers()))
	}
	gotMounts := tmpl.GetContainers()[0].GetVolumeMounts()
	if len(gotMounts) != len(wantMounts) {
		t.Fatalf("VolumeMounts = %d, want %d: %v", len(gotMounts), len(wantMounts), gotMounts)
	}
	for i, want := range wantMounts {
		if !proto.Equal(gotMounts[i], want) {
			t.Errorf("VolumeMounts[%d] = %s, want %s", i, gotMounts[i], want)
		}
	}

	wantEnv := []*ateapipb.EnvVar{
		{Name: "NODE_EXTRA_CA_CERTS", Value: "/run/ate/trust-bundle.pem"},
		{Name: "GIT_SSL_CAINFO", Value: "/run/ate/trust-bundle.pem"},
		{Name: "SSL_CERT_FILE", Value: "/run/ate/trust-bundle.pem"},
		{Name: "CURL_CA_BUNDLE", Value: "/run/ate/trust-bundle.pem"},
		{Name: "REQUESTS_CA_BUNDLE", Value: "/run/ate/trust-bundle.pem"},
		{Name: "DENO_CERT", Value: "/run/ate/trust-bundle.pem"},
		{Name: "SSL_CERT_DIR", Value: "/run/ate"},
		{Name: substrateenv.EnvBootstrapAllowFirstWins, Value: "1"},
	}
	gotEnv := tmpl.GetContainers()[0].GetEnv()
	if len(gotEnv) != len(wantEnv) {
		t.Fatalf("Env = %d entries, want %d: %v", len(gotEnv), len(wantEnv), gotEnv)
	}
	for i, want := range wantEnv {
		if !proto.Equal(gotEnv[i], want) {
			t.Errorf("Env[%d] = %s, want %s", i, gotEnv[i], want)
		}
	}
}

// TestBuildActorTemplate_EnvNamesMatchSharedTrustBundleVarNames is the
// template-side half of the tie between buildActorTemplate's Env and
// pkg/sciontool/substrate's own trustBundleEnvPairs candidate list: both
// derive from substrateenv.TrustBundleVarNames directly, so a name added to
// the template without updating that shared slice (or vice versa) is
// caught here rather than surfacing as exec silently losing a var the
// template already carries.
func TestBuildActorTemplate_EnvNamesMatchSharedTrustBundleVarNames(t *testing.T) {
	image := "repo/image@sha256:" + strings.Repeat("f", 64)
	sc := config.V1SubstrateConfig{EgressTrustBundle: "egress-mitm.ate.dev"}

	tmpl := mustBuildActorTemplate(t, "scion-test", "scion-fedcba", image, sc, nil)

	gotNames := make([]string, 0, len(tmpl.GetContainers()[0].GetEnv()))
	for _, e := range tmpl.GetContainers()[0].GetEnv() {
		if slices.Contains(substrateenv.BootstrapAuthEnvVarNames, e.GetName()) {
			continue
		}
		gotNames = append(gotNames, e.GetName())
	}
	if !slices.Equal(gotNames, substrateenv.TrustBundleVarNames) {
		t.Errorf("buildActorTemplate() trust-bundle Env names = %v, want substrateenv.TrustBundleVarNames = %v", gotNames, substrateenv.TrustBundleVarNames)
	}
}

// -----------------------------------------------------------------------
// substrateTemplateName: unchanged when unset, different when set
// -----------------------------------------------------------------------

// substrateTemplateNameFixture is one row of the table-driven
// substrateTemplateName tests below: an image/config/resources input, and
// the literal name substrateTemplateName produces for it with
// EgressTrustBundle unset under first_bootstrap_wins. Both rows were re-pinned
// for substrate-serve/v3 (which folds bootstrap authentication mode/config
// into the template hash).
type substrateTemplateNameFixture struct {
	name      string
	image     string
	sc        config.V1SubstrateConfig
	resources *api.ResourceSpec
	wantUnset string
}

func substrateTemplateNameFixtures() []substrateTemplateNameFixture {
	return []substrateTemplateNameFixture{
		{
			// The original fixture: pins the literal for the exact
			// image/snapshot-storage/resources shape substrateTemplateName
			// hashes. A regression that starts hashing EgressTrustBundle
			// unconditionally (e.g. always as an extra "%s" field, "" when
			// unset) would change this literal even though the setting is
			// off — exactly the silent golden-template reuse break this
			// pin exists to catch.
			name:  "base",
			image: "repo/image@sha256:" + strings.Repeat("e", 64),
			sc: config.V1SubstrateConfig{
				SnapshotStorage: "gs://bucket/prefix/",
			},
			resources: &api.ResourceSpec{Limits: api.ResourceList{CPU: "2", Memory: "4Gi"}},
			wantUnset: "scion-7c1c7d580123",
		},
		{
			// Worker selector set, resources nil (so buildActorTemplate's
			// own nil->default substitution is exercised
			// in the hash input too). Strengthens the plain-install pin
			// across a second, materially different fixture shape.
			name:  "worker selector, nil resources",
			image: "repo/image@sha256:" + strings.Repeat("g", 64),
			sc: config.V1SubstrateConfig{
				WorkerSelector:  map[string]string{"pool": "scion-agents"},
				SnapshotStorage: "gs://bucket/prefix/",
			},
			resources: nil,
			wantUnset: "scion-4bd011f8d888",
		},
	}
}

// TestBuildActorTemplate_LaunchArgv0IsAlwaysAbsolute is the guard test for
// the substrate actor's own launch entrypoint: PID 1's argv[0] is exec'd by
// whatever starts the container, before any of this codebase's own code
// (including pkg/sciontool/rootexec's fixed-PATH resolver) ever runs, so a
// bare name here would be looked up against the container's own PATH —
// which on this runtime includes a workload-owned directory ahead of any
// trusted system directory (see the rootexec package doc comment for the
// general shape of that hazard). Every container in the template, across
// the fixture table, must have an absolute argv[0]. Kubernetes's own
// "sciontool provision"/"sciontool" init-container argv are deliberately
// out of scope: that runtime rebuilds its container from a fresh image
// layer on every restart, so there is no persistent, workload-writable
// PATH entry for a bare name there to resolve against.
func TestBuildActorTemplate_LaunchArgv0IsAlwaysAbsolute(t *testing.T) {
	for _, tc := range substrateTemplateNameFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := mustBuildActorTemplate(t, "scion-test", "scion-abc123", tc.image, tc.sc, tc.resources)
			for _, c := range tmpl.Containers {
				if len(c.Command) == 0 {
					t.Fatalf("container %q has an empty Command", c.Name)
				}
				if !strings.HasPrefix(c.Command[0], "/") {
					t.Errorf("container %q Command[0] = %q, want an absolute path", c.Name, c.Command[0])
				}
			}
		})
	}
}

// TestSubstrateTemplateName_UnchangedWhenEgressTrustBundleUnset pins the
// literal name substrateTemplateName produces, with EgressTrustBundle
// unset, across a table of fixture configs (the original fixture plus one
// with a worker selector and nil resources).
func TestSubstrateTemplateName_UnchangedWhenEgressTrustBundleUnset(t *testing.T) {
	firstWins := bootstrapTemplateAuth{Mode: config.SubstrateBootstrapAuthFirstWins}
	for _, tc := range substrateTemplateNameFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			got := substrateTemplateName(tc.image, tc.sc, tc.resources, firstWins)
			if got != tc.wantUnset {
				t.Errorf("substrateTemplateName() with EgressTrustBundle unset = %q, want pinned value %q", got, tc.wantUnset)
			}
		})
	}
}

// TestSubstrateTemplateName_ChangesWhenEgressTrustBundleSet confirms
// setting EgressTrustBundle changes the template's content-address, across
// the same fixture table — an existing golden template built before the
// setting was turned on must not be silently reused once it is, since it
// lacks the volume/mount/env a resumed or newly-scheduled actor would
// otherwise need.
func TestSubstrateTemplateName_ChangesWhenEgressTrustBundleSet(t *testing.T) {
	firstWins := bootstrapTemplateAuth{Mode: config.SubstrateBootstrapAuthFirstWins}
	for _, tc := range substrateTemplateNameFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			before := substrateTemplateName(tc.image, tc.sc, tc.resources, firstWins)

			sc := tc.sc
			sc.EgressTrustBundle = "egress-mitm.ate.dev"
			after := substrateTemplateName(tc.image, sc, tc.resources, firstWins)

			if before == after {
				t.Error("substrateTemplateName() did not change when EgressTrustBundle was set — an existing golden template would be silently reused without the trust-bundle volume/mount/env")
			}
		})
	}
}

func TestBuildActorTemplate_DualTrustBundlesExplicitAndAutoPromoted(t *testing.T) {
	image := "repo/image@sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name      string
		sc        config.V1SubstrateConfig
		wantNames []string
	}{
		{
			name: "explicit egress_trust_bundles dual projection",
			sc: config.V1SubstrateConfig{
				EgressTrustBundles: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
			},
			wantNames: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
		},
		{
			name: "legacy egress_trust_bundle auto-adds system-roots when default protocol is tls_passthrough",
			sc: config.V1SubstrateConfig{
				EgressTrustBundle:     "egress-mitm.ate.dev",
				EgressDefaultProtocol: "tls_passthrough",
			},
			wantNames: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
		},
		{
			name: "legacy egress_trust_bundle auto-adds system-roots when egress_rules mixes tls_passthrough",
			sc: config.V1SubstrateConfig{
				EgressTrustBundle: "egress-mitm.ate.dev",
				EgressRules: []config.V1SubstrateEgressRule{
					{Hostnames: []string{"registry.npmjs.org"}, Protocol: "tls_passthrough"},
				},
			},
			wantNames: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
		},
		{
			name: "system-roots only",
			sc: config.V1SubstrateConfig{
				EgressTrustBundle: "system-roots.ate.dev",
			},
			wantNames: []string{"system-roots.ate.dev"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := mustBuildActorTemplate(t, "scion-test", "scion-dual", image, tc.sc, nil)
			if len(tmpl.GetVolumes()) != 2 {
				t.Fatalf("Volumes = %d, want 2", len(tmpl.GetVolumes()))
			}
			gotNames := tmpl.GetVolumes()[1].GetSystemInfo().GetDataSources()[0].GetTrustBundle().GetNames()
			if !slices.Equal(gotNames, tc.wantNames) {
				t.Errorf("TrustBundle.Names = %v, want %v", gotNames, tc.wantNames)
			}
			gotEnvNames := make([]string, 0, len(tmpl.GetContainers()[0].GetEnv()))
			for _, e := range tmpl.GetContainers()[0].GetEnv() {
				if slices.Contains(substrateenv.BootstrapAuthEnvVarNames, e.GetName()) {
					continue
				}
				gotEnvNames = append(gotEnvNames, e.GetName())
			}
			if !slices.Equal(gotEnvNames, substrateenv.TrustBundleVarNames) {
				t.Errorf("Env names = %v, want %v", gotEnvNames, substrateenv.TrustBundleVarNames)
			}
		})
	}
}

func TestSubstrateTemplateName_DualTrustBundleAndRuleReuse(t *testing.T) {
	image := "repo/image@sha256:" + strings.Repeat("b", 64)
	mitmOnly := config.V1SubstrateConfig{EgressTrustBundle: "egress-mitm.ate.dev"}
	dual := config.V1SubstrateConfig{EgressTrustBundles: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"}}
	dualWithCreds := config.V1SubstrateConfig{
		EgressTrustBundles:    []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
		EgressDefaultProtocol: "tls_passthrough",
		EgressRules: []config.V1SubstrateEgressRule{
			{
				Hostnames: []string{"api.anthropic.com"},
				Protocol:  "https",
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "x-api-key", CredentialURI: "ate-secret://k8s.io/default/creds/anthropic/key"},
				},
			},
		},
	}

	firstWins := bootstrapTemplateAuth{Mode: config.SubstrateBootstrapAuthFirstWins}
	nameMITM := substrateTemplateName(image, mitmOnly, nil, firstWins)
	nameDual := substrateTemplateName(image, dual, nil, firstWins)
	nameDualWithCreds := substrateTemplateName(image, dualWithCreds, nil, firstWins)

	if nameMITM == nameDual {
		t.Errorf("template name did not change when system-roots.ate.dev was added: both %q", nameMITM)
	}
	if nameDual != nameDualWithCreds {
		t.Errorf("per-actor egress_rules changed template name (%q -> %q), want golden snapshot reuse when projected trust bundles are unchanged", nameDual, nameDualWithCreds)
	}

	dualReversed := config.V1SubstrateConfig{EgressTrustBundles: []string{"system-roots.ate.dev", "egress-mitm.ate.dev"}}
	nameDualReversed := substrateTemplateName(image, dualReversed, nil, firstWins)
	if nameDual != nameDualReversed {
		t.Errorf("reversed egress_trust_bundles order changed template name (%q -> %q), want order-independent golden hash", nameDual, nameDualReversed)
	}
	tmplReversed := mustBuildActorTemplate(t, "scion-test", nameDualReversed, image, dualReversed, nil)
	gotNames := tmplReversed.GetVolumes()[1].GetSystemInfo().GetDataSources()[0].GetTrustBundle().GetNames()
	wantNames := []string{"egress-mitm.ate.dev", "system-roots.ate.dev"}
	if !slices.Equal(gotNames, wantNames) {
		t.Errorf("reversed TrustBundle.Names = %v, want canonical %v", gotNames, wantNames)
	}
}
