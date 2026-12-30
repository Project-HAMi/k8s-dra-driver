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
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"

	"github.com/Project-HAMi/k8s-dra-driver/pkg/featuregates"
)

func setCgroupMemoryLimitsForTest(t *testing.T) {
	t.Helper()
	featuregatetesting.SetFeatureGatesDuringTest(t, featuregates.FeatureGates(), featuregatetesting.FeatureOverrides{
		featuregates.CgroupMemoryLimits: true,
	})
}

// With CgroupMemoryLimits, each claim on a shared GPU gets its own limit
// variables and nothing from HAMi-Core: no library mounts, no cache directory
// and no monitor label on the Pod.
func TestCgroupMemoryLimitsPrepareWritesCDISpec(t *testing.T) {
	ctx := context.Background()
	claimA := testHAMiClaim(t, "uid-a", 30, "4Gi")
	claimB := testHAMiClaim(t, "uid-b", 50, "2Gi")
	s := newTestPrepareDeviceState(t, claimA, claimB)
	setCgroupMemoryLimitsForTest(t)

	for _, tc := range []struct {
		claim *resourceapi.ResourceClaim
		limit string
	}{
		{claim: claimA, limit: "4096"},
		{claim: claimB, limit: "2048"},
	} {
		_, err := s.Prepare(ctx, tc.claim)
		require.NoError(t, err)

		uid := string(tc.claim.UID)
		edits := claimDeviceEdits(t, s, uid)
		require.Equal(t, "/dev/nvidia0", edits.DeviceNodes[0].Path, "the GPU device spec must be kept")
		require.Equal(t, []string{"NVIDIA_GPU_MEMORY_LIMIT=" + tc.limit, "NVIDIA_GPU_MEMORY_REQUEST=0"}, edits.Env)
		require.Empty(t, edits.Mounts, "HAMi-Core must not be mounted")

		pod, err := s.hamiCoreManager.clientset.CoreV1().Pods("default").Get(ctx, "pod-"+uid, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotContains(t, pod.Labels, hamiMonitorNodeLabel)
	}

	require.NoDirExists(t, filepath.Join(s.hamiCoreManager.containerHookPath, "vgpu", "containers"),
		"no HAMi-Core cache directory may be created")

	ref := kubeletplugin.NamespacedObject{
		UID:            claimA.UID,
		NamespacedName: types.NamespacedName{Namespace: claimA.Namespace, Name: claimA.Name},
	}
	require.NoError(t, s.Unprepare(ctx, ref))
	require.NoFileExists(t, claimSpecPath(s, "uid-a"))
}

// cgroupTestManager returns a manager whose Pod lister holds the claim's
// reserving Pod with one container that uses the claim. mutate edits the Pod.
func cgroupTestManager(t *testing.T, claim *resourceapi.ResourceClaim, mutate func(*corev1.Pod)) *HAMiCoreManager {
	t.Helper()
	consumer := claim.Status.ReservedFor[0]
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: claim.Namespace, Name: consumer.Name, UID: consumer.UID},
		Spec: corev1.PodSpec{
			NodeName:       "node-a",
			ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim.Name)}},
			Containers: []corev1.Container{{Name: "workload", Resources: corev1.ResourceRequirements{
				Claims: []corev1.ResourceClaim{{Name: "gpu"}},
			}}},
		},
	}
	if mutate != nil {
		mutate(pod)
	}
	return managerWithPods(t, pod)
}

func TestGetCgroupMemoryLimitEdits(t *testing.T) {
	gpu := func(index int, memoryMiB uint64) *AllocatableDevice {
		return (deviceLib{}).wrapHAMiCoreGpu(&AllocatableDevice{Gpu: &GpuInfo{
			UUID:        fmt.Sprintf("GPU-test-%d", index),
			nvmlIndex:   index,
			minor:       index,
			memoryBytes: ptr.To(memoryMiB * bytesPerMiB),
		}})
	}
	result := func(dev *AllocatableDevice, memory string) resourceapi.DeviceRequestAllocationResult {
		r := resourceapi.DeviceRequestAllocationResult{Request: "gpu", Driver: DriverName, Device: dev.CanonicalName()}
		if memory != "" {
			r.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{"memory": resource.MustParse(memory)}
		}
		return r
	}
	gpu0, gpu1, small := gpu(0, 16384), gpu(1, 16384), gpu(2, 8192)

	for _, tc := range []struct {
		name    string
		devices []*AllocatableDevice
		memory  []string
		want    string
		wantErr string
	}{
		{name: "one GPU", devices: []*AllocatableDevice{gpu0}, memory: []string{"3Gi"}, want: "3072"},
		{name: "two GPUs with the same limit", devices: []*AllocatableDevice{gpu0, gpu1}, memory: []string{"4Gi", "4Gi"}, want: "4096"},
		{name: "whole GPU", devices: []*AllocatableDevice{gpu0}, memory: []string{""}, want: "16384"},
		{name: "two GPUs with different limits", devices: []*AllocatableDevice{gpu0, gpu1}, memory: []string{"4Gi", "2Gi"}, wantErr: "one limit per container"},
		{name: "whole GPUs of different sizes", devices: []*AllocatableDevice{gpu0, small}, memory: []string{"", ""}, wantErr: "one limit per container"},
		{name: "memory below 1 MiB", devices: []*AllocatableDevice{gpu0}, memory: []string{"512Ki"}, wantErr: "no memory to limit"},
		{name: "no devices", wantErr: "no HAMi devices"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := testHAMiClaim(t, "uid-a", 0, "1Mi")
			claim.Status.Allocation.Devices.Results = nil
			devices := AllocatableDevices{}
			for i, dev := range tc.devices {
				devices[dev.CanonicalName()] = dev
				claim.Status.Allocation.Devices.Results = append(claim.Status.Allocation.Devices.Results, result(dev, tc.memory[i]))
			}

			edits, err := cgroupTestManager(t, claim, nil).GetCgroupMemoryLimitEdits(context.Background(), claim, devices)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"NVIDIA_GPU_MEMORY_LIMIT=" + tc.want, "NVIDIA_GPU_MEMORY_REQUEST=0"}, edits.Env)
			for _, env := range edits.Env {
				require.False(t, strings.HasPrefix(env, "CUDA_DEVICE_"), "HAMi-Core variable %q must not be set", env)
			}
		})
	}
}

// The runtime keeps a container's own NVIDIA_GPU_MEMORY_* value ahead of the
// CDI one and the hook applies the first, so such containers must be rejected.
func TestGetCgroupMemoryLimitEditsRejectsEnvOverride(t *testing.T) {
	setEnv := func(name string) func(*corev1.Pod) {
		return func(pod *corev1.Pod) {
			pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: name, Value: "40000"}}
		}
	}
	setPrefix := func(prefix string) func(*corev1.Pod) {
		return func(pod *corev1.Pod) {
			pod.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{
				Prefix:       prefix,
				ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "config"}},
			}}
		}
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*corev1.Pod)
		wantErr string
	}{
		{name: "limit", mutate: setEnv("NVIDIA_GPU_MEMORY_LIMIT"), wantErr: "sets NVIDIA_GPU_MEMORY_LIMIT"},
		{name: "request", mutate: setEnv("NVIDIA_GPU_MEMORY_REQUEST"), wantErr: "sets NVIDIA_GPU_MEMORY_REQUEST"},
		{name: "envFrom with the reserved prefix", mutate: setPrefix("NVIDIA_GPU_MEMORY_"), wantErr: "envFrom prefix NVIDIA_GPU_MEMORY_"},
		{name: "envFrom with a shorter prefix", mutate: setPrefix("NVIDIA_"), wantErr: "envFrom prefix NVIDIA_"},
		{name: "init container", mutate: func(pod *corev1.Pod) {
			pod.Spec.InitContainers = []corev1.Container{{
				Name:      "init",
				Env:       []corev1.EnvVar{{Name: "NVIDIA_GPU_MEMORY_LIMIT", Value: "40000"}},
				Resources: corev1.ResourceRequirements{Claims: []corev1.ResourceClaim{{Name: "gpu"}}},
			}}
		}, wantErr: "container \"init\" sets NVIDIA_GPU_MEMORY_LIMIT"},
		{name: "other variable", mutate: setEnv("CUDA_VISIBLE_DEVICES")},
		{name: "envFrom with another prefix", mutate: setPrefix("APP_")},
		// Prepare cannot see the keys of a ConfigMap or Secret, so an envFrom
		// source without a prefix passes even if it sets the limit.
		{name: "envFrom without prefix is not checked", mutate: setPrefix("")},
		{name: "container without the claim", mutate: func(pod *corev1.Pod) {
			pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
				Name: "sidecar",
				Env:  []corev1.EnvVar{{Name: "NVIDIA_GPU_MEMORY_LIMIT", Value: "40000"}},
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := testHAMiClaim(t, "uid-a", 0, "2Gi")
			devices := AllocatableDevices{"hami-gpu-0": testHAMiGpu()}

			edits, err := cgroupTestManager(t, claim, tc.mutate).GetCgroupMemoryLimitEdits(context.Background(), claim, devices)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"NVIDIA_GPU_MEMORY_LIMIT=2048", "NVIDIA_GPU_MEMORY_REQUEST=0"}, edits.Env)
		})
	}
}

// A rejected container leaves no CDI spec behind.
func TestCgroupMemoryLimitsPrepareRejectsEnvOverride(t *testing.T) {
	claim := testHAMiClaim(t, "uid-a", 30, "2Gi")
	s := newTestPrepareDeviceState(t, claim)
	setCgroupMemoryLimitsForTest(t)
	override := cgroupTestManager(t, claim, func(pod *corev1.Pod) {
		pod.Spec.NodeName = testNodeName
		pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "NVIDIA_GPU_MEMORY_LIMIT", Value: "40000"}}
	})
	s.hamiCoreManager.podLister = override.podLister

	_, err := s.Prepare(context.Background(), claim)
	require.ErrorContains(t, err, "sets NVIDIA_GPU_MEMORY_LIMIT")
	require.NoFileExists(t, claimSpecPath(s, "uid-a"))
}
