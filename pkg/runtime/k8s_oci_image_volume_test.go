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

// Goal: Pin the Kubernetes contract for user-supplied OCI volumes.
// Why: Images share agent mount paths but not the NFS or GCS lifecycle.
// Invariants: Fake clients only; no cluster, image pull or filesystem mounts.
package runtime

import (
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

const ociImageTestRef = "us-east4-docker.pkg.dev/proj/repo/cli@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// Goal: Verify each image source and its agent mount.
// Why: Each image may override the agent's default pull policy.
// Invariants: No writable mounts, host binds or spurious GCS annotations.
func TestBuildPod_OCIImageVolumes(t *testing.T) {
	rt, _, _ := newTestK8sRuntime()
	cfg := RunConfig{
		Name: "test-agent", Image: "stack:v1", UnixUsername: "scion",
		Volumes: []api.VolumeMount{
			{Type: "image", Source: ociImageTestRef, Target: "/opt/scion-cli/", ReadOnly: true},
			{Type: " IMAGE ", Source: "ghcr.io/org/cli:v2", Target: "/opt/cli", ReadOnly: true, PullPolicy: "Always"},
			{Type: "image", Source: "ghcr.io/org/local:v1", Target: "/opt/local-cli", ReadOnly: true, PullPolicy: "Never"},
			{Source: "/host/ignored", Target: "/mnt/ignored"},
		},
	}
	pod, err := rt.buildPod("default", cfg)
	require.NoError(t, err)
	require.NotContains(t, pod.Annotations, "gke-gcsfuse/volumes")
	require.NotContains(t, pod.Annotations, "scion.gcs_volumes")
	agent := &pod.Spec.Containers[0]
	require.Nil(t, findVolumeMountByPath(agent, "/mnt/ignored"))
	for _, tc := range []struct {
		name, ref, target string
		policy            corev1.PullPolicy
	}{
		{"oci-img-vol-0", ociImageTestRef, "/opt/scion-cli", corev1.PullIfNotPresent},
		{"oci-img-vol-1", "ghcr.io/org/cli:v2", "/opt/cli", corev1.PullAlways},
		{"oci-img-vol-2", "ghcr.io/org/local:v1", "/opt/local-cli", corev1.PullNever},
	} {
		vol := findVolume(pod, tc.name)
		require.NotNil(t, vol, tc.name)
		require.Equal(t, &corev1.ImageVolumeSource{Reference: tc.ref, PullPolicy: tc.policy}, vol.Image)
		require.Equal(t, &corev1.VolumeMount{Name: tc.name, MountPath: tc.target, ReadOnly: true}, findVolumeMount(agent, tc.name))
	}
}

// Goal: Apply the effective container pull policy to image mounts by default.
// Why: A private or offline cluster may disallow unexpected registry requests.
// Invariants: A per-volume override never changes its siblings or the agent image.
func TestBuildPod_OCIImageVolumePullPolicy(t *testing.T) {
	rt, _, _ := newTestK8sRuntime()
	var volumes []api.VolumeMount
	require.NoError(t, json.Unmarshal([]byte(`[
        {"type":"image", "source":"ghcr.io/org/tools:v1", "target":"/opt/tools"},
        {"type":"image", "source":"ghcr.io/org/data:v1", "target":"/opt/data", "pull_policy":"IfNotPresent"}
    ]`), &volumes))
	pod, err := rt.buildPod("default", RunConfig{
		Name: "test-agent", Image: "stack:v1", UnixUsername: "scion",
		Kubernetes: &api.KubernetesConfig{ImagePullPolicy: "Never"},
		Volumes:    volumes,
	})
	require.NoError(t, err)
	agent := &pod.Spec.Containers[0]
	require.Equal(t, corev1.PullNever, agent.ImagePullPolicy)
	for target, policy := range map[string]corev1.PullPolicy{"/opt/tools": corev1.PullNever, "/opt/data": corev1.PullIfNotPresent} {
		mount := findVolumeMountByPath(agent, target)
		require.NotNil(t, mount, target)
		require.True(t, mount.ReadOnly)
		volume := findVolume(pod, mount.Name)
		require.NotNil(t, volume)
		require.NotNil(t, volume.Image)
		require.Equal(t, policy, volume.Image.PullPolicy)
	}
}

// Goal: Preserve native registry authentication while adding a private bundle.
// Why: Pull secrets belong to the pod, not the image volume or agent filesystem.
// Invariants: The serialized pod retains both pull secrets, their order and the mount.
func TestBuildPod_OCIImageVolumePullSecrets(t *testing.T) {
	rt, _, _ := newTestK8sRuntime()
	pod, err := rt.buildPod("default", RunConfig{
		Name: "test-agent", Image: "stack:v1", UnixUsername: "scion",
		Kubernetes: &api.KubernetesConfig{ImagePullPolicy: "Always", ServiceAccountName: "agent-pulls"},
	})
	require.NoError(t, err)
	pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "stack-registry"}, {Name: "tools-registry"}}
	before := pod.DeepCopy()
	v := api.VolumeMount{Type: "image", Source: ociImageTestRef, Target: "/opt/tools/", ReadOnly: true}
	require.NoError(t, v.Validate())
	target, err := addOCIImagePodVolume(pod, 0, v)
	require.NoError(t, err)
	require.Equal(t, "/opt/tools", target)

	encoded, err := json.Marshal(pod)
	require.NoError(t, err)
	var wire corev1.Pod
	require.NoError(t, json.Unmarshal(encoded, &wire))
	require.Equal(t, before.Spec.ImagePullSecrets, wire.Spec.ImagePullSecrets)
	require.Equal(t, "agent-pulls", wire.Spec.ServiceAccountName)
	require.Len(t, wire.Spec.Volumes, len(before.Spec.Volumes)+1)
	agent := &wire.Spec.Containers[0]
	require.Len(t, agent.VolumeMounts, len(before.Spec.Containers[0].VolumeMounts)+1)
	mount := findVolumeMountByPath(agent, target)
	require.NotNil(t, mount)
	require.True(t, mount.ReadOnly)
	volume := findVolume(&wire, mount.Name)
	require.NotNil(t, volume)
	require.Equal(t, &corev1.ImageVolumeSource{Reference: ociImageTestRef, PullPolicy: corev1.PullAlways}, volume.Image)
}

// Goal: Exercise OCI isolation on an actual NFS provisioning PodSpec.
// Why: An empty watch or a pod without init containers would pass vacuously.
// Invariants: Only the workspace is probed; only the agent gets the image.
func TestBuildPod_OCIImageVolumeNFS(t *testing.T) {
	cfg := nfsBaseConfig("test-oci-nfs")
	cfg.Volumes = []api.VolumeMount{{Type: "image", Source: ociImageTestRef, Target: "/opt/tools", ReadOnly: true}}
	pod, err := newNFSTestK8sRuntime().buildPod("default", cfg)
	require.NoError(t, err)
	mount := findVolumeMountByPath(&pod.Spec.Containers[0], "/opt/tools")
	require.NotNil(t, mount)
	require.NotEmpty(t, pod.Spec.InitContainers)
	for i := range pod.Spec.InitContainers {
		ic := &pod.Spec.InitContainers[i]
		require.Nil(t, findVolumeMount(ic, mount.Name), ic.Name)
	}
	watch := newPodMountWatch(pod, cfg)
	require.NotContains(t, watch.sources, mount.Name)
	targets := volumeHealthTargets(pod, watch)
	require.Len(t, targets, 1)
	require.Equal(t, nfsVolWorkspace, targets[0].volume)
	require.Equal(t, "/workspace", targets[0].mountPath)
}

// Goal: Reject malformed OCI configuration at both launch boundaries.
// Why: Waiting until pod creation can leave shared directory claims behind.
// Invariants: Errors are typed; neither Kubernetes client receives a request.
func TestBuildPod_OCIImageVolumeValidation(t *testing.T) {
	var writable api.VolumeMount
	require.NoError(t, json.Unmarshal([]byte(`{"type":"image","source":"ghcr.io/org/cli:v1","target":"/opt/cli","read_only":false}`), &writable))
	for _, tc := range []struct {
		name    string
		vol     api.VolumeMount
		wantErr string
	}{
		{"writable", writable, "read_only"},
		{"missing source", api.VolumeMount{Type: "image", Target: "/opt/cli", ReadOnly: true}, "missing required field: source"},
		{"whitespace", api.VolumeMount{Type: "image", Source: "ghcr.io/org/cli :v1", Target: "/opt/cli", ReadOnly: true}, "must not contain whitespace"},
		{"relative", api.VolumeMount{Type: "image", Source: ociImageTestRef, Target: "opt/cli", ReadOnly: true}, "must be an absolute path"},
		{"traversal", api.VolumeMount{Type: "image", Source: ociImageTestRef, Target: "/opt/../etc", ReadOnly: true}, `must not contain ".." segments`},
		{"root", api.VolumeMount{Type: "image", Source: ociImageTestRef, Target: "/", ReadOnly: true}, "cannot mount at filesystem root"},
		{"workspace", api.VolumeMount{Type: " IMAGE ", Source: ociImageTestRef, Target: "/workspace/", ReadOnly: true}, "cannot mount at /workspace"},
		{"unknown policy", api.VolumeMount{Type: "image", Source: ociImageTestRef, Target: "/opt/cli", ReadOnly: true, PullPolicy: "Bogus"}, "invalid pull_policy"},
		{"misplaced policy", api.VolumeMount{Type: "gcs", Bucket: "b", Target: "/data", PullPolicy: "Always"}, "pull_policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, client, dynamic := newTestK8sRuntime()
			cfg := RunConfig{
				Name: "test-agent", Image: "test:latest", UnixUsername: "scion", ProjectID: "proj-123",
				SharedDirs: []api.SharedDir{{Name: "data"}},
				Volumes:    []api.VolumeMount{tc.vol},
			}
			_, err := rt.buildPod("default", cfg)
			require.ErrorContains(t, err, tc.wantErr)
			requireLaunchFailure(t, err, api.LaunchCodeContainerConfig, api.LaunchStepLaunching, "")
			_, err = rt.Run(t.Context(), cfg)
			require.ErrorContains(t, err, tc.wantErr)
			requireLaunchFailure(t, err, api.LaunchCodeContainerConfig, api.LaunchStepLaunching, "")
			require.Empty(t, client.Actions())
			require.Empty(t, dynamic.Actions())
		})
	}
}

// Goal: Refuse normalized mount collisions involving an image in either order.
// Why: GCS, secrets and shared directories all feed the final agent mount list.
// Invariants: Distinct paths and conflicts solely between legacy mounts are unaffected.
func TestBuildPod_OCIImageVolumeMountConflicts(t *testing.T) {
	rt, _, _ := newTestK8sRuntime()
	image := api.VolumeMount{Type: "image", Source: ociImageTestRef, Target: "/opt/tools/", ReadOnly: true}
	otherImage, sharedImage, secretImage := image, image, image
	otherImage.Target = "/opt/tools"
	sharedImage.Target = "/scion-volumes/tools"
	secretImage.Target = k8sStagingDir(k8sAgentSecretsVolume)
	gcs := api.VolumeMount{Type: "gcs", Bucket: "my-bucket", Target: "/opt/tools"}
	gcsAlias := gcs
	gcsAlias.Target = "/opt//tools/"
	data := api.VolumeMount{Type: "gcs", Bucket: "data-bucket", Target: "/data"}
	for _, tc := range []struct {
		name     string
		volumes  []api.VolumeMount
		conflict bool
	}{
		{"duplicate images", []api.VolumeMount{image, otherImage}, true},
		{"shared directory", []api.VolumeMount{sharedImage}, true},
		{"staged secret", []api.VolumeMount{secretImage}, true},
		{"GCS first", []api.VolumeMount{gcs, image}, true},
		{"OCI first", []api.VolumeMount{image, gcs}, true},
		{"normalized GCS first", []api.VolumeMount{gcsAlias, otherImage}, true},
		{"normalized GCS last", []api.VolumeMount{otherImage, gcsAlias}, true},
		{"distinct GCS first", []api.VolumeMount{data, image}, false},
		{"distinct OCI first", []api.VolumeMount{image, data}, false},
		{"legacy duplicates", []api.VolumeMount{data, data, image}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod, err := rt.buildPod("default", RunConfig{
				Name: "test-agent", Image: "test:latest", UnixUsername: "scion",
				SharedDirs:      []api.SharedDir{{Name: "tools", ReadOnly: true}},
				ResolvedSecrets: []api.ResolvedSecret{{Name: "API_FILE", Type: "file", Target: "/etc/custom/token", Value: "secret", Source: "user"}},
				Volumes:         tc.volumes,
			})
			if tc.conflict {
				require.ErrorIs(t, err, ErrInvalidVolumeConfig)
				require.ErrorContains(t, err, "conflicts with an existing pod mount")
				requireLaunchFailure(t, err, api.LaunchCodeContainerConfig, api.LaunchStepPodCreate, "")
				require.Nil(t, pod)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, findVolumeMountByPath(&pod.Spec.Containers[0], "/opt/tools"))
			require.NotNil(t, findVolumeMountByPath(&pod.Spec.Containers[0], data.Target))
		})
	}
}
