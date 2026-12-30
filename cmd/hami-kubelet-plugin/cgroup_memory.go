/*
Copyright 2026 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

// The apply-cuda-memory-limits hook, which nvcdi adds to every full-GPU CDI
// device spec, reads these variables from the container and sets the limit on
// the container's cgroup through NVML. Values are in MiB.
const (
	cgroupMemoryLimitEnv   = "NVIDIA_GPU_MEMORY_LIMIT"
	cgroupMemoryRequestEnv = "NVIDIA_GPU_MEMORY_REQUEST"
	cgroupMemoryEnvPrefix  = "NVIDIA_GPU_MEMORY_"
)

// GetCgroupMemoryLimitEdits returns the CDI edits that limit the claim's GPU
// memory with the driver's cgroup support instead of HAMi-Core: no library,
// cache directory or Pod label, only the limit variables. The hook applies one
// value to every GPU of the container, so all GPUs of the claim must have the
// same limit. The request stays 0 so that the hook does not reserve memory on
// the container's ancestor cgroups.
func (m *HAMiCoreManager) GetCgroupMemoryLimitEdits(ctx context.Context, claim *resourceapi.ResourceClaim, devs AllocatableDevices) (*cdiapi.ContainerEdits, error) {
	if err := m.validateCgroupMemoryEnv(ctx, claim); err != nil {
		return nil, err
	}

	capacity := m.getConsumableCapacityMap(claim)
	var limitMiB uint64
	for _, name := range slices.Sorted(maps.Keys(devs)) {
		memory := devs[name].HAMiGpu.memory()
		if q, ok := capacity[name]["memory"]; ok {
			v, ok := q.AsInt64()
			if !ok || v <= 0 {
				return nil, fmt.Errorf("invalid memory capacity %s for device %s", q.String(), name)
			}
			memory = uint64(v)
		}
		mib := memory / bytesPerMiB
		if mib == 0 {
			return nil, fmt.Errorf("device %s has no memory to limit", name)
		}
		if limitMiB != 0 && mib != limitMiB {
			return nil, fmt.Errorf("cgroup memory limits allow one limit per container, got %d MiB and %d MiB", limitMiB, mib)
		}
		limitMiB = mib
	}
	if limitMiB == 0 {
		return nil, fmt.Errorf("claim %s has no HAMi devices", claim.UID)
	}

	return &cdiapi.ContainerEdits{
		ContainerEdits: &cdispec.ContainerEdits{
			Env: []string{
				fmt.Sprintf("%s=%d", cgroupMemoryLimitEnv, limitMiB),
				cgroupMemoryRequestEnv + "=0",
			},
		},
	}, nil
}

// validateCgroupMemoryEnv rejects containers of the claim that set the limit
// variables themselves. Runtimes built with CDI v1.1.0 or older, such as
// containerd before 2.4, append the CDI value after the container's own
// environment, and the hook applies the first value it finds, so the
// container's value wins. CDI v1.1.1 replaces the existing entry instead.
// Prepare only sees the Pod spec, so two sources stay open on the older
// runtimes: ENV in the image, and an envFrom source without a prefix, whose
// keys are only known once kubelet reads the ConfigMap or Secret.
func (m *HAMiCoreManager) validateCgroupMemoryEnv(ctx context.Context, claim *resourceapi.ResourceClaim) error {
	pod, _, err := m.resolveClaimToPod(ctx, claim)
	if err != nil {
		return fmt.Errorf("resolve claim %s to pod/container: %w", claim.UID, err)
	}
	alias, err := podClaimAliasForResourceClaim(pod, claim.Name)
	if err != nil {
		return err
	}
	for _, ctr := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		if !slices.ContainsFunc(ctr.Resources.Claims, func(c corev1.ResourceClaim) bool { return c.Name == alias }) {
			continue
		}
		for _, env := range ctr.Env {
			if strings.HasPrefix(env.Name, cgroupMemoryEnvPrefix) {
				return fmt.Errorf("container %q sets %s, which the driver sets from the claim", ctr.Name, env.Name)
			}
		}
		for _, source := range ctr.EnvFrom {
			p := source.Prefix
			if p != "" && (strings.HasPrefix(p, cgroupMemoryEnvPrefix) || strings.HasPrefix(cgroupMemoryEnvPrefix, p)) {
				return fmt.Errorf("container %q envFrom prefix %s can set %s variables, which the driver sets from the claim", ctr.Name, p, cgroupMemoryEnvPrefix)
			}
		}
	}
	return nil
}
