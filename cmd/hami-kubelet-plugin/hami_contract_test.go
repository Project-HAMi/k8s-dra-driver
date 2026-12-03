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

// Contract tests for the HAMi-Core prepare path. They drive DeviceState.Prepare
// and Unprepare and assert on the CDI spec written to disk, which is what the
// container runtime consumes. NVML is never touched: the CDI handler's spec
// cache is pre-seeded, so these run in CI without a GPU.
//
// Assertions deliberately avoid the per-claim cache directory layout and the
// exact CUDA_DEVICE_MEMORY_SHARED_CACHE value, which are implementation details of
// HAMiCoreManager rather than part of the container-facing contract.

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/kubernetes/fake"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"github.com/Project-HAMi/k8s-dra-driver/pkg/featuregates"
	"github.com/Project-HAMi/k8s-dra-driver/pkg/version"
)

const (
	testHostHookPath = "/host/hook"
	testNodeName     = "node-0"
	testGPUMemory    = 16 * 1024 * 1024 * 1024
)

func testHAMiGpu() *AllocatableDevice {
	return &AllocatableDevice{
		HAMiGpu: &HAMiGpuInfo{
			GpuInfo: GpuInfo{
				UUID:                  "GPU-test-0",
				memoryBytes:           testGPUMemory,
				cudaComputeCapability: "8.0",
				driverVersion:         "550.54.15",
				cudaDriverVersion:     "12.4",
				pcieRootAttr: &deviceattribute.DeviceAttribute{
					Name:  deviceattribute.StandardDeviceAttributePCIeRoot,
					Value: resourceapi.DeviceAttribute{StringValue: ptr.To("pci0000:00")},
				},
				health: Healthy,
			},
		},
	}
}

// newTestPrepareDeviceState returns a DeviceState with a single HAMi-Core GPU
// and reserving Pods that can run the full Prepare/Unprepare flow against temp
// directories. Seed both the Pod lister and API client for resolution and labeling.
func newTestPrepareDeviceState(t *testing.T, claims ...*resourceapi.ResourceClaim) *DeviceState {
	t.Helper()
	// Prepare reads feature gates here and in the upstream driver, both of
	// which parse a version that is only injected via -ldflags.
	if version.NVVesion() == "" {
		t.Skip("requires the version injected by -ldflags; run `make test`")
	}
	featuregatetesting.SetFeatureGateDuringTest(t, featuregates.FeatureGates(), featuregates.HAMiCoreSupport, true)
	gpu := testHAMiGpu()

	cdi := &CDIHandler{
		cdiRoot:   t.TempDir(),
		specCache: utilcache.NewExpiring(),
	}
	cdi.specCache.Set("commonEdits", &cdiapi.ContainerEdits{
		ContainerEdits: &cdispec.ContainerEdits{Env: []string{"COMMON=1"}},
	}, time.Hour)
	cdi.specCache.Set(gpu.UUID(), []cdispec.Device{{
		ContainerEdits: cdispec.ContainerEdits{
			DeviceNodes: []*cdispec.DeviceNode{{Path: "/dev/nvidia0"}},
		},
	}}, time.Hour)

	client := fake.NewClientset()
	pods := make([]*corev1.Pod, 0, len(claims))
	for _, claim := range claims {
		consumer := claim.Status.ReservedFor[0]
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: claim.Namespace, Name: consumer.Name, UID: consumer.UID},
			Spec: corev1.PodSpec{
				NodeName:       testNodeName,
				ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim.Name)}},
				Containers: []corev1.Container{{Name: "workload", Resources: corev1.ResourceRequirements{
					Claims: []corev1.ResourceClaim{{Name: "gpu"}},
				}}},
			},
		}
		_, err := client.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		require.NoError(t, err)
		pods = append(pods, pod)
	}
	manager := managerWithPods(t, pods...)
	manager.nodeName = testNodeName
	manager.clientset = client
	manager.hostHookPath = testHostHookPath
	manager.containerHookPath = t.TempDir()

	s := newTestDeviceState(t)
	s.cdi = cdi
	s.hamiCoreManager = manager
	s.allocatable = AllocatableDevices{gpu.CanonicalName(): gpu}
	require.NoError(t, s.createCheckpoint(context.Background(), &Checkpoint{V2: &CheckpointV2{NodeBootID: testBootID}}))
	return s
}

// testHAMiClaim returns a claim allocated on hami-gpu-0 with the given capacity.
func testHAMiClaim(t *testing.T, uid string, cores int64, memory string) *resourceapi.ResourceClaim {
	t.Helper()

	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "claim-" + uid, UID: types.UID(uid)},
		Status: resourceapi.ResourceClaimStatus{
			ReservedFor: []resourceapi.ResourceClaimConsumerReference{{
				Resource: "pods",
				Name:     "pod-" + uid,
				UID:      types.UID("pod-" + uid),
			}},
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{{
					Request: "gpu",
					Driver:  DriverName,
					Pool:    testNodeName,
					Device:  "hami-gpu-0",
					ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
						"cores":  *resource.NewQuantity(cores, resource.DecimalSI),
						"memory": resource.MustParse(memory),
					},
				}}},
			},
		},
	}
}

func claimSpecPath(s *DeviceState, claimUID string) string {
	return filepath.Join(s.cdi.cdiRoot, cdiapi.GenerateTransientSpecName(cdiVendor, cdiClaimClass, claimUID)+".yaml")
}

// claimDeviceEdits returns the container edits of the claim's only CDI device.
func claimDeviceEdits(t *testing.T, s *DeviceState, claimUID string) cdispec.ContainerEdits {
	t.Helper()
	spec, err := cdiapi.ReadSpec(claimSpecPath(s, claimUID), 0)
	require.NoError(t, err)
	require.Len(t, spec.Devices, 1)
	require.Equal(t, claimUID+"-hami-gpu-0", spec.Devices[0].Name)
	return spec.Devices[0].ContainerEdits
}

func TestHAMiGpuInfoGetDevice(t *testing.T) {
	gpu := testHAMiGpu()
	gpu.HAMiGpu.minor = 2
	gpu.HAMiGpu.nvmlIndex = 1

	device := gpu.GetDevice()

	require.Equal(t, "hami-gpu-2", device.Name)
	require.Equal(t, HAMiGpuDeviceType, *device.Attributes["type"].StringValue)
	require.Equal(t, int64(2), *device.Attributes["minor"].IntValue)
	require.Equal(t, int64(1), *device.Attributes["index"].IntValue)
	require.Equal(t, "pci0000:00", *device.Attributes[deviceattribute.StandardDeviceAttributePCIeRoot].StringValue)
	require.True(t, *device.AllowMultipleAllocations, "HAMi-Core GPUs must be shareable across claims")

	cores := device.Capacity["cores"]
	require.Equal(t, int64(100), cores.Value.Value())
	require.Equal(t, int64(100), cores.RequestPolicy.Default.Value())
	require.Equal(t, int64(0), cores.RequestPolicy.ValidRange.Min.Value())
	require.Equal(t, int64(100), cores.RequestPolicy.ValidRange.Max.Value())
	require.Equal(t, int64(1), cores.RequestPolicy.ValidRange.Step.Value())

	memory := device.Capacity["memory"]
	require.Equal(t, int64(testGPUMemory), memory.Value.Value())
	require.Equal(t, int64(testGPUMemory), memory.RequestPolicy.Default.Value())
	require.Equal(t, int64(1<<20), memory.RequestPolicy.ValidRange.Min.Value())
	require.Equal(t, int64(testGPUMemory), memory.RequestPolicy.ValidRange.Max.Value())
	require.Equal(t, int64(1<<20), memory.RequestPolicy.ValidRange.Step.Value())
}

func TestHAMiGpuInfoGetDeviceWithoutPCIeRoot(t *testing.T) {
	gpu := testHAMiGpu()
	gpu.HAMiGpu.pcieRootAttr = nil

	device := gpu.GetDevice()

	require.NotContains(t, device.Attributes, deviceattribute.StandardDeviceAttributePCIeRoot)
	require.Equal(t, gpu.UUID(), *device.Attributes["uuid"].StringValue)
	memory := device.Capacity["memory"]
	require.Equal(t, int64(testGPUMemory), memory.Value.Value())
	require.True(t, *device.AllowMultipleAllocations, "HAMi-Core GPUs must remain shareable without PCIe root metadata")
}

func TestWrapHAMiCoreGpu(t *testing.T) {
	gpu := testHAMiGpu().HAMiGpu.GpuInfo
	gpu.minor = 2
	gpu.nvmlIndex = 1

	wrapped := deviceLib{}.wrapHAMiCoreGpu(&AllocatableDevice{Gpu: &gpu})

	require.Nil(t, wrapped.Gpu, "the full-GPU view must not be announced alongside the HAMi-Core device")
	require.Equal(t, HAMiGpuDeviceType, wrapped.Type())
	device := wrapped.GetDevice()
	require.Equal(t, int64(2), *device.Attributes["minor"].IntValue)
	require.Equal(t, int64(1), *device.Attributes["index"].IntValue)
}

func TestHAMiPrepareWritesCDISpec(t *testing.T) {
	ctx := context.Background()
	claim := testHAMiClaim(t, "uid-a", 30, "4Gi")
	s := newTestPrepareDeviceState(t, claim)

	devices, err := s.Prepare(ctx, claim)
	require.NoError(t, err)

	require.Equal(t, []kubeletplugin.Device{{
		Requests:     []string{"gpu"},
		PoolName:     testNodeName,
		DeviceName:   "hami-gpu-0",
		CDIDeviceIDs: []string{cdiVendor + "/" + cdiClaimClass + "=uid-a-hami-gpu-0"},
	}}, devices)

	edits := claimDeviceEdits(t, s, "uid-a")
	require.Equal(t, "/dev/nvidia0", edits.DeviceNodes[0].Path, "the GPU device spec must be kept")
	require.Contains(t, edits.Env, "CUDA_DEVICE_SM_LIMIT_0=30")
	require.Contains(t, edits.Env, "CUDA_DEVICE_MEMORY_LIMIT_0=4096m")
	require.True(t, slices.ContainsFunc(edits.Env, func(e string) bool {
		value, found := strings.CutPrefix(e, "CUDA_DEVICE_MEMORY_SHARED_CACHE=")
		return found && value != ""
	}), "CUDA_DEVICE_MEMORY_SHARED_CACHE must be present and nonempty")

	mounts := map[string]cdispec.Mount{}
	for _, m := range edits.Mounts {
		mounts[m.ContainerPath] = *m
	}
	require.Equal(t, cdispec.Mount{
		ContainerPath: "/usr/local/vgpu/libvgpu.so",
		HostPath:      testHostHookPath + "/vgpu/libvgpu.so",
		Options:       []string{"ro", "nosuid", "nodev", "bind"},
	}, mounts["/usr/local/vgpu/libvgpu.so"])
	require.Equal(t, cdispec.Mount{
		ContainerPath: "/etc/ld.so.preload",
		HostPath:      testHostHookPath + "/vgpu/ld.so.preload",
		Options:       []string{"ro", "nosuid", "nodev", "bind"},
	}, mounts["/etc/ld.so.preload"])
	require.Equal(t, cdispec.Mount{
		ContainerPath: "/tmp/vgpulock",
		HostPath:      "/tmp/vgpulock",
		Options:       []string{"rw", "nosuid", "nodev", "bind"},
	}, mounts["/tmp/vgpulock"])

	cp, err := s.getCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, ClaimCheckpointStatePrepareCompleted, cp.V2.PreparedClaims["uid-a"].CheckpointState)
}

func TestHAMiPrepareSharesDeviceAcrossClaims(t *testing.T) {
	ctx := context.Background()
	claimA := testHAMiClaim(t, "uid-a", 30, "4Gi")
	claimB := testHAMiClaim(t, "uid-b", 50, "2Gi")
	s := newTestPrepareDeviceState(t, claimA, claimB)

	_, err := s.Prepare(ctx, claimA)
	require.NoError(t, err)
	_, err = s.Prepare(ctx, claimB)
	require.NoError(t, err, "a HAMi-Core GPU already prepared for one claim must be preparable for another")

	edits := claimDeviceEdits(t, s, "uid-b")
	require.Contains(t, edits.Env, "CUDA_DEVICE_SM_LIMIT_0=50")
	require.Contains(t, edits.Env, "CUDA_DEVICE_MEMORY_LIMIT_0=2048m")
}

// An opaque config on only one request puts the claim's GPUs in different
// config groups. The container must still get one limit per GPU, in NVML order.
func TestHAMiPrepareNumbersGPUsAcrossConfigGroups(t *testing.T) {
	ctx := context.Background()
	claim := testHAMiClaim(t, "uid-a", 30, "4Gi")
	second := claim.Status.Allocation.Devices.Results[0]
	second.Request = "gpu-b"
	second.Device = "hami-gpu-1"
	second.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{
		"cores":  *resource.NewQuantity(50, resource.DecimalSI),
		"memory": resource.MustParse("2Gi"),
	}
	claim.Status.Allocation.Devices.Results = append(claim.Status.Allocation.Devices.Results, second)
	claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{{
		Source:   resourceapi.AllocationConfigSourceClaim,
		Requests: []string{"gpu-b"},
		DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{
			Driver:     DriverName,
			Parameters: runtime.RawExtension{Raw: []byte(`{"apiVersion":"resource.nvidia.com/v1beta1","kind":"GpuConfig"}`)},
		}},
	}}
	s := newTestPrepareDeviceState(t, claim)
	gpu := testHAMiGpu()
	gpu.HAMiGpu.UUID = "GPU-test-1"
	gpu.HAMiGpu.minor = 1
	gpu.HAMiGpu.nvmlIndex = 1
	s.allocatable[gpu.CanonicalName()] = gpu
	s.cdi.specCache.Set(gpu.UUID(), []cdispec.Device{{
		ContainerEdits: cdispec.ContainerEdits{
			DeviceNodes: []*cdispec.DeviceNode{{Path: "/dev/nvidia1"}},
		},
	}}, time.Hour)

	_, err := s.Prepare(ctx, claim)
	require.NoError(t, err)

	spec, err := cdiapi.ReadSpec(claimSpecPath(s, "uid-a"), 0)
	require.NoError(t, err)
	require.Len(t, spec.Devices, 2)
	// The container gets the env of every device in the claim.
	var limits []string
	for _, d := range spec.Devices {
		for _, e := range d.ContainerEdits.Env {
			if strings.HasPrefix(e, "CUDA_DEVICE_SM_LIMIT_") || strings.HasPrefix(e, "CUDA_DEVICE_MEMORY_LIMIT_") {
				limits = append(limits, e)
			}
		}
	}
	slices.Sort(limits)
	require.Equal(t, []string{
		"CUDA_DEVICE_MEMORY_LIMIT_0=4096m",
		"CUDA_DEVICE_MEMORY_LIMIT_1=2048m",
		"CUDA_DEVICE_SM_LIMIT_0=30",
		"CUDA_DEVICE_SM_LIMIT_1=50",
	}, slices.Compact(limits))
}

// A shareable GPU allocated to two requests of one claim is prepared once: one
// CDI device serving both requests, with both capacities added to the limit.
func TestHAMiPrepareMergesRequestsOnSameDevice(t *testing.T) {
	ctx := context.Background()
	claim := testHAMiClaim(t, "uid-a", 20, "1Gi")
	second := claim.Status.Allocation.Devices.Results[0]
	second.Request = "gpu-b"
	second.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{
		"cores":  *resource.NewQuantity(30, resource.DecimalSI),
		"memory": resource.MustParse("2Gi"),
	}
	claim.Status.Allocation.Devices.Results = append(claim.Status.Allocation.Devices.Results, second)
	s := newTestPrepareDeviceState(t, claim)

	devices, err := s.Prepare(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, []kubeletplugin.Device{{
		Requests:     []string{"gpu", "gpu-b"},
		PoolName:     testNodeName,
		DeviceName:   "hami-gpu-0",
		CDIDeviceIDs: []string{cdiVendor + "/" + cdiClaimClass + "=uid-a-hami-gpu-0"},
	}}, devices)

	edits := claimDeviceEdits(t, s, "uid-a")
	require.Contains(t, edits.Env, "CUDA_DEVICE_SM_LIMIT_0=50")
	require.Contains(t, edits.Env, "CUDA_DEVICE_MEMORY_LIMIT_0=3072m")
}

// A plugin crash between the two checkpoint writes leaves the claim in
// PrepareStarted. The kubelet's retry must complete it.
func TestHAMiPrepareResumesStartedClaim(t *testing.T) {
	ctx := context.Background()
	claim := testHAMiClaim(t, "uid-a", 30, "4Gi")
	s := newTestPrepareDeviceState(t, claim)
	require.NoError(t, s.updateCheckpoint(ctx, func(cp *Checkpoint) {
		cp.V2.PreparedClaims["uid-a"] = PreparedClaim{
			CheckpointState: ClaimCheckpointStatePrepareStarted,
			Status:          claim.Status,
			Name:            claim.Name,
			Namespace:       claim.Namespace,
		}
	}))

	_, err := s.Prepare(ctx, claim)
	require.NoError(t, err)

	cp, err := s.getCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, ClaimCheckpointStatePrepareCompleted, cp.V2.PreparedClaims["uid-a"].CheckpointState)
	require.FileExists(t, claimSpecPath(s, "uid-a"))
}

func TestHAMiUnprepareRemovesClaimState(t *testing.T) {
	for _, tc := range []struct {
		name       string
		skipDevice bool
	}{
		{name: "device still advertised"},
		{name: "device missing after rediscovery", skipDevice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			claim := testHAMiClaim(t, "uid-a", 30, "4Gi")
			s := newTestPrepareDeviceState(t, claim)
			_, err := s.Prepare(ctx, claim)
			require.NoError(t, err)

			if tc.skipDevice {
				clear(s.allocatable)
			}
			uid := string(claim.UID)
			cp, err := s.getCheckpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, ClaimCheckpointStatePrepareCompleted, cp.V2.PreparedClaims[uid].CheckpointState)
			edits := claimDeviceEdits(t, s, uid)
			const cacheEnv = "CUDA_DEVICE_MEMORY_SHARED_CACHE="
			index := slices.IndexFunc(edits.Env, func(env string) bool { return strings.HasPrefix(env, cacheEnv) })
			require.NotEqual(t, -1, index, "prepared CDI spec must contain the cache path")
			cachePath := strings.TrimPrefix(edits.Env[index], cacheEnv)
			require.NotEmpty(t, cachePath)
			cacheDir := filepath.Dir(cachePath)
			require.DirExists(t, cacheDir)

			ref := kubeletplugin.NamespacedObject{
				UID:            claim.UID,
				NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name},
			}
			require.NoError(t, s.Unprepare(ctx, ref))
			require.NoDirExists(t, cacheDir)
			require.NoFileExists(t, claimSpecPath(s, uid))
			cp, err = s.getCheckpoint(ctx)
			require.NoError(t, err)
			require.NotContains(t, cp.V2.PreparedClaims, uid)

			// The kubelet may repeat Unprepare.
			require.NoError(t, s.Unprepare(ctx, ref))
		})
	}
}
