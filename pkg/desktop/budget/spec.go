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
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// RequestOfSpec measures an agent resource spec as a budget Request: in
// each dimension the requests value when set, else the limits value (the
// Kubernetes rule for a container with a limit and no request), else zero
// (unspecified, charged at the class default). The Hub measures the spec
// it knows at admission with it and the Runtime Broker measures the spec
// it resolves at start against the admitted ceiling (api.ResourceCeiling),
// so both sides price one spec the same way. A nil spec is the zero
// Request. A malformed, negative, overflowing or over-long quantity is an
// ErrInvalidRequest naming the field: callers fail closed.
func RequestOfSpec(spec *api.ResourceSpec) (Request, error) {
	if spec == nil {
		return Request{}, nil
	}
	cpu, err := measure(spec.Requests.CPU, spec.Limits.CPU, "cpu", ParseCPUMillis)
	if err != nil {
		return Request{}, err
	}
	mem, err := measure(spec.Requests.Memory, spec.Limits.Memory, "memory", ParseMemoryMiB)
	if err != nil {
		return Request{}, err
	}
	return Request{CPUMillis: cpu, MemoryMiB: mem}, nil
}

// RequestOfEffectiveSpec measures the request a Kubernetes pod will
// actually be scheduled with: the common spec with the cpu/memory entries
// of kubernetes.resources folded over it, mirroring
// buildK8sResourceRequirements, where that map is applied on top and wins
// over the common spec for both requests and limits. Measuring only the
// common spec would let an agent declare a small resources request for
// budget accounting while kubernetes.resources raises the pod's effective
// CPU/memory far above the charge and the ceiling derived from it.
// Extended resources in the map (for example GPUs) are not priced by the
// budget and are ignored here, as they are in RequestOfSpec.
func RequestOfEffectiveSpec(spec *api.ResourceSpec, k8s *api.K8sResources) (Request, error) {
	if k8s == nil {
		return RequestOfSpec(spec)
	}
	effective := api.ResourceSpec{}
	if spec != nil {
		effective = *spec
	}
	if v, ok := k8s.Requests["cpu"]; ok {
		effective.Requests.CPU = v
	}
	if v, ok := k8s.Requests["memory"]; ok {
		effective.Requests.Memory = v
	}
	if v, ok := k8s.Limits["cpu"]; ok {
		effective.Limits.CPU = v
	}
	if v, ok := k8s.Limits["memory"]; ok {
		effective.Limits.Memory = v
	}
	return RequestOfSpec(&effective)
}

// measure parses one dimension: request when set, else limit.
func measure(request, limit, name string, parse func(string) (int64, error)) (int64, error) {
	field, value := "requests."+name, request
	if value == "" {
		field, value = "limits."+name, limit
	}
	v, err := parse(value)
	if err != nil {
		return 0, fmt.Errorf("%s %q: %w", field, value, err)
	}
	return v, nil
}

// Exceeds reports whether r needs more than ceiling in either dimension.
// A nil or empty ceiling bounds nothing.
func (r Request) Exceeds(ceiling *api.ResourceCeiling) bool {
	if ceiling.IsEmpty() {
		return false
	}
	return r.CPUMillis > ceiling.CPUMillis || r.MemoryMiB > ceiling.MemoryMiB
}
