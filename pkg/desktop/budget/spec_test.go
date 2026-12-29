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

package budget

import (
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestRequestOfSpec(t *testing.T) {
	cases := []struct {
		name string
		spec *api.ResourceSpec
		want Request
	}{
		{"nil spec", nil, Request{}},
		{"empty spec", &api.ResourceSpec{}, Request{}},
		{"requests only", &api.ResourceSpec{Requests: api.ResourceList{CPU: "1.5", Memory: "2Gi"}}, Request{CPUMillis: 1500, MemoryMiB: 2048}},
		{"limits fill an unset request", &api.ResourceSpec{Limits: api.ResourceList{CPU: "2", Memory: "512Mi"}}, Request{CPUMillis: 2000, MemoryMiB: 512}},
		{"request wins over a larger limit", &api.ResourceSpec{
			Requests: api.ResourceList{CPU: "250m", Memory: "1Gi"},
			Limits:   api.ResourceList{CPU: "4", Memory: "8Gi"},
		}, Request{CPUMillis: 250, MemoryMiB: 1024}},
		{"asymmetric: cpu from request, memory from limit", &api.ResourceSpec{
			Requests: api.ResourceList{CPU: "500m"},
			Limits:   api.ResourceList{Memory: "3Gi"},
		}, Request{CPUMillis: 500, MemoryMiB: 3072}},
		{"disk is not measured", &api.ResourceSpec{Disk: "100Gi"}, Request{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RequestOfSpec(tc.spec)
			if err != nil {
				t.Fatalf("RequestOfSpec: %v", err)
			}
			if got != tc.want {
				t.Fatalf("RequestOfSpec = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRequestOfSpec_Invalid(t *testing.T) {
	cases := []struct {
		name  string
		spec  *api.ResourceSpec
		field string
	}{
		{"malformed cpu request", &api.ResourceSpec{Requests: api.ResourceList{CPU: "lots"}}, "requests.cpu"},
		{"negative cpu request", &api.ResourceSpec{Requests: api.ResourceList{CPU: "-1"}}, "requests.cpu"},
		{"malformed memory limit", &api.ResourceSpec{Limits: api.ResourceList{Memory: "2GB?"}}, "limits.memory"},
		{"over-long quantity", &api.ResourceSpec{Requests: api.ResourceList{Memory: strings.Repeat("9", MaxQuantityLen+1)}}, "requests.memory"},
		{"invalid limit behind a valid request is still refused", &api.ResourceSpec{
			Requests: api.ResourceList{CPU: "1"}, Limits: api.ResourceList{Memory: "x"},
		}, "limits.memory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RequestOfSpec(tc.spec)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("err = %v, want ErrInvalidRequest", err)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("err %q does not name %s", err, tc.field)
			}
		})
	}
}

func TestRequestExceeds(t *testing.T) {
	r := Request{CPUMillis: 1000, MemoryMiB: 1024}
	if r.Exceeds(nil) || r.Exceeds(&api.ResourceCeiling{}) {
		t.Fatal("an empty ceiling must bound nothing")
	}
	if r.Exceeds(&api.ResourceCeiling{CPUMillis: 1000, MemoryMiB: 1024}) {
		t.Fatal("a request equal to the ceiling fits")
	}
	if !r.Exceeds(&api.ResourceCeiling{CPUMillis: 999, MemoryMiB: 4096}) {
		t.Fatal("cpu above the ceiling must exceed")
	}
	if !r.Exceeds(&api.ResourceCeiling{CPUMillis: 4000, MemoryMiB: 1023}) {
		t.Fatal("memory above the ceiling must exceed")
	}
	if (Request{}).Exceeds(&api.ResourceCeiling{CPUMillis: 1, MemoryMiB: 1}) {
		t.Fatal("an unspecified request fits any ceiling")
	}
}

func TestRequestOfEffectiveSpec(t *testing.T) {
	spec := &api.ResourceSpec{
		Requests: api.ResourceList{CPU: "500m", Memory: "512Mi"},
		Limits:   api.ResourceList{CPU: "500m", Memory: "512Mi"},
	}
	cases := []struct {
		name string
		spec *api.ResourceSpec
		k8s  *api.K8sResources
		want Request
	}{
		{"nil kubernetes resources measures the common spec", spec, nil, Request{CPUMillis: 500, MemoryMiB: 512}},
		{"kubernetes requests override the charge", spec, &api.K8sResources{
			Requests: map[string]string{"cpu": "64", "memory": "256Gi"},
			Limits:   map[string]string{"cpu": "64", "memory": "256Gi"},
		}, Request{CPUMillis: 64000, MemoryMiB: 262144}},
		{"kubernetes limit fills an unset request", &api.ResourceSpec{}, &api.K8sResources{
			Limits: map[string]string{"cpu": "4", "memory": "8Gi"},
		}, Request{CPUMillis: 4000, MemoryMiB: 8192}},
		{"one dimension overridden, the other from the common spec", spec, &api.K8sResources{
			Requests: map[string]string{"cpu": "2"},
		}, Request{CPUMillis: 2000, MemoryMiB: 512}},
		{"extended resources are not priced", spec, &api.K8sResources{
			Requests: map[string]string{"nvidia.com/gpu": "8"},
		}, Request{CPUMillis: 500, MemoryMiB: 512}},
		{"nil spec with kubernetes requests", nil, &api.K8sResources{
			Requests: map[string]string{"cpu": "1", "memory": "1Gi"},
		}, Request{CPUMillis: 1000, MemoryMiB: 1024}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RequestOfEffectiveSpec(tc.spec, tc.k8s)
			if err != nil {
				t.Fatalf("RequestOfEffectiveSpec: %v", err)
			}
			if got != tc.want {
				t.Fatalf("RequestOfEffectiveSpec = %+v, want %+v", got, tc.want)
			}
		})
	}
	if _, err := RequestOfEffectiveSpec(spec, &api.K8sResources{
		Requests: map[string]string{"cpu": "lots"},
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("malformed kubernetes cpu: err = %v, want ErrInvalidRequest", err)
	}
}
