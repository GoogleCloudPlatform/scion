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

package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

const oneDockerInstanceYAML = `schema_version: "1"
server:
  broker:
    enabled: true
    instances:
      - key: local-docker
        name: example-docker
        runtime_target:
          type: docker
          display_name: Local Docker
`

// flatTestHome points HOME at a temp dir and returns the global .scion dir.
func flatTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	global := filepath.Join(home, GlobalDir)
	if err := os.MkdirAll(global, 0o755); err != nil {
		t.Fatal(err)
	}
	return global
}

func writeFlatTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func dockerInstance(key, name string) V1RuntimeBrokerInstanceConfig {
	return V1RuntimeBrokerInstanceConfig{Key: key, Name: name, RuntimeTarget: &V1RuntimeTargetConfig{Type: RuntimeTargetTypeDocker}}
}

func expectValidationPaths(t *testing.T, errs []ValidationError, wantPathSubstr ...string) {
	t.Helper()
	for _, w := range wantPathSubstr {
		found := false
		for _, e := range errs {
			if strings.Contains(e.Path, w) {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected a validation error at %q, got %v", w, errs)
		}
	}
}

func TestRuntimeBrokerInstances_OneDockerEntryRoundTrip(t *testing.T) {
	dir := t.TempDir()
	writeFlatTestFile(t, filepath.Join(dir, "settings.yaml"), oneDockerInstanceYAML)
	vs, err := LoadSingleFileVersioned(dir)
	if err != nil {
		t.Fatal(err)
	}
	if vs.Server == nil || vs.Server.Broker == nil || len(vs.Server.Broker.Instances) != 1 {
		t.Fatalf("instance not loaded: %+v", vs.Server)
	}
	got := vs.Server.Broker.Instances[0]
	want := V1RuntimeBrokerInstanceConfig{Key: "local-docker", Name: "example-docker",
		RuntimeTarget: &V1RuntimeTargetConfig{Type: "docker", DisplayName: "Local Docker"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// save -> load -> save is byte-stable.
	out1 := t.TempDir()
	if err := SaveVersionedSettings(out1, vs); err != nil {
		t.Fatal(err)
	}
	b1, _ := os.ReadFile(filepath.Join(out1, "settings.yaml"))
	vs2, err := LoadSingleFileVersioned(out1)
	if err != nil {
		t.Fatal(err)
	}
	out2 := t.TempDir()
	if err := SaveVersionedSettings(out2, vs2); err != nil {
		t.Fatal(err)
	}
	b2, _ := os.ReadFile(filepath.Join(out2, "settings.yaml"))
	if string(b1) != string(b2) {
		t.Fatalf("round trip not byte-stable:\n%s\n---\n%s", b1, b2)
	}
	if !strings.Contains(string(b1), "instances:") || !strings.Contains(string(b1), "runtime_target:") {
		t.Fatalf("saved settings lost the instance:\n%s", b1)
	}
}

func TestRuntimeBrokerInstances_GlobalConfigRoundTrip(t *testing.T) {
	global := flatTestHome(t)
	writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), oneDockerInstanceYAML)
	gc, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatal(err)
	}
	want := []RuntimeBrokerInstanceConfig{{Key: "local-docker", Name: "example-docker",
		RuntimeTarget: &RuntimeTargetConfig{Type: "docker", DisplayName: "Local Docker"}}}
	if !reflect.DeepEqual(gc.RuntimeBroker.Instances, want) {
		t.Fatalf("GlobalConfig instances: got %+v, want %+v", gc.RuntimeBroker.Instances, want)
	}
	v1 := ConvertGlobalToV1ServerConfig(gc)
	strict, err := LoadRuntimeBrokerInstances("")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(v1.Broker.Instances, strict) {
		t.Fatalf("back-conversion differs from settings: %+v vs %+v", v1.Broker.Instances, strict)
	}
	if !reflect.DeepEqual(RuntimeBrokerInstancesToGlobal(strict), gc.RuntimeBroker.Instances) {
		t.Fatal("startup comparison mapping must equal the GlobalConfig conversion")
	}
}

func TestRuntimeBrokerInstances_StrictLoaderRejectsTypeErrorAndUnknownKey(t *testing.T) {
	for name, body := range map[string]string{
		"unknown key": `schema_version: "1"
server:
  broker:
    instances:
      - key: local-docker
        name: n
        profile: local
        runtime_target:
          type: docker
`,
		"type error": `schema_version: "1"
server:
  broker:
    instances:
      - key: local-docker
        name: n
        runtime_target: docker
`,
	} {
		t.Run(name, func(t *testing.T) {
			global := flatTestHome(t)
			writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), body)
			if _, err := LoadRuntimeBrokerInstances(""); err == nil {
				t.Fatal("strict loader must reject this")
			}
		})
	}
}

func TestRuntimeBrokerInstances_StrictLoaderFileResolution(t *testing.T) {
	t.Run("global server that fails to unmarshal is still the source", func(t *testing.T) {
		global := flatTestHome(t)
		// server.broker.port has a type error: the lenient server loader
		// drops the whole section, but the strict loader still reads it
		// and never falls through to --config.
		writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), `server:
  broker:
    port: not-a-number
    instances:
      - key: from-global
        name: g
        runtime_target:
          type: docker
`)
		cfgDir := t.TempDir()
		writeFlatTestFile(t, filepath.Join(cfgDir, "settings.yaml"), strings.ReplaceAll(oneDockerInstanceYAML, "local-docker", "from-config"))
		got, err := LoadRuntimeBrokerInstances(cfgDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Key != "from-global" {
			t.Fatalf("expected the global entry, got %+v", got)
		}
		// LoadGlobalConfig also refuses to fall back to --config when the
		// global settings.yaml server section has a decode error (ptone/scion#6187).
		if _, err := LoadGlobalConfig(cfgDir); err == nil {
			t.Fatal("expected LoadGlobalConfig to fail on mistyped global server.broker.port rather than falling back to --config")
		}
	})
	t.Run("unparseable global settings is an error", func(t *testing.T) {
		global := flatTestHome(t)
		writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), "server: [unclosed\n")
		if _, err := LoadRuntimeBrokerInstances(t.TempDir()); err == nil {
			t.Fatal("an unparseable global settings.yaml must be an error")
		}
	})
	t.Run("config dir used only without a global server key", func(t *testing.T) {
		global := flatTestHome(t)
		writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), "schema_version: \"1\"\n")
		cfgDir := t.TempDir()
		writeFlatTestFile(t, filepath.Join(cfgDir, "settings.yaml"), oneDockerInstanceYAML)
		got, err := LoadRuntimeBrokerInstances(cfgDir)
		if err != nil || len(got) != 1 || got[0].Key != "local-docker" {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
}

func TestRuntimeBrokerInstances_LegacyServerYAMLRejected(t *testing.T) {
	global := flatTestHome(t)
	writeFlatTestFile(t, filepath.Join(global, "server.yaml"), `runtimeBroker:
  enabled: true
  instances:
    - key: local-docker
      name: n
      runtimeTarget:
        type: docker
`)
	_, err := LoadGlobalConfig("")
	if !errors.Is(err, ErrRuntimeBrokerInstancesInServerYAML) {
		t.Fatalf("want ErrRuntimeBrokerInstancesInServerYAML, got %v", err)
	}
}

func TestRuntimeBrokerInstances_ProjectSettingsIgnoredByServer(t *testing.T) {
	global := flatTestHome(t)
	writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), "schema_version: \"1\"\nserver:\n  broker:\n    enabled: true\n")
	// A project-level settings file is never consulted for instances.
	proj := t.TempDir()
	writeFlatTestFile(t, filepath.Join(proj, DotScion, "settings.yaml"), oneDockerInstanceYAML)
	t.Chdir(proj)
	got, err := LoadRuntimeBrokerInstances("")
	if err != nil || len(got) != 0 {
		t.Fatalf("project settings must be ignored, got %+v, %v", got, err)
	}
	gc, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if len(gc.RuntimeBroker.Instances) != 0 {
		t.Fatalf("server config must not pick up project instances: %+v", gc.RuntimeBroker.Instances)
	}
}

func TestRuntimeBrokerInstances_EmptyListIsLegacy(t *testing.T) {
	global := flatTestHome(t)
	writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), "schema_version: \"1\"\nserver:\n  broker:\n    enabled: true\n    instances: []\n")
	got, err := LoadRuntimeBrokerInstances("")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
	gc, err := LoadGlobalConfig("")
	if err != nil || len(gc.RuntimeBroker.Instances) != 0 {
		t.Fatalf("empty list must be legacy: %+v, %v", gc, err)
	}
	if err := CheckRuntimeBrokerInstanceHosting(got, false); err != nil {
		t.Fatalf("empty list must be allowed anywhere: %v", err)
	}
}

func TestRuntimeBrokerInstances_DuplicateKeyRejected(t *testing.T) {
	errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{dockerInstance("a", "x"), dockerInstance("a", "y")})
	found := false
	for _, e := range errs {
		if e.Path == "server.broker.instances[1].key" && strings.Contains(e.Message, "duplicate instance key") {
			found = true
		}
	}
	if !found {
		t.Fatalf("duplicate key must be reported: %v", errs)
	}
}

// TestRuntimeBrokerInstances_MultipleEntriesAccepted: P2.1 removes the
// one-instance limit; distinct valid entries are accepted (duplicate keys
// are still rejected, see DuplicateKeyRejected).
func TestRuntimeBrokerInstances_MultipleEntriesAccepted(t *testing.T) {
	errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{dockerInstance("a", "x"), dockerInstance("b", "y"), dockerInstance("c", "z")})
	if len(errs) != 0 {
		t.Fatalf("distinct valid entries must be accepted: %v", errs)
	}
}

func TestRuntimeBrokerInstances_InvalidKeyRejected(t *testing.T) {
	for _, k := range []string{"", "Bad", "-x", "x-", "a_b", strings.Repeat("a", 64)} {
		errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{dockerInstance(k, "n")})
		expectValidationPaths(t, errs, "[0].key")
	}
	if errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{dockerInstance("local-docker-1", "n")}); len(errs) != 0 {
		t.Fatalf("valid key rejected: %v", errs)
	}
}

func TestRuntimeBrokerInstances_NameRequired(t *testing.T) {
	expectValidationPaths(t, ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{dockerInstance("a", "")}), "[0].name")
}

func TestRuntimeBrokerInstances_TargetTypeRequired(t *testing.T) {
	expectValidationPaths(t, ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{{Key: "a", Name: "n"}}), "[0].runtime_target.type")
	expectValidationPaths(t, ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{{Key: "a", Name: "n", RuntimeTarget: &V1RuntimeTargetConfig{}}}), "[0].runtime_target.type")
}

// TestRuntimeBrokerInstances_KubernetesAccepted: P2.1-K implements the
// kubernetes target (contract amendment K1/K2): context, namespace and an
// absolute kubeconfig path are optional; a kubeconfig that is not one
// absolute local path is rejected.
func TestRuntimeBrokerInstances_KubernetesAccepted(t *testing.T) {
	for name, target := range map[string]*V1RuntimeTargetConfig{
		"bare":             {Type: "kubernetes"},
		"context":          {Type: "kubernetes", Context: "c"},
		"namespace":        {Type: "kubernetes", Namespace: "ns"},
		"all":              {Type: "kubernetes", Context: "c", Namespace: "ns", Kubeconfig: "/etc/scion/cluster-a.kubeconfig"},
		"empty kubeconfig": {Type: "kubernetes", Kubeconfig: ""},
	} {
		t.Run(name, func(t *testing.T) {
			if errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{{Key: "a", Name: "n", RuntimeTarget: target}}); len(errs) != 0 {
				t.Fatalf("got %v", errs)
			}
		})
	}
	for name, kc := range map[string]string{
		"relative":  "cluster.kubeconfig",
		"tilde":     "~/.kube/config",
		"env":       "$HOME/.kube/config",
		"path list": "/a/config:/b/config",
		"root":      "/",
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{{Key: "a", Name: "n",
				RuntimeTarget: &V1RuntimeTargetConfig{Type: "kubernetes", Kubeconfig: kc}}})
			expectValidationPaths(t, errs, "runtime_target.kubeconfig")
		})
	}
}

// TestRuntimeBrokerInstances_KubeconfigRoundTrip: both conversions, the
// strict loader and the startup mapping preserve kubeconfig.
func TestRuntimeBrokerInstances_KubeconfigRoundTrip(t *testing.T) {
	global := flatTestHome(t)
	writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), instancesYAML(
		"- {key: k8s-a, name: a, runtime_target: {type: kubernetes, context: c, namespace: ns, kubeconfig: /etc/scion/a.kubeconfig}}"))
	strict, err := LoadRuntimeBrokerInstances("")
	if err != nil {
		t.Fatal(err)
	}
	want := []V1RuntimeBrokerInstanceConfig{{Key: "k8s-a", Name: "a",
		RuntimeTarget: &V1RuntimeTargetConfig{Type: "kubernetes", Context: "c", Namespace: "ns", Kubeconfig: "/etc/scion/a.kubeconfig"}}}
	if !reflect.DeepEqual(strict, want) {
		t.Fatalf("strict: got %+v", strict)
	}
	gc, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if got := gc.RuntimeBroker.Instances; len(got) != 1 || got[0].RuntimeTarget == nil || got[0].RuntimeTarget.Kubeconfig != "/etc/scion/a.kubeconfig" {
		t.Fatalf("GlobalConfig instances: %+v", got)
	}
	if !reflect.DeepEqual(RuntimeBrokerInstancesToGlobal(strict), gc.RuntimeBroker.Instances) {
		t.Fatal("startup comparison mapping must equal the GlobalConfig conversion")
	}
	if v1 := ConvertGlobalToV1ServerConfig(gc); !reflect.DeepEqual(v1.Broker.Instances, strict) {
		t.Fatalf("back-conversion differs: %+v", v1.Broker.Instances)
	}
}

func TestRuntimeBrokerInstances_UnsupportedTypeRejected(t *testing.T) {
	errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{{Key: "a", Name: "n", RuntimeTarget: &V1RuntimeTargetConfig{Type: "podman"}}})
	if len(errs) != 1 || !strings.Contains(errs[0].Message, `unsupported runtime target type "podman"`) {
		t.Fatalf("got %v", errs)
	}
}

func TestRuntimeBrokerInstances_DockerRejectsKubernetesFields(t *testing.T) {
	errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{{Key: "a", Name: "n",
		RuntimeTarget: &V1RuntimeTargetConfig{Type: "docker", Context: "c", Namespace: "ns", Kubeconfig: "/etc/kubeconfig"}}})
	expectValidationPaths(t, errs, "runtime_target.context", "runtime_target.kubeconfig", "runtime_target.namespace")
}

// TestRuntimeBrokerInstances_SchemaMatchesValidator: scion config validate
// (the JSON schema) and the validator reject and accept the same cases.
func TestRuntimeBrokerInstances_SchemaMatchesValidator(t *testing.T) {
	cases := map[string]struct {
		yaml  string
		valid bool
	}{
		"one docker":        {oneDockerInstanceYAML, true},
		"empty list":        {"schema_version: \"1\"\nserver:\n  broker:\n    instances: []\n", true},
		"two entries":       {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}}\n      - {key: b, name: y, runtime_target: {type: docker}}"), true},
		"duplicate key":     {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}}\n      - {key: a, name: y, runtime_target: {type: docker}}"), false},
		"bad key":           {instancesYAML("- {key: Bad, name: x, runtime_target: {type: docker}}"), false},
		"missing name":      {instancesYAML("- {key: a, runtime_target: {type: docker}}"), false},
		"missing target":    {instancesYAML("- {key: a, name: x}"), false},
		"kubernetes":        {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, context: c, namespace: n}}"), true},
		"k8s kubeconfig":    {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubeconfig: /etc/scion/a.kubeconfig}}"), true},
		"k8s rel config":    {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubeconfig: a.kubeconfig}}"), false},
		"k8s tilde config":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubeconfig: ~/.kube/config}}"), false},
		"k8s config list":   {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubeconfig: \"/a:/b\"}}"), false},
		"docker kubeconfig": {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, kubeconfig: /etc/kc}}"), false},
		"unsupported type":  {instancesYAML("- {key: a, name: x, runtime_target: {type: podman}}"), false},
		"docker with ns":    {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, namespace: n}}"), false},
		"unknown entry key": {instancesYAML("- {key: a, name: x, profile: p, runtime_target: {type: docker}}"), false},
		"instances null":    {"schema_version: \"1\"\nserver:\n  broker:\n    instances: null\n", true},
		"docker empty ctx":  {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, context: \"\"}}"), true},
		"numeric key":       {instancesYAML("- {key: 123, name: x, runtime_target: {type: docker}}"), false},
		"numeric name":      {instancesYAML("- {key: a, name: 7, runtime_target: {type: docker}}"), false},
		"broker not a map":  {"schema_version: \"1\"\nserver:\n  broker: 5\n", false},
		"k8s block sa":      {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_block_service_account: zero-priv}}"), true},
		"k8s bad block sa":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_block_service_account: Bad_SA}}"), false},
		"k8s mappings":      {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_service_account_mappings: {agent@proj.iam.gserviceaccount.com: ksa-agent}}}"), true},
		"k8s bad gsa":       {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_service_account_mappings: {Agent@example.com: ksa-agent}}}"), false},
		"k8s bad ksa":       {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_service_account_mappings: {agent@proj.iam.gserviceaccount.com: Bad_KSA}}}"), false},
		"docker block sa":   {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, kubernetes_block_service_account: zero-priv}}"), false},
		"docker mappings":   {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, kubernetes_service_account_mappings: {agent@proj.iam.gserviceaccount.com: ksa-agent}}}"), false},
		"k8s shared dir":    {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_storage_class: rwx, shared_dir_size: 40Gi}}"), true},
		"k8s bad size":      {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_size: 40GB}}"), false},
		"k8s numeric size":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_size: 40}}"), false},
		"docker sd class":   {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, shared_dir_storage_class: rwx}}"), false},
		"docker sd size":    {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, shared_dir_size: 40Gi}}"), false},
		"k8s target infra":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, gke: true, priority_class_name: agents-high, safe_to_evict: false}}"), true},
		"k8s null evict":    {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, safe_to_evict: null}}"), true},
		"k8s bad priority":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, priority_class_name: High_Priority}}"), false},
		"k8s num priority":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, priority_class_name: 7}}"), false},
		"k8s string gke":    {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, gke: \"yes\"}}"), false},
		"k8s string evict":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, safe_to_evict: \"no\"}}"), false},
		"k8s quoted false":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, safe_to_evict: \"false\"}}"), false},
		"k8s null gke":      {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, gke: null}}"), false},
		"k8s num block sa":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_block_service_account: 123}}"), false},
		"k8s num ksa":       {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_service_account_mappings: {agent@proj.iam.gserviceaccount.com: 123}}}"), false},
		"k8s bad backend":   {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_storage_backend: gcs}}"), false},
		"k8s bad dir name":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_storage_backends: {Bad_Dir: local}}}"), false},
		"k8s bad dir value": {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_storage_backends: {data: gcs}}}"), false},
		"k8s bad home":      {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, home_storage_backend: gcs}}"), false},
		"k8s bad leaf":      {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, home_storage_leaf: node}}"), false},
		"k8s nfs no block":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, home_storage_backend: nfs}}"), false},
		"k8s nfs block":     {"schema_version: \"1\"\nserver:\n  shared_dir_storage: {nfs: {mount_root: /mnt/x, shares: [{id: s1}]}}\n  broker:\n    instances:\n      - {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_storage_backend: nfs, home_storage_backend: nfs}}\n", false},
		"docker nfs dir":    {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, shared_dir_storage_backends: {data: nfs}}}"), false},
		"docker backends":   {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, shared_dir_storage_backend: local, shared_dir_storage_backends: {data: local}}}"), false},
		"docker gke":        {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, gke: true}}"), false},
		"docker gke false":  {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, gke: false}}"), true},
		"docker hardened":   {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, hardened: true}}"), true},
		"docker hard null":  {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, hardened: null}}"), false},
		"k8s hardened":      {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, hardened: true}}"), false},
		"k8s hardened off":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, hardened: false}}"), true},
		"docker priority":   {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, priority_class_name: high}}"), false},
		"docker evict":      {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, safe_to_evict: false}}"), false},
		"docker home":       {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, home_storage_backend: local}}"), false},
		"docker leaf":       {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, home_storage_leaf: pod}}"), false},
		"agent defaults":    {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {image_registry: r, clone_depth: full}}"), true},
		"ad int depth":      {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {clone_depth: 5}}"), true},
		"ad bad depth":      {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {clone_depth: shallow}}"), false},
		"ad unknown key":    {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {template: t}}"), false},
		"ad ho unknown":     {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {harness_overrides: {claude: {imag: i}}}}"), false},
		"ad num registry":   {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {image_registry: 5}}"), false},
		"ad ho bad policy":  {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {harness_overrides: {claude: {image_pull_policy: Sometimes}}}}"), false},
		"ad ho bad auth":    {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {harness_overrides: {claude: {auth_selected_type: magic}}}}"), false},
		"ad ho valid":       {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {harness_overrides: {claude: {image_pull_policy: Never, auth_selected_type: api-key}}}}"), true},
		"ad num env":        {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {harness_overrides: {claude: {env: {A: 1}}}}}"), false},
		"unknown target":    {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, bogus: 1}}"), false},
		// A present null on a string or mapping runtime_target field is
		// refused by both, as the schema allows null only for safe_to_evict.
		"k8s null display":    {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, display_name: null}}"), false},
		"k8s null namespace":  {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, namespace: null}}"), false},
		"k8s null kubeconfig": {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubeconfig: null}}"), false},
		"k8s null block sa":   {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_block_service_account: null}}"), false},
		"k8s null sd size":    {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_size: null}}"), false},
		"k8s null priority":   {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, priority_class_name: null}}"), false},
		"k8s null backend":    {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_storage_backend: null}}"), false},
		"k8s null home":       {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, home_storage_backend: null}}"), false},
		"k8s null leaf":       {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, home_storage_leaf: null}}"), false},
		"k8s null mappings":   {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_service_account_mappings: null}}"), false},
		"k8s null backends":   {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, shared_dir_storage_backends: null}}"), false},
		"k8s list mappings":   {instancesYAML("- {key: a, name: x, runtime_target: {type: kubernetes, kubernetes_service_account_mappings: [a]}}"), false},
		"docker null display": {instancesYAML("- {key: a, name: x, runtime_target: {type: docker, display_name: null}}"), false},
		// agent_defaults volume and secret declarations.
		"ad volume valid":     {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {volumes: [{source: /a, target: /b, type: local}]}}"), true},
		"ad volume bad type":  {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {volumes: [{source: /a, target: /b, type: bogus}]}}"), false},
		"ad volume no target": {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {volumes: [{source: /a}]}}"), false},
		"ad volume ho type":   {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {harness_overrides: {claude: {volumes: [{target: /b, type: bogus}]}}}}"), false},
		"ad secret valid":     {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {secrets: [{key: API_KEY, type: environment, description: d}]}}"), true},
		"ad secret bad type":  {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {secrets: [{key: API_KEY, type: vault}]}}"), false},
		"ad secret no key":    {instancesYAML("- {key: a, name: x, runtime_target: {type: docker}, agent_defaults: {secrets: [{description: d}]}}"), false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			schemaErrs, err := ValidateSettings([]byte(c.yaml), "1")
			if err != nil {
				t.Fatal(err)
			}
			if (len(schemaErrs) == 0) != c.valid {
				t.Fatalf("schema: valid=%v, errors=%v", len(schemaErrs) == 0, schemaErrs)
			}
			dir := t.TempDir()
			writeFlatTestFile(t, filepath.Join(dir, "settings.yaml"), c.yaml)
			t.Setenv("HOME", dir)
			if err := os.MkdirAll(filepath.Join(dir, GlobalDir), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFlatTestFile(t, filepath.Join(dir, GlobalDir, "settings.yaml"), c.yaml)
			_, loadErr := LoadRuntimeBrokerInstances("")
			if (loadErr == nil) != c.valid {
				t.Fatalf("validator: valid=%v, err=%v", loadErr == nil, loadErr)
			}
		})
	}
}

func instancesYAML(entries string) string {
	return "schema_version: \"1\"\nserver:\n  broker:\n    instances:\n      " + entries + "\n"
}

func TestRuntimeBrokerInstances_OverlayDoesNotTouchInstances(t *testing.T) {
	inst := []V1RuntimeBrokerInstanceConfig{dockerInstance("local-docker", "example-docker")}
	vs := &VersionedSettings{SchemaVersion: "1", Server: &V1ServerConfig{Broker: &V1BrokerConfig{Instances: inst}}}
	o := NewSettingsOverlay()
	o.Update(map[string]V1RuntimeConfig{"docker": {Type: "docker"}}, map[string]V1ProfileConfig{"local": {Runtime: "docker"}}, map[string]HarnessConfigEntry{})
	o.Apply(vs)
	if !reflect.DeepEqual(vs.Server.Broker.Instances, inst) {
		t.Fatalf("overlay changed instances: %+v", vs.Server.Broker.Instances)
	}
}

func TestRuntimeBrokerInstances_LegacyConfigUnchanged(t *testing.T) {
	global := flatTestHome(t)
	legacy := "schema_version: \"1\"\nserver:\n  broker:\n    enabled: true\n    port: 9810\n    broker_id: legacy-id\n"
	writeFlatTestFile(t, filepath.Join(global, "settings.yaml"), legacy)
	gc, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if gc.RuntimeBroker.Instances != nil || gc.RuntimeBroker.BrokerID != "legacy-id" || gc.RuntimeBroker.Port != 9810 {
		t.Fatalf("legacy config changed: %+v", gc.RuntimeBroker)
	}
	v1 := ConvertGlobalToV1ServerConfig(gc)
	if v1.Broker.Instances != nil {
		t.Fatal("legacy config must not gain instances")
	}
	if errs, err := ValidateSettings([]byte(legacy), "1"); err != nil || len(errs) != 0 {
		t.Fatalf("legacy config must validate: %v %v", errs, err)
	}
}

func TestRuntimeBrokerInstanceHosting_RemoteRefused(t *testing.T) {
	global := flatTestHome(t)
	// Saved instance-scoped and legacy credentials must not change the answer.
	writeFlatTestFile(t, filepath.Join(global, "runtime-brokers", "local-docker", "hub-credentials", "hub.json"), `{"brokerId":"b","secretKey":"s"}`)
	writeFlatTestFile(t, filepath.Join(global, "broker-credentials.json"), `{"brokerId":"legacy","secretKey":"s"}`)
	writeFlatTestFile(t, filepath.Join(global, "hub-credentials", "hub.json"), `{"brokerId":"legacy","secretKey":"s"}`)
	inst := []V1RuntimeBrokerInstanceConfig{dockerInstance("local-docker", "example-docker")}

	err := CheckRuntimeBrokerInstanceHosting(inst, false)
	var he *RuntimeBrokerHostingError
	if !errors.As(err, &he) || he.Code() != api.ErrCodeFlatRuntimeBrokerRemoteUnsupported {
		t.Fatalf("remote flat hosting must be refused with %s, got %v", api.ErrCodeFlatRuntimeBrokerRemoteUnsupported, err)
	}
	if want := "server.broker.instances requires the Hub in the same process in this release; remote flat Runtime Broker hosting arrives in P2 (ptone/scion#3271). Remove server.broker.instances to run this host as a legacy Runtime Broker"; err.Error() != want {
		t.Fatalf("frozen message: got %q", err.Error())
	}
	if he.InstanceKey != "local-docker" {
		t.Fatalf("instance key = %q", he.InstanceKey)
	}
	// --simulate-remote-broker: the Hub runs in process but the embedded
	// registration (colocatedBrokerRegisters) does not, so hubInProcess is false.
	if err := CheckRuntimeBrokerInstanceHosting(inst, false); err == nil {
		t.Fatal("simulated remote must be refused")
	}
	if err := CheckRuntimeBrokerInstanceHosting(nil, false); err != nil {
		t.Fatalf("legacy remote hosting must be unchanged: %v", err)
	}
	if err := CheckRuntimeBrokerInstanceHosting([]V1RuntimeBrokerInstanceConfig{}, false); err != nil {
		t.Fatalf("an empty (non-nil) list is legacy hosting: %v", err)
	}
	if err := CheckRuntimeBrokerInstanceHosting(inst, true); err != nil {
		t.Fatalf("co-located flat hosting must be allowed: %v", err)
	}
}

// TestRuntimeBrokerInstances_KubernetesIdentityPolicyRoundTrips: the
// instance's Kubernetes identity policy survives both config-family
// conversions, and the mapping is copied rather than shared.
func TestRuntimeBrokerInstances_KubernetesIdentityPolicyRoundTrips(t *testing.T) {
	in := []V1RuntimeBrokerInstanceConfig{{Key: "k8s-a", Name: "a", RuntimeTarget: &V1RuntimeTargetConfig{
		Type: RuntimeTargetTypeKubernetes, Namespace: "agents",
		KubernetesBlockServiceAccount:    "zero-priv",
		KubernetesServiceAccountMappings: map[string]string{"agent@proj.iam.gserviceaccount.com": "ksa-agent"},
	}}}
	global := v1InstancesToGlobal(in)
	if got := global[0].RuntimeTarget; got.KubernetesBlockServiceAccount != "zero-priv" ||
		got.KubernetesServiceAccountMappings["agent@proj.iam.gserviceaccount.com"] != "ksa-agent" {
		t.Fatalf("server-config form lost the policy: %+v", got)
	}
	back := globalInstancesToV1(global)
	if !reflect.DeepEqual(back, in) {
		t.Fatalf("round trip = %+v, want %+v", back[0].RuntimeTarget, in[0].RuntimeTarget)
	}
	global[0].RuntimeTarget.KubernetesServiceAccountMappings["other@proj.iam.gserviceaccount.com"] = "x"
	if len(in[0].RuntimeTarget.KubernetesServiceAccountMappings) != 1 || len(back[0].RuntimeTarget.KubernetesServiceAccountMappings) != 1 {
		t.Fatal("the mapping is shared between the converted copies")
	}
}

// A present null on a runtime_target string or mapping field is a strict
// load error naming its path, and a non-string service-account mapping value
// is named in the validator's mappings[<email>] form.
func TestRuntimeBrokerInstances_StrictLoaderRefusesNullAndNamesMappingValue(t *testing.T) {
	p := "server.broker.instances[0].runtime_target."
	for line, want := range map[string]string{
		"kubeconfig: null":                          p + "kubeconfig must be a string",
		"context: null":                             p + "context must be a string",
		"home_storage_leaf: null":                   p + "home_storage_leaf must be a string",
		"kubernetes_service_account_mappings: null": p + "kubernetes_service_account_mappings must be a mapping",
		"shared_dir_storage_backends: null":         p + "shared_dir_storage_backends must be a mapping",
		"kubernetes_service_account_mappings: {agent@proj.iam.gserviceaccount.com: 7}": p +
			"kubernetes_service_account_mappings[agent@proj.iam.gserviceaccount.com] must be a string",
	} {
		t.Run(line, func(t *testing.T) {
			global := flatTestHome(t)
			writeFlatTestFile(t, filepath.Join(global, "settings.yaml"),
				strings.Replace(k8sSharedDirInstanceYAML, "          namespace: agents\n", "          namespace: agents\n          "+line+"\n", 1))
			_, err := LoadRuntimeBrokerInstances("")
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want an error containing %q", err, want)
			}
		})
	}
}
