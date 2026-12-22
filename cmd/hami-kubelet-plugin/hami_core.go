/*
Copyright 2025 The HAMi Authors.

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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

const bytesPerMiB = 1 << 20

// For deviceinfo.go
// TODO: Implements a String method for HAMiGpuInfo
type HAMiGpuInfo struct {
	GpuInfo
}

// memory returns the GPU memory in bytes. getGpuInfo guarantees that it is
// known when HAMiCoreSupport is enabled, from NVML or the configured fallback.
func (d *HAMiGpuInfo) memory() uint64 {
	if d.memoryBytes == nil {
		return 0
	}
	return *d.memoryBytes
}

func (d *HAMiGpuInfo) CanonicalName() string {
	// return fmt.Sprintf("hami-gpu-%d-%d", d.minor, d.hamiIndex)
	return fmt.Sprintf("hami-gpu-%d", d.minor)
}

func (d *HAMiGpuInfo) GetDevice() resourceapi.Device {
	allowed := true
	// Keep the default and maximum aligned with the 1Mi request policy step.
	// Round down so allocatable memory never exceeds the physical capacity.
	memoryBytes := int64(d.memory() / bytesPerMiB * bytesPerMiB)
	device := resourceapi.Device{
		Name: d.CanonicalName(),
		Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			"type": {
				StringValue: ptr.To(string(HAMiGpuDeviceType)),
			},
			"uuid": {
				StringValue: &d.UUID,
			},
			"minor": {
				IntValue: ptr.To(int64(d.minor)),
			},
			"productName": {
				StringValue: &d.productName,
			},
			"brand": {
				StringValue: &d.brand,
			},
			"architecture": {
				StringValue: &d.architecture,
			},
			"cudaComputeCapability": {
				VersionValue: ptr.To(semver.MustParse(d.cudaComputeCapability).String()),
			},
			"driverVersion": {
				VersionValue: ptr.To(semver.MustParse(d.driverVersion).String()),
			},
			"cudaDriverVersion": {
				VersionValue: ptr.To(semver.MustParse(d.cudaDriverVersion).String()),
			},
			"pcieBusID": {
				StringValue: &d.pciBusID,
			},
		},
		Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
			"cores": {
				Value: *resource.NewQuantity(int64(100), resource.DecimalSI),
				RequestPolicy: &resourceapi.CapacityRequestPolicy{
					Default: resource.NewQuantity(int64(100), resource.DecimalSI),
					ValidRange: &resourceapi.CapacityRequestPolicyRange{
						Min:  resource.NewQuantity(int64(0), resource.DecimalSI),
						Max:  resource.NewQuantity(int64(100), resource.DecimalSI),
						Step: resource.NewQuantity(int64(1), resource.DecimalSI),
					},
				},
			},
			"memory": {
				Value: *resource.NewQuantity(memoryBytes, resource.BinarySI),
				RequestPolicy: &resourceapi.CapacityRequestPolicy{
					Default: resource.NewQuantity(memoryBytes, resource.BinarySI),
					ValidRange: &resourceapi.CapacityRequestPolicyRange{
						Min:  resource.NewQuantity(bytesPerMiB, resource.BinarySI),
						Max:  resource.NewQuantity(memoryBytes, resource.BinarySI),
						Step: resource.NewQuantity(bytesPerMiB, resource.BinarySI),
					},
				},
			},
		},
		AllowMultipleAllocations: &allowed,
	}
	if d.pcieRootAttr != nil {
		device.Attributes[d.pcieRootAttr.Name] = d.pcieRootAttr.Value
	}
	return device
}

// For nvlib.go
func (l deviceLib) wrapHAMiCoreGpu(parentDev *AllocatableDevice) *AllocatableDevice {
	hamiGpuInfo := &HAMiGpuInfo{GpuInfo: *parentDev.Gpu}
	parentDev.HAMiGpu = hamiGpuInfo
	parentDev.Gpu = nil
	return parentDev
}

// For prepared.go
type PreparedHAMiGpu struct {
	Info   *HAMiGpuInfo        `json:"info"`
	Device *CheckpointedDevice `json:"device"`
}

func (l PreparedDeviceList) HAMiGpus() PreparedDeviceList {
	var devices PreparedDeviceList
	for _, device := range l {
		if device.Type() == HAMiGpuDeviceType {
			devices = append(devices, device)
		}
	}
	return devices
}

func (l PreparedDeviceList) HAMiGpuUUIDs() []string {
	var uuids []string
	for _, device := range l.HAMiGpus() {
		uuids = append(uuids, device.HAMiGpu.Info.UUID)
	}
	slices.Sort(uuids)
	return uuids
}

func (g *PreparedDeviceGroup) HAMIGpuUUIDs() []string {
	return g.Devices.HAMiGpus().UUIDs()
}

// For device_state.go

// mergeHAMiGpuGroups moves the claim's HAMi GPUs into one config group. Each
// group gets its own HAMi-Core edits, which number the GPUs from zero, so GPUs
// split across groups would reuse limit indices. The merged configs differ
// only in sharing settings, and HAMiCoreSupport excludes the features that
// apply them. The group holding the smallest device name is kept, so the
// result does not depend on map order.
func mergeHAMiGpuGroups(configResultsMap map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult, allocatable *PerGPUAllocatableDevices) {
	isHAMiGpu := func(r *resourceapi.DeviceRequestAllocationResult) bool {
		dev := allocatable.GetAllocatableDevice(r.Device)
		return dev != nil && dev.Type() == HAMiGpuDeviceType
	}
	firstDevice := func(results []*resourceapi.DeviceRequestAllocationResult) string {
		return slices.MinFunc(results, func(a, b *resourceapi.DeviceRequestAllocationResult) int {
			return cmp.Compare(a.Device, b.Device)
		}).Device
	}

	var groups []runtime.Object
	for c, results := range configResultsMap {
		if slices.ContainsFunc(results, isHAMiGpu) {
			groups = append(groups, c)
		}
	}
	if len(groups) < 2 {
		return
	}
	slices.SortFunc(groups, func(a, b runtime.Object) int {
		return cmp.Compare(firstDevice(configResultsMap[a]), firstDevice(configResultsMap[b]))
	})
	target := groups[0]
	for _, c := range groups[1:] {
		configResultsMap[target] = append(configResultsMap[target], configResultsMap[c]...)
		delete(configResultsMap, c)
	}
}

// hookPath is the hook tree as addressed inside containers: inside this
// plugin's own container, where the tree is mounted and written to, and inside
// the workload containers, where the CDI mounts land. The baked-in
// ld.so.preload refers to it as well, so it is not configurable.
const hookPath = "/usr/local"

// hostHookPathEnvVar overrides the host-side location of the hook tree for
// hosts whose /usr/local is not writable. The volume backing it must still be
// mounted at hookPath in this plugin's container.
const hostHookPathEnvVar = "HAMI_HOST_HOOK_PATH"

// Upstream vGPUmonitor uses this legacy label to select Pods for container metrics.
const hamiMonitorNodeLabel = "hami.io/vgpu-node"

// Persist claim ownership before CUDA creates its cache. The monitor only
// scans *.cache files, so this marker must not use that suffix.
const hamiCoreClaimMarkerPrefix = ".claim-"

// For sharing.go
type HAMiCoreManager struct {
	// hostHookPath addresses the same tree as hookPath, but as seen from the
	// host: CDI mount sources are resolved in the host mount namespace.
	hostHookPath string
	// containerHookPath is fixed to hookPath in production. Tests use a
	// temporary tree to exercise cache operations without writing to /usr/local.
	containerHookPath string
	nvdevlib          *deviceLib
	nodeName          string
	clientset         kubernetes.Interface

	podInformerFactory informers.SharedInformerFactory
	podLister          corelisters.PodLister
	podListerSynced    cache.InformerSynced
	stopCh             chan struct{}
	stopOnce           sync.Once
}

func NewHAMiCoreManager(deviceLib *deviceLib, hostHookPath string, clientset kubernetes.Interface, nodeName string) *HAMiCoreManager {
	m := &HAMiCoreManager{
		nvdevlib:          deviceLib,
		hostHookPath:      filepath.Clean(hostHookPath),
		containerHookPath: hookPath,
		nodeName:          nodeName,
		clientset:         clientset,
		stopCh:            make(chan struct{}),
	}
	if clientset != nil {
		m.podInformerFactory = informers.NewSharedInformerFactoryWithOptions(
			clientset,
			30*time.Minute,
			informers.WithTweakListOptions(func(lo *metav1.ListOptions) {
				lo.FieldSelector = "spec.nodeName=" + nodeName
			}),
		)
		podInformer := m.podInformerFactory.Core().V1().Pods()
		m.podLister = podInformer.Lister()
		m.podListerSynced = podInformer.Informer().HasSynced
		m.podInformerFactory.Start(m.stopCh)
	}
	return m
}

// WaitForPodCacheSync blocks until the local Pod cache has synced for the first time.
func (m *HAMiCoreManager) WaitForPodCacheSync(ctx context.Context) bool {
	if m.podListerSynced == nil {
		return true
	}
	return cache.WaitForCacheSync(ctx.Done(), m.podListerSynced)
}

// waitForPodCacheSyncAtStartup bounds the best-effort wait without stopping the
// informer on timeout. Process cancellation instead stops it and aborts startup.
func (m *HAMiCoreManager) waitForPodCacheSyncAtStartup(ctx context.Context) error {
	const timeout = 30 * time.Second
	syncCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	synced := m.WaitForPodCacheSync(syncCtx)
	if err := ctx.Err(); err != nil {
		m.Stop()
		return err
	}
	if !synced {
		klog.Warningf("HAMiCoreManager Pod cache did not sync within %s; continuing with live API lookups while the informer retries", timeout)
	}
	return nil
}

// Stop signals the informer to stop and waits for its workers and handlers.
// All callers, including concurrent/repeated calls, wait for the same shutdown.
func (m *HAMiCoreManager) Stop() {
	m.stopOnce.Do(func() {
		if m.stopCh != nil {
			close(m.stopCh)
		}
		if m.podInformerFactory != nil {
			m.podInformerFactory.Shutdown()
		}
	})
}

func (m *HAMiCoreManager) getConsumableCapacityMap(claim *resourceapi.ResourceClaim) map[string]map[resourceapi.QualifiedName]resource.Quantity {
	resMap := map[string]map[resourceapi.QualifiedName]resource.Quantity{}
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != DriverName {
			continue
		}
		devName := result.Device
		if _, exists := resMap[devName]; !exists {
			resMap[devName] = map[resourceapi.QualifiedName]resource.Quantity{}
		}
		// A shareable device holds one result per request; the limit is the sum.
		for name, quantity := range result.ConsumedCapacity {
			if consumed, ok := resMap[devName][name]; ok {
				consumed.Add(quantity)
				resMap[devName][name] = consumed
			} else {
				resMap[devName][name] = quantity.DeepCopy()
			}
		}
	}
	return resMap
}

func podClaimAliasForResourceClaim(pod *corev1.Pod, resourceClaimName string) (string, error) {
	for _, podClaim := range pod.Spec.ResourceClaims {
		if podClaim.ResourceClaimName != nil && *podClaim.ResourceClaimName == resourceClaimName {
			return podClaim.Name, nil
		}

		if podClaim.ResourceClaimTemplateName == nil {
			continue
		}
		for _, claimStatus := range pod.Status.ResourceClaimStatuses {
			if claimStatus.Name == podClaim.Name && claimStatus.ResourceClaimName != nil && *claimStatus.ResourceClaimName == resourceClaimName {
				return podClaim.Name, nil
			}
		}
	}

	return "", fmt.Errorf("pod %s/%s does not reference ResourceClaim %s", pod.Namespace, pod.Name, resourceClaimName)
}

func containerNameForPodClaimAlias(containers []corev1.Container, claimAlias string) string {
	for _, container := range containers {
		for _, claim := range container.Resources.Claims {
			if claim.Name == claimAlias {
				return container.Name
			}
		}
	}
	return ""
}

// containerRequestsResource reports whether the container asks for a positive
// amount of the resource, in its requests or in its limits.
func containerRequestsResource(container corev1.Container, resourceName string) bool {
	if resourceName == "" {
		return false
	}
	name := corev1.ResourceName(resourceName)
	quantity, ok := container.Resources.Requests[name]
	if !ok {
		quantity = container.Resources.Limits[name]
	}
	return quantity.Sign() > 0
}

// containerForExtendedResourceClaim resolves only the requests allocated by
// this driver. A generated claim can also contain requests for other drivers.
func containerForExtendedResourceClaim(pod *corev1.Pod, claim *resourceapi.ResourceClaim) (string, error) {
	if claim.Status.Allocation == nil {
		return "", fmt.Errorf("extended ResourceClaim %s/%s has no allocation", claim.Namespace, claim.Name)
	}

	mappedRequests := make(map[string]bool)
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != DriverName {
			continue
		}
		if result.Request == "" {
			return "", fmt.Errorf("extended ResourceClaim %s/%s has an unnamed allocation request for %s", claim.Namespace, claim.Name, DriverName)
		}
		mappedRequests[result.Request] = false
	}
	if len(mappedRequests) == 0 {
		return "", fmt.Errorf("extended ResourceClaim %s/%s has no allocation results for %s", claim.Namespace, claim.Name, DriverName)
	}

	var containerName string
	for _, mapping := range pod.Status.ExtendedResourceClaimStatus.RequestMappings {
		if _, relevant := mappedRequests[mapping.RequestName]; !relevant {
			continue
		}
		requestsResource := func(container corev1.Container) bool {
			return mapping.ContainerName != "" && container.Name == mapping.ContainerName &&
				containerRequestsResource(container, mapping.ResourceName)
		}
		if !slices.ContainsFunc(pod.Spec.Containers, requestsResource) && !slices.ContainsFunc(pod.Spec.InitContainers, requestsResource) {
			return "", fmt.Errorf("container %q in pod %s/%s does not request resource %q mapped by extended ResourceClaim %s", mapping.ContainerName, pod.Namespace, pod.Name, mapping.ResourceName, claim.Name)
		}
		if containerName != "" && containerName != mapping.ContainerName {
			return "", fmt.Errorf("extended ResourceClaim %s/%s maps %s requests to multiple containers: %q and %q", claim.Namespace, claim.Name, DriverName, containerName, mapping.ContainerName)
		}
		containerName = mapping.ContainerName
		mappedRequests[mapping.RequestName] = true
	}
	for request, mapped := range mappedRequests {
		if !mapped {
			return "", fmt.Errorf("extended ResourceClaim %s/%s has no container mapping for %s request %q in pod %s", claim.Namespace, claim.Name, DriverName, request, pod.Name)
		}
	}
	return containerName, nil
}

// resolveClaimToPod searches the local Pod informer cache, falling back to a
// live lookup on a cache miss. Validate the reserving Pod's UID and node before
// mapping the claim to its regular or init container.
func (m *HAMiCoreManager) resolveClaimToPod(ctx context.Context, claim *resourceapi.ResourceClaim) (*corev1.Pod, string, error) {
	if m.podLister == nil {
		return nil, "", fmt.Errorf("pod lister not initialized")
	}
	if len(claim.Status.ReservedFor) == 0 {
		return nil, "", fmt.Errorf("claim %s has no ReservedFor entries", claim.UID)
	}

	// Find the Pod that reserved this claim.
	consumer := claim.Status.ReservedFor[0]
	if consumer.Resource != "pods" {
		return nil, "", fmt.Errorf("claim %s reservedFor[0] is not a Pod", claim.UID)
	}

	pod, err := m.podLister.Pods(claim.Namespace).Get(consumer.Name)
	if apierrors.IsNotFound(err) && m.clientset != nil {
		pod, err = m.clientset.CoreV1().Pods(claim.Namespace).Get(ctx, consumer.Name, metav1.GetOptions{})
		if err != nil {
			return nil, "", fmt.Errorf("get pod %s/%s after local cache miss: %w", claim.Namespace, consumer.Name, err)
		}
	}
	if err != nil {
		return nil, "", fmt.Errorf("pod %s/%s not found in local cache: %w", claim.Namespace, consumer.Name, err)
	}
	if pod.UID != consumer.UID {
		return nil, "", fmt.Errorf("pod %s/%s UID %s does not match claim consumer UID %s", claim.Namespace, consumer.Name, pod.UID, consumer.UID)
	}
	if m.nodeName == "" || pod.Spec.NodeName != m.nodeName {
		return nil, "", fmt.Errorf("pod %s/%s is assigned to node %q, not %q", claim.Namespace, consumer.Name, pod.Spec.NodeName, m.nodeName)
	}

	if status := pod.Status.ExtendedResourceClaimStatus; status != nil && status.ResourceClaimName == claim.Name {
		containerName, err := containerForExtendedResourceClaim(pod, claim)
		if err != nil {
			return nil, "", err
		}
		return pod, containerName, nil
	}

	claimAlias, err := podClaimAliasForResourceClaim(pod, claim.Name)
	if err != nil {
		return nil, "", err
	}

	// Explicit and template claims use a Pod-local alias in either a regular
	// container or an init container.
	containerName := containerNameForPodClaimAlias(pod.Spec.Containers, claimAlias)
	if containerName == "" {
		containerName = containerNameForPodClaimAlias(pod.Spec.InitContainers, claimAlias)
	}
	if containerName == "" {
		return nil, "", fmt.Errorf("no container in pod %s/%s references PodResourceClaim %s for ResourceClaim %s", claim.Namespace, pod.Name, claimAlias, claim.Name)
	}

	return pod, containerName, nil
}

// Each HAMi claim writes the same container cache directory and CUDA limit
// variables. Check both explicit and generated claims regardless of Prepare order.
func (m *HAMiCoreManager) checkHAMiCoreClaimCount(ctx context.Context, pod *corev1.Pod, containerName, claimName string) error {
	var container *corev1.Container
	for _, containers := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		if i := slices.IndexFunc(containers, func(c corev1.Container) bool { return c.Name == containerName }); i >= 0 {
			container = &containers[i]
			break
		}
	}
	if container == nil {
		return fmt.Errorf("container %q not found", containerName)
	}

	// Resolve only this container's aliases. Multiple aliases can name one claim.
	refs := make(map[string]string)
	for _, alias := range pod.Spec.ResourceClaims {
		if !slices.ContainsFunc(container.Resources.Claims, func(c corev1.ResourceClaim) bool { return c.Name == alias.Name }) {
			continue
		}
		name, _, err := resourceclaim.Name(pod, &alias)
		if err != nil {
			return err
		}
		if name == nil {
			continue
		}
		via := fmt.Sprintf("PodResourceClaim %q", alias.Name)
		if alias.ResourceClaimTemplateName != nil {
			via += fmt.Sprintf(" from ResourceClaimTemplate %q", *alias.ResourceClaimTemplateName)
		}
		refs[*name] = via
	}
	if status := pod.Status.ExtendedResourceClaimStatus; status != nil {
		var resources []string
		for _, mapping := range status.RequestMappings {
			if mapping.ContainerName == containerName && containerRequestsResource(*container, mapping.ResourceName) &&
				!slices.Contains(resources, mapping.ResourceName) {
				resources = append(resources, mapping.ResourceName)
			}
		}
		if len(resources) > 0 {
			refs[status.ResourceClaimName] = "DRA extended resource " + strings.Join(resources, ", ")
		}
	}

	var used []string
	for _, name := range slices.Sorted(maps.Keys(refs)) {
		if name != claimName {
			other, err := m.clientset.ResourceV1().ResourceClaims(pod.Namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("get ResourceClaim %s/%s: %w", pod.Namespace, name, err)
			}
			if other.Status.Allocation == nil {
				return fmt.Errorf("ResourceClaim %s/%s is not allocated", pod.Namespace, name)
			}
			if !slices.ContainsFunc(other.Status.Allocation.Devices.Results, func(r resourceapi.DeviceRequestAllocationResult) bool {
				return r.Driver == DriverName
			}) {
				continue
			}
			// A generated claim may supply this container's NIC but another container's GPU.
			if status := pod.Status.ExtendedResourceClaimStatus; status != nil && status.ResourceClaimName == name {
				owner, err := containerForExtendedResourceClaim(pod, other)
				if err != nil {
					return err
				}
				if owner != containerName {
					continue
				}
			}
		}
		used = append(used, fmt.Sprintf("%s (%s)", name, refs[name]))
	}
	if len(used) > 1 {
		err := fmt.Errorf("container %q in pod %s/%s uses %d HAMi-Core ResourceClaims (%s); request all GPUs in one ResourceClaim",
			containerName, pod.Namespace, pod.Name, len(used), strings.Join(used, ", "))
		klog.Warning(err)
		return err
	}
	return nil
}

// validateAndLabelPod checks claims and labels against the same live Pod
// on each retry. The patch guards against replacement and concurrent updates.
func (m *HAMiCoreManager) validateAndLabelPod(ctx context.Context, pod *corev1.Pod, containerName, claimName string) error {
	if m.clientset == nil || m.nodeName == "" {
		return fmt.Errorf("pod client and node name are required for vGPUmonitor labeling")
	}
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live, err := m.clientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if live.UID != pod.UID {
			return fmt.Errorf("pod UID changed from %s to %s", pod.UID, live.UID)
		}
		if live.Spec.NodeName != m.nodeName {
			return fmt.Errorf("pod is assigned to node %q, not %q", live.Spec.NodeName, m.nodeName)
		}
		if err := m.checkHAMiCoreClaimCount(ctx, live, containerName, claimName); err != nil {
			return err
		}
		if current := live.Labels[hamiMonitorNodeLabel]; current != "" {
			if current != m.nodeName {
				return fmt.Errorf("conflicting %s label %q, expected %q", hamiMonitorNodeLabel, current, m.nodeName)
			}
			return nil
		}
		patch, err := json.Marshal(map[string]interface{}{
			"metadata": map[string]interface{}{
				"uid": live.UID, "resourceVersion": live.ResourceVersion,
				"labels": map[string]string{hamiMonitorNodeLabel: m.nodeName},
			},
		})
		if err != nil {
			return err
		}
		_, err = m.clientset.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("validate and label Pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return nil
}

func (m *HAMiCoreManager) GetCDIContainerEdits(ctx context.Context, claim *resourceapi.ResourceClaim, devs AllocatableDevices) (*cdiapi.ContainerEdits, error) {
	pod, containerName, err := m.resolveClaimToPod(ctx, claim)
	if err != nil {
		return nil, fmt.Errorf("resolve claim %s to pod/container: %w", claim.UID, err)
	}
	if err := m.validateAndLabelPod(ctx, pod, containerName, claim.Name); err != nil {
		return nil, err
	}

	podUID := string(pod.UID)
	cacheFileHostDirectory := filepath.Join(m.hostHookPath, "vgpu", "containers", podUID+"_"+containerName)
	cacheFileDirectory := filepath.Join(m.containerHookPath, "vgpu", "containers", podUID+"_"+containerName)
	cacheFilePath := filepath.Join(cacheFileDirectory, string(claim.UID)+".cache")

	// Clean up and recreate the directory for this pod+container.
	if err := os.RemoveAll(cacheFileDirectory); err != nil {
		return nil, fmt.Errorf("remove cache directory %s: %w", cacheFileDirectory, err)
	}
	if err := os.MkdirAll(cacheFileDirectory, 0777); err != nil {
		return nil, fmt.Errorf("create cache directory %s: %w", cacheFileDirectory, err)
	}
	if err := os.Chmod(cacheFileDirectory, 0777); err != nil {
		return nil, fmt.Errorf("chmod cache directory %s: %w", cacheFileDirectory, err)
	}
	marker := filepath.Join(cacheFileDirectory, hamiCoreClaimMarkerPrefix+string(claim.UID))
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		return nil, fmt.Errorf("record claim ownership in %s: %w", marker, err)
	}

	hamiEnvs := []string{}
	// TOOD: Get SM Limit from Claim's Annotation
	hamiEnvs = append(hamiEnvs, fmt.Sprintf("CUDA_DEVICE_MEMORY_SHARED_CACHE=%s", cacheFilePath))

	devCapMap := m.getConsumableCapacityMap(claim)
	// HAMi-Core's default mapping uses the container-visible NVML order.
	// Preserve discovery order, then number only the allocated GPUs: neither
	// map iteration nor device minor numbers define that order.
	deviceNames := slices.SortedFunc(maps.Keys(devs), func(a, b string) int {
		return cmp.Compare(devs[a].HAMiGpu.nvmlIndex, devs[b].HAMiGpu.nvmlIndex)
	})
	for idx, name := range deviceNames {
		dev := devs[name]
		klog.V(4).Infof("HAMiCoreManager GetCDIContainerEdits for dev: %s", name)
		capNameSMLimit := resourceapi.QualifiedName("cores")
		capNameMemoryLimit := resourceapi.QualifiedName("memory")
		SMLimitEnv := fmt.Sprintf("CUDA_DEVICE_SM_LIMIT_%d=%s", idx, "60")
		memoryLimit := strconv.FormatUint(dev.HAMiGpu.memory()/bytesPerMiB, 10) + "m"
		MemoryLimitEnv := fmt.Sprintf("CUDA_DEVICE_MEMORY_LIMIT_%d=%s", idx, memoryLimit)
		// TODO: Loop in a map getting from HAMiCoreManager
		if _, ok := devCapMap[name]; ok {
			if _, ok := devCapMap[name][capNameSMLimit]; ok {
				q := devCapMap[name][capNameSMLimit]
				val, succ := q.AsInt64()
				if succ {
					SMLimitEnv = fmt.Sprintf("CUDA_DEVICE_SM_LIMIT_%d=%s", idx, strconv.FormatInt(val, 10))
				}
			}
			if _, ok := devCapMap[name][capNameMemoryLimit]; ok {
				q := devCapMap[name][capNameMemoryLimit]
				val, succ := q.AsInt64()
				if succ {
					MemoryLimitEnv = fmt.Sprintf("CUDA_DEVICE_MEMORY_LIMIT_%d=%s", idx, strconv.FormatInt(val/bytesPerMiB, 10)+"m")
				}
			}
		}
		hamiEnvs = append(hamiEnvs, SMLimitEnv, MemoryLimitEnv)
	}

	return &cdiapi.ContainerEdits{
		ContainerEdits: &cdispec.ContainerEdits{
			Env: hamiEnvs,
			Mounts: []*cdispec.Mount{
				{
					ContainerPath: cacheFileDirectory,
					HostPath:      cacheFileHostDirectory,
					Options:       []string{"rw", "nosuid", "nodev", "bind"},
				},
				{
					ContainerPath: filepath.Join(hookPath, "vgpu", "libvgpu.so"),
					HostPath:      filepath.Join(m.hostHookPath, "vgpu", "libvgpu.so"),
					Options:       []string{"ro", "nosuid", "nodev", "bind"},
				},
				// TODO: Check CUDA_DISABLE_CONTROL env before mount ld.so.preload
				{
					ContainerPath: "/etc/ld.so.preload",
					HostPath:      filepath.Join(m.hostHookPath, "vgpu", "ld.so.preload"),
					Options:       []string{"ro", "nosuid", "nodev", "bind"},
				},
				{
					ContainerPath: "/tmp/vgpulock",
					HostPath:      "/tmp/vgpulock",
					Options:       []string{"rw", "nosuid", "nodev", "bind"},
				},
			},
		},
	}, nil
}

// Unprepare removes cache state at claim release or abandoned preparation, not
// at startup or during layout migration: legacy mounts may still be in use.
func (m *HAMiCoreManager) Unprepare(claimUID string, pl PreparedDeviceList) error {
	if !filepath.IsLocal(claimUID) || filepath.Base(claimUID) != claimUID || claimUID == "." {
		return fmt.Errorf("invalid claim UID %q for cache cleanup", claimUID)
	}

	// Completed pre-upgrade claims retain their original CDI cache mounts.
	// Remove only this claim's legacy path, even if containers/ does not exist.
	legacyDirectory := filepath.Join(m.containerHookPath, "vgpu", "claims", claimUID)
	if err := os.RemoveAll(legacyDirectory); err != nil {
		return fmt.Errorf("remove legacy claim cache directory %s: %w", legacyDirectory, err)
	}

	containersPath := filepath.Join(m.containerHookPath, "vgpu", "containers")
	entries, err := os.ReadDir(containersPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to list containers path %s: %w", containersPath, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		directory := filepath.Join(containersPath, entry.Name())
		owned := false
		// Keep accepting cache-file ownership for preparations made before the
		// marker was introduced. Never infer ownership from an empty directory.
		for _, name := range []string{hamiCoreClaimMarkerPrefix + claimUID, claimUID + ".cache"} {
			path := filepath.Join(directory, name)
			info, err := os.Lstat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("inspect claim ownership %s: %w", path, err)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("claim ownership path %s is not a regular file", path)
			}
			owned = true
			break
		}
		if !owned {
			continue
		}
		if err := os.RemoveAll(directory); err != nil {
			return fmt.Errorf("failed to remove container cache directory %s: %w", directory, err)
		}
		klog.V(4).Infof("Unprepare: removed HAMi-Core cache directory %s for claim %s", directory, claimUID)
	}
	return nil
}

// For types.go
const HAMiGpuDeviceType = "hami-gpu"
