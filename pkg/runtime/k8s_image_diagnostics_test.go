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

// Goal: Verify ImageVolume errors at the API and kubelet boundaries.
// Why: Volume and container pulls use the same Kubernetes status reasons.
// Invariants: Fake clients only; raw messages and references stay private.
package runtime

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	k8stesting "k8s.io/client-go/testing"
)

const diagnosticRef = "private.example/org/tools:v2"

// Goal: Make both image and unrelated volume failures observable.
// Why: An unrelated pod failure must not be attributed to the image.
// Invariants: The volume image differs from the container image.
func imageDiagnosticPod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: mountTestPod, UID: mountTestUID}, Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: agentContainerName, Image: "private.example/org/base:v2"}},
		Volumes: []corev1.Volume{
			{Name: "other", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "tools", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: diagnosticRef}}},
		},
	}}
}

// Goal: Distinguish admission refusal from unrelated create failures.
// Why: An old API may reject the field or report a missing source.
// Invariants: Preserve the original cause without rendering API input.
func TestImageVolumeAdmission(t *testing.T) {
	restricted := func(kind string) error {
		return k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "private-name", errors.New(`violates PodSecurity "restricted:latest": restricted volume types (volume "oci-img-vol-0" uses restricted volume type "`+kind+`")`))
	}
	gkeWarden := func(kind string) error {
		return &k8serrors.StatusError{ErrStatus: metav1.Status{
			Status:  metav1.StatusFailure,
			Code:    http.StatusBadRequest,
			Reason:  metav1.StatusReason("GKE Warden constraints violations"),
			Message: `admission webhook "warden-validating.common-webhooks.networking.gke.io" denied the request: Violations details: {"[denied by autopilot-volume-type-limitation]":["Pod private-name contains invalid volume type ` + kind + `; Autopilot only allows volume types: [configMap csi]"]}`,
		}}
	}
	require.NotErrorAs(t, podCreateError(&corev1.Pod{}, restricted("image")), new(*LaunchFailure))
	require.NotErrorAs(t, podCreateError(&corev1.Pod{}, gkeWarden("image")), new(*LaunchFailure))
	invalid := func(i int) error {
		return k8serrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "private-name", field.ErrorList{
			field.Required(field.NewPath("spec", "volumes").Index(i), "must specify a volume type"),
		})
	}
	for _, tc := range []struct {
		name     string
		cause    error
		rejected bool
	}{
		{"missing volume type", invalid(1), true},
		{"restricted image", restricted("image"), true},
		{"restricted host path", restricted("hostPath"), false},
		{"gke warden image", gkeWarden("image"), true},
		{"gke warden host path", gkeWarden("hostPath"), false},
		{"structured cause", &k8serrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonInvalid, Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Field: "spec.volumes[1].image.reference", Message: "private"}}}}}, true},
		{"unknown field", k8serrors.NewBadRequest(`unknown field "spec.volumes[1].image" private`), true},
		{"gate", k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "private-name", errors.New("ImageVolume feature gate disabled")), true},
		{"wrong index", invalid(0), false},
		{"base image", k8serrors.NewBadRequest(`invalid spec.containers[0].image`), false},
		{"quota", k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "p", errors.New("quota exceeded")), false},
		{"connection", context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, client := mountTestRuntime(time.Nanosecond)
			client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) { return true, nil, tc.cause })
			_, err := rt.createPodWithTerminationWait(context.Background(), "default", imageDiagnosticPod(), RunConfig{}, false)
			require.ErrorIs(t, err, tc.cause)
			if !tc.rejected {
				require.NotErrorAs(t, err, new(*LaunchFailure))
				require.EqualError(t, err, "failed to create pod: "+tc.cause.Error())
				return
			}
			requireLaunchFailure(t, err, api.LaunchCodeContainerConfig, api.LaunchStepPodCreate, "ImageVolumeRejected")
			require.ErrorContains(t, err, "ImageVolume")
			require.NotContains(t, err.Error(), "private")
		})
	}
}

// Goal: Catch persistent mount and pull failures even after init completed.
// Why: Kubelet resolves volume images when starting the consuming container.
// Invariants: Recurrence is required; no NFS probe or private event text.
func TestImageVolumeEvents(t *testing.T) {
	for _, tc := range []struct{ reason, message, want string }{
		{"FailedMount", `MountVolume.SetUp failed for volume "tools": private`, "ImageVolumeMountFailed"},
		{"FailedMount", `unmounted volumes=[tools], private`, "ImageVolumeMountFailed"},
		{"Failed", `Error: ImageVolumeMountFailed: private`, "ImageVolumeMountFailed"},
		{"FailedMount", `failed to mount image volume: private`, "ImageVolumeMountFailed"},
		{"Failed", `Failed to pull image "` + diagnosticRef + `": private`, "ImageVolumePullFailed"},
		{"BackOff", `Back-off pulling image "` + diagnosticRef + `"`, "ImageVolumePullFailed"},
	} {
		t.Run(tc.message, func(t *testing.T) {
			rt, client := mountTestRuntime(time.Nanosecond)
			pod := imageDiagnosticPod()
			watch := newPodMountWatch(pod, RunConfig{})
			require.Empty(t, watch.sources)
			status := statusMountWaiting
			status.InitContainerStatuses = []corev1.ContainerStatus{initState(corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed"}})}
			scriptMountPodGets(client, status)
			l := scriptMountEvents(client, nil, recurring(tc.reason, tc.message))
			err := rt.waitForPodReady(context.Background(), "default", mountTestPod, launchHooks{}, watch)
			requireLaunchFailure(t, err, api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, tc.want)
			require.ErrorContains(t, err, "ImageVolume")
			require.NotContains(t, err.Error(), "private")
			require.Equal(t, 2, l.calls())
		})
	}
}

// Goal: Preserve ordinary container errors and classify specific CRI failures.
// Why: ImagePullBackOff alone does not identify the offending image.
// Invariants: Do not depend on Events RBAC for a precise waiting message.
func TestImageVolumeWaiting(t *testing.T) {
	for _, tc := range []struct{ reason, message, want string }{
		{"CreateContainerError", `ImageVolumeMountFailed: private`, "ImageVolumeMountFailed"},
		{"ErrImageNeverPull", `Container image "` + diagnosticRef + `" is not present with pull policy of Never`, "ImageVolumePullFailed"},
		{"ErrImagePull", `failed to pull and unpack image "` + diagnosticRef + `": private`, "ImageVolumePullFailed"},
		{"ImagePullBackOff", `Back-off pulling image "` + diagnosticRef + `"`, "ImageVolumePullFailed"},
		{"ImagePullBackOff", `Back-off pulling image "` + diagnosticRef + `1"`, ""},
		{"ErrImagePull", `authorization failed`, ""},
	} {
		t.Run(tc.message, func(t *testing.T) {
			rt, client := mountTestRuntime(time.Nanosecond)
			status := statusMountWaiting
			status.ContainerStatuses = []corev1.ContainerStatus{mainWaiting(tc.reason, tc.message)}
			scriptMountPodGets(client, status)
			err := rt.waitForPodReady(context.Background(), "default", mountTestPod, launchHooks{}, newPodMountWatch(imageDiagnosticPod(), RunConfig{}))
			if tc.want == "" {
				requireLaunchFailure(t, err, api.LaunchCodeImagePullFailed, api.LaunchStepContainerCreate, tc.reason)
				return
			}
			requireLaunchFailure(t, err, api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, tc.want)
			require.NotContains(t, err.Error(), "private")
		})
	}
}

// Goal: Catch silent pruning only after async cleanup has a handle.
// Why: An older API can accept the pod while losing the requested source.
// Invariants: Fake API only, no readiness polling or real cluster operations.
func TestImageVolumePrunedByAPI(t *testing.T) {
	rt, client := mountTestRuntime(time.Nanosecond)
	config := RunConfig{Name: "pruned-agent", Image: "stack:v1", UnixUsername: "scion", Volumes: []api.VolumeMount{{Type: "image", Source: diagnosticRef, Target: "/opt/tools", ReadOnly: true}}}
	rec := &hookRecorder{}
	rec.apply(&config)
	client.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
		admitted := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		admitted.UID = mountTestUID
		for i, v := range admitted.Spec.Volumes {
			if v.Image != nil {
				admitted.Spec.Volumes[i].VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
			}
		}
		return true, admitted, nil
	})
	name, err := rt.Run(context.Background(), config)
	requireLaunchFailure(t, err, api.LaunchCodeContainerConfig, api.LaunchStepPodCreate, "ImageVolumeRejected")
	require.Equal(t, config.Name, name)
	_, handles := rec.snapshot()
	require.NotEmpty(t, handles)
	require.Equal(t, string(mountTestUID), handles[len(handles)-1].UID)
}

// Goal: Match rewritten references, not old tags or container images.
// Why: Admission may pin to a digest or inject a sidecar using the same image.
// Invariants: Do not mistake a reference collision for proof of a volume pull.
func TestImageVolumeAdmittedReferences(t *testing.T) {
	pod := imageDiagnosticPod()
	watch := newPodMountWatch(pod, RunConfig{})
	pod.Spec.Volumes[1].Image.Reference = "mirror.example/tools:v2"
	require.NoError(t, watch.verifyImageSources(pod))
	require.Equal(t, "tools", watch.imagePullVolume(`Failed to pull image "mirror.example/tools:v2"`))
	require.Empty(t, watch.imagePullVolume(`Failed to pull image "`+diagnosticRef+`"`))
	pod.Spec.InitContainers = []corev1.Container{{Image: "mirror.example/tools:v2"}}
	require.NoError(t, watch.verifyImageSources(pod))
	require.Empty(t, watch.imagePullVolume(`Failed to pull image "mirror.example/tools:v2"`))
	require.NoError(t, podMountWatch{}.verifyImageSources(&corev1.Pod{}))
}

// Goal: Reject stale, cross-volume and cross-pod evidence.
// Why: The same pod can have both NFS and image failures, or recover.
// Invariants: Increasing counts on other volumes cannot satisfy recurrence.
func TestImageVolumeNoFalseAttribution(t *testing.T) {
	rt, client := mountTestRuntime(time.Nanosecond)
	pod := imageDiagnosticPod()
	watch := newPodMountWatch(pod, RunConfig{})
	watch.sources = inlineMountWatch().sources
	scriptMountPodGets(client, statusMountWaiting, statusMountWaiting, statusMountWaiting, statusRunning)
	scriptMountEvents(client, nil, func(n int) []corev1.Event {
		if n == 1 {
			return []corev1.Event{podEvent(mountTestUID, "FailedMount", msgInlineAccessDenied, 1)}
		}
		return []corev1.Event{
			podEvent("old-pod", "FailedMount", `for volume "tools"`, int32(n)),
			podEvent(mountTestUID, "FailedMount", `for volume "other"`, int32(n)),
			podEvent(mountTestUID, "Failed", `Failed to pull image "base:ImageVolume"`, int32(n)),
			podEvent(mountTestUID, "FailedMount", `for volume "tools"`, 5),
			podEvent(mountTestUID, "Pulled", `Container image "`+diagnosticRef+`" already present`, int32(n)),
		}
	})
	require.NoError(t, rt.waitForPodReady(context.Background(), "default", mountTestPod, launchHooks{}, watch))
}

// Goal: Recover volume pulls from ambiguous Waiting messages without misattribution.
// Why: Kubelet sometimes exposes the failed reference only in a pod Event.
// Invariants: One UID-bound lookup at most; no stale or speculative diagnoses.
func TestImageVolumeAmbiguousPull(t *testing.T) {
	failed := podEvent(mountTestUID, "Failed", `Failed to pull image "`+diagnosticRef+`": private`, 1)
	old := failed
	old.InvolvedObject.UID = "earlier"
	stale := failed
	stale.LastTimestamp = metav1.NewTime(time.Unix(1, 0))
	other := podEvent(mountTestUID, "Failed", `Failed to pull image "base:v2": private`, 1)
	pulled := podEvent(mountTestUID, "Pulled", `Successfully pulled image "`+diagnosticRef+`"`, 1)
	for _, tc := range []struct {
		name, msg           string
		events              []corev1.Event
		unavailable, volume bool
		reads               int
	}{
		{"volume", "denied", []corev1.Event{failed}, false, true, 1},
		{"previous UID", "denied", []corev1.Event{old}, false, false, 1},
		{"stale", "denied", []corev1.Event{stale}, false, false, 1},
		{"recovered", "denied", []corev1.Event{failed, pulled}, false, false, 1},
		{"unrelated", "denied", []corev1.Event{other}, false, false, 1},
		{"base waiting", other.Message, []corev1.Event{failed}, false, false, 0},
		{"events unavailable", "denied", nil, true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, client := mountTestRuntime(time.Nanosecond)
			status := statusMountWaiting
			status.ContainerStatuses = []corev1.ContainerStatus{mainWaiting("ErrImagePull", tc.msg)}
			scriptMountPodGets(client, status)
			var listErr error
			if tc.unavailable {
				listErr = errors.New("forbidden")
			}
			l := scriptMountEvents(client, listErr, func(int) []corev1.Event { return tc.events })
			err := rt.waitForPodReady(context.Background(), "default", mountTestPod, launchHooks{}, newPodMountWatch(imageDiagnosticPod(), RunConfig{}))
			require.Equal(t, tc.reads, l.calls())
			if tc.volume {
				requireLaunchFailure(t, err, api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, "ImageVolumePullFailed")
				require.NotContains(t, err.Error(), "private")
			} else {
				requireLaunchFailure(t, err, api.LaunchCodeImagePullFailed, api.LaunchStepContainerCreate, "ErrImagePull")
			}
		})
	}
}

// Goal: Diagnose a recurring CRI event even when CreateContainerError is opaque.
// Why: This waiting reason is retryable, unlike the terminal pull path.
// Invariants: A transient event is not enough; require recurrence after grace.
func TestImageVolumeAmbiguousCreate(t *testing.T) {
	rt, client := mountTestRuntime(time.Nanosecond)
	status := statusMountWaiting
	status.ContainerStatuses = []corev1.ContainerStatus{mainWaiting("CreateContainerError", "container create failed")}
	scriptMountPodGets(client, status)
	l := scriptMountEvents(client, nil, recurring("Failed", "Error: ImageVolumeMountFailed: private"))
	err := rt.waitForPodReady(context.Background(), "default", mountTestPod, launchHooks{}, newPodMountWatch(imageDiagnosticPod(), RunConfig{}))
	requireLaunchFailure(t, err, api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, "ImageVolumeMountFailed")
	require.Equal(t, 2, l.calls())
}

// Goal: Match containerd-normalized short and untagged refs in pull diagnostics.
// Why: Kubelet adds docker.io/library and :latest when the pod spec omits them.
// Invariants: Ambiguous container-vs-volume collisions stay masked after normalization.
func TestImageVolumeCanonicalRefDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, volRef, containerRef, msg string
		wantVolume                      bool
	}{
		{name: "untagged_registry", volRef: "ghcr.io/org/cli", containerRef: "base:v1", msg: `failed to pull and unpack image "ghcr.io/org/cli:latest": denied`, wantVolume: true},
		{name: "short_docker_org", volRef: "myorg/cli:v1", containerRef: "base:v1", msg: `failed to pull and unpack image "docker.io/myorg/cli:v1": denied`, wantVolume: true},
		{name: "library_short", volRef: "cli", containerRef: "base:v1", msg: `failed to pull and unpack image "docker.io/library/cli:latest": denied`, wantVolume: true},
		{name: "docker_io_library_short", volRef: "docker.io/cli", containerRef: "base:v1", msg: `failed to pull and unpack image "docker.io/library/cli:latest": denied`, wantVolume: true},
		{name: "index_docker_io_library_short", volRef: "index.docker.io/cli", containerRef: "base:v1", msg: `failed to pull and unpack image "docker.io/library/cli:latest": denied`, wantVolume: true},
		{name: "container_collision_normalized", volRef: "cli", containerRef: "docker.io/library/cli:latest", msg: `failed to pull and unpack image "docker.io/library/cli:latest": denied`, wantVolume: false},
		{name: "docker_io_container_collision", volRef: "docker.io/cli", containerRef: "docker.io/library/cli:latest", msg: `failed to pull and unpack image "docker.io/library/cli:latest": denied`, wantVolume: false},
		{name: "uppercase_registry_host", volRef: "MyReg.IO/team/cli:v1", containerRef: "base:v1", msg: `failed to pull and unpack image "myreg.io/team/cli:v1": denied`, wantVolume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: mountTestPod, UID: mountTestUID}, Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: agentContainerName, Image: tc.containerRef}},
				Volumes:    []corev1.Volume{{Name: "tools", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: tc.volRef}}}},
			}}
			watch := newPodMountWatch(pod, RunConfig{})
			err := watch.imageWaitingError("ErrImagePull", tc.msg)
			if tc.wantVolume {
				requireLaunchFailure(t, err, api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, api.ImageVolumePullFailed)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Goal: Fall back to pod Events when ErrImageNeverPull omits the image reference.
// Why: imageEvent handles ErrImageNeverPull, so waitingForMounts must keep polling.
// Invariants: Classify only after recurring volume event past grace.
func TestImageVolumeErrImageNeverPullFallback(t *testing.T) {
	rt, client := mountTestRuntime(time.Nanosecond)
	status := statusMountWaiting
	status.ContainerStatuses = []corev1.ContainerStatus{mainWaiting("ErrImageNeverPull", "image not present locally")}
	scriptMountPodGets(client, status)
	l := scriptMountEvents(client, nil, recurring("ErrImageNeverPull", `Failed to pull image "`+diagnosticRef+`": never pull`))
	err := rt.waitForPodReady(t.Context(), "default", mountTestPod, launchHooks{}, newPodMountWatch(imageDiagnosticPod(), RunConfig{}))
	requireLaunchFailure(t, err, api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, api.ImageVolumePullFailed)
	require.Equal(t, 2, l.calls())
}
