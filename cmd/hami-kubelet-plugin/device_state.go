/*
 * Copyright (c) 2022-2025, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	checkpointapi "github.com/Project-HAMi/dra-lib/api/checkpoint/v1"
	"github.com/sirupsen/logrus"

	configapi "github.com/NVIDIA/k8s-dra-driver-gpu/api/nvidia.com/resource/v1beta1"
	// "github.com/NVIDIA/k8s-dra-driver-gpu/pkg/featuregates"
	"github.com/NVIDIA/k8s-dra-driver-gpu/pkg/flock"
	"github.com/Project-HAMi/k8s-dra-driver/pkg/bootid"
	"github.com/Project-HAMi/k8s-dra-driver/pkg/featuregates"
)

type OpaqueDeviceConfig struct {
	Requests []string
	Config   runtime.Object
}

type DeviceConfigState struct {
	MpsControlDaemonID string `json:"mpsControlDaemonID"`
	containerEdits     *cdiapi.ContainerEdits
}

type DeviceState struct {
	sync.Mutex
	cdi                      *CDIHandler
	hamiCoreManager          *HAMiCoreManager
	tsManager                *TimeSlicingManager
	mpsManager               *MpsManager
	vfioPciManager           *VfioPciManager
	checkpointCleanupManager *CheckpointCleanupManager
	allocatable              AllocatableDevices
	config                   *Config

	// Same set of allocatable devices as stored in `allocatable` (above), but
	// grouped by physical GPU. This is useful for grouped announcement (e.g.,
	// when announcing one ResourceSlice per physical GPU).
	perGPUAllocatable PerGPUMinorAllocatableDevices

	nvdevlib       *deviceLib
	checkpointPath string
	checkpoints    checkpointStore

	// Checkpoint read/write lock, file-based for multi-process synchronization.
	cplock *flock.Flock
}

func NewDeviceState(ctx context.Context, config *Config) (*DeviceState, error) {
	containerDriverRoot := root(config.flags.containerDriverRoot)
	devRoot := containerDriverRoot.getDevRoot()
	klog.Infof("Using devRoot=%v", devRoot)

	nvdevlib, err := newDeviceLib(containerDriverRoot, config.deviceMemoryBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to create device library: %w", err)
	}

	allocatable, perGPUAllocatable, err := nvdevlib.enumerateAllPossibleDevices()
	if err != nil {
		return nil, fmt.Errorf("error enumerating all possible devices: %w", err)
	}

	hostDriverRoot := config.flags.hostDriverRoot

	// Let nvcdi logs see the light of day (emit to standard streams) when we've
	// been configured with verbosity level 7 or higher.
	cdilogger := logrus.New()
	if config.flags.klogVerbosity < 7 {
		klog.Infof("Muting CDI logger (verbosity is smaller 7: %d)", config.flags.klogVerbosity)
		cdilogger.SetOutput(io.Discard)
	}

	cdi, err := NewCDIHandler(
		WithNvml(nvdevlib.nvmllib),
		WithDeviceLib(nvdevlib),
		WithDriverRoot(string(containerDriverRoot)),
		WithDevRoot(devRoot),
		WithTargetDriverRoot(hostDriverRoot),
		WithNVIDIACDIHookPath(config.flags.nvidiaCDIHookPath),
		WithCDIRoot(config.flags.cdiRoot),
		WithLogger(cdilogger),
	)
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI handler: %w", err)
	}

	var fullGPUuuids []string
	for _, dev := range allocatable {
		if dev.Gpu != nil {
			fullGPUuuids = append(fullGPUuuids, dev.Gpu.UUID)
		} else if dev.HAMiGpu != nil {
			fullGPUuuids = append(fullGPUuuids, dev.HAMiGpu.UUID)
		}
	}
	klog.V(2).Infof("Warming up CDI device spec cache for GPUs %v", fullGPUuuids)
	cdi.WarmupDevSpecCache(fullGPUuuids)

	var hamiCoreManager *HAMiCoreManager
	if featuregates.Enabled(featuregates.HAMiCoreSupport) {
		hamiCoreManager = NewHAMiCoreManager(nvdevlib, config.flags.hostHookPath, config.clientsets.Core, config.flags.nodeName)
		if err := hamiCoreManager.waitForPodCacheSyncAtStartup(ctx); err != nil {
			return nil, fmt.Errorf("wait for HAMi-Core Pod cache sync: %w", err)
		}
	}

	var tsManager *TimeSlicingManager
	if featuregates.Enabled(featuregates.TimeSlicingSettings) {
		tsManager = NewTimeSlicingManager(nvdevlib)
	}

	var mpsManager *MpsManager
	if featuregates.Enabled(featuregates.MPSSupport) {
		mpsManager = NewMpsManager(config, nvdevlib, hostDriverRoot, MpsControlDaemonTemplatePath)
	}

	// Validate passthrough support if feature gate is enabled.
	var vfioPciManager *VfioPciManager
	if featuregates.Enabled(featuregates.PassthroughSupport) {
		vfioPciManager = NewVfioPciManager(string(containerDriverRoot), string(hostDriverRoot), nvdevlib, true /* nvidiaEnabled */)
		if err := vfioPciManager.ValidatePassthroughSupport(); err != nil {
			klog.Fatalf("Failed to validate passthrough support: %v", err)
		}
	}

	checkpoints, err := newCheckpointStore(config.DriverPluginPath())
	if err != nil {
		return nil, err
	}
	cpLockPath := filepath.Join(config.DriverPluginPath(), "cp.lock")

	state := &DeviceState{
		cdi:               cdi,
		hamiCoreManager:   hamiCoreManager,
		tsManager:         tsManager,
		mpsManager:        mpsManager,
		vfioPciManager:    vfioPciManager,
		allocatable:       allocatable,
		perGPUAllocatable: perGPUAllocatable,
		config:            config,
		nvdevlib:          nvdevlib,
		checkpointPath:    filepath.Join(config.DriverPluginPath(), DriverPluginCheckpointFileBasename),
		checkpoints:       checkpoints,
		cplock:            flock.NewFlock(cpLockPath),
	}
	state.checkpointCleanupManager = NewCheckpointCleanupManager(state, config.clientsets.Resource)

	currentBootID, err := bootid.GetCurrentBootID()
	if err != nil {
		return nil, fmt.Errorf("read node boot id: %w", err)
	}

	if err := state.initCheckpoint(ctx, currentBootID); err != nil {
		return nil, err
	}

	return state, nil
}

// initCheckpoint keeps the existing checkpoint only if it was written during
// the current boot. CDI specs and device configuration do not survive a node
// reboot, so claims prepared before a reboot must be prepared again.
func (s *DeviceState) initCheckpoint(ctx context.Context, currentBootID string) error {
	_, err := os.Stat(s.checkpointPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("unable to stat checkpoint: %w", err)
	}

	if err == nil {
		cp, err := s.getCheckpoint(ctx)
		if err != nil {
			return fmt.Errorf("unable to get checkpoint: %w", err)
		}
		switch storedBootID := cp.NodeBootID; storedBootID {
		case currentBootID:
			return nil
		case "":
			klog.V(4).Info("The existing checkpoint file does not contain a boot ID, injecting current boot ID")
			if err := s.updateCheckpoint(ctx, func(cp *CheckpointState) {
				cp.NodeBootID = currentBootID
			}); err != nil {
				return fmt.Errorf("unable to update checkpoint: %w", err)
			}
			return nil
		default:
			klog.Infof("Invalidating checkpoint: checkpoint nodeBootID %q != current %q", storedBootID, currentBootID)
		}
	}

	if err := s.createCheckpoint(ctx, &CheckpointState{NodeBootID: currentBootID}); err != nil {
		return fmt.Errorf("unable to create fresh checkpoint: %w", err)
	}
	return nil
}

// PrepareResult is the outcome of preparing one claim.
type PrepareResult struct {
	Devices []kubeletplugin.Device
	Err     error
}

func (s *DeviceState) Prepare(ctx context.Context, claim *resourceapi.ResourceClaim) ([]kubeletplugin.Device, error) {
	r := s.PrepareClaims(ctx, []*resourceapi.ResourceClaim{claim})[string(claim.UID)]
	return r.Devices, r.Err
}

// PrepareClaims prepares the claims of one kubelet call. The checkpoint is
// written once to mark all claims to prepare as PrepareStarted and once to mark
// the prepared ones PrepareCompleted, independent of the number of claims.
func (s *DeviceState) PrepareClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) map[string]PrepareResult {
	tplock0 := time.Now()
	s.Lock()
	defer s.Unlock()
	klog.V(6).Infof("t_prep_state_lock_acq %.3f s", time.Since(tplock0).Seconds())

	results := make(map[string]PrepareResult, len(claims))
	fail := func(claims []*resourceapi.ResourceClaim, err error) {
		for _, claim := range claims {
			results[string(claim.UID)] = PrepareResult{Err: err}
		}
	}

	tgcp0 := time.Now()
	cp, err := s.getCheckpoint(ctx)
	if err != nil {
		fail(claims, fmt.Errorf("unable to get checkpoint: %v", err))
		return results
	}
	klog.V(7).Infof("t_prep_get_checkpoint %.3f s", time.Since(tgcp0).Seconds())

	var toPrepare []*resourceapi.ResourceClaim
	// Non-admin devices requested by claims accepted earlier in this call,
	// which are not PrepareCompleted in the checkpoint yet.
	pending := make(map[string]string)
	for _, claim := range claims {
		claimUID := string(claim.UID)
		// Check for existing 'completed' claim preparation before updating the
		// checkpoint with 'PrepareStarted'. Otherwise, we effectively mark a
		// perfectly prepared claim as only partially prepared, which may have
		// negative side effects during Unprepare().
		preparedClaim, exists := cp.PreparedClaims[claimUID]
		if exists && preparedClaim.CheckpointState == ClaimCheckpointStatePrepareCompleted {
			// Make this a noop. Associated device(s) has/ave been prepared by us.
			// Prepare() must be idempotent, as it may be invoked more than once per
			// claim (and actual device preparation must happen at most once).
			klog.V(4).Infof("Skip prepare: claim already in PrepareCompleted state: %s", ResourceClaimToString(claim))
			results[claimUID] = PrepareResult{Devices: preparedClaim.PreparedDevices.GetDevices()}
			continue
		}

		if !featuregates.Enabled(featuregates.HAMiCoreSupport) {
			// In certain scenarios, the same device can be prepared/allocated more than once for different claims
			// due to races between data processing in different goroutines in the scheduler, or when pods are
			// force-deleted while the kubelet still considers the devices allocated.
			// To prevent this, we check whether any device requested in the incoming claim has already been prepared
			// and fail the request if so (unless the prior preparation was performed with admin access).
			// More details: https://github.com/kubernetes/kubernetes/pull/136269
			if err := s.validateNoOverlappingPreparedDevices(cp, claim); err != nil {
				results[claimUID] = PrepareResult{Err: fmt.Errorf("unable to prepare claim %v: %w", claimUID, err)}
				continue
			}
			requested := s.requestedNonAdminDevices(claim)
			if err := overlapWithinCall(requested, pending); err != nil {
				results[claimUID] = PrepareResult{Err: fmt.Errorf("unable to prepare claim %v: %w", claimUID, err)}
				continue
			}

			// Relevant for DynamicMIG: a previous preparation attempt for the same
			// claim might have resulted in complete or partial GI/CI creation. Roll
			// that back, and retry creation from scratch (that maybe can later be
			// optimized into filling the gaps).
			if exists && preparedClaim.CheckpointState == ClaimCheckpointStatePrepareStarted {
				klog.V(4).Infof("Claim %s already in PrepareStarted state: attempt rollback before new prepare", ResourceClaimToString(claim))
				if err := s.unpreparePartiallyPrepairedClaim(claimUID, preparedClaim, cp); err != nil {
					results[claimUID] = PrepareResult{Err: fmt.Errorf("unprepare failed for partially prepared claim %s failed: %w", PreparedClaimToString(&preparedClaim, claimUID), err)}
					continue
				}
			}
			for device := range requested {
				pending[device] = claimUID
			}
		}
		toPrepare = append(toPrepare, claim)
	}
	if len(toPrepare) == 0 {
		return results
	}

	tucp0 := time.Now()
	err = s.updateCheckpoint(ctx, func(cp *CheckpointState) {
		for _, claim := range toPrepare {
			cp.PreparedClaims[string(claim.UID)] = PreparedClaim{
				CheckpointState: ClaimCheckpointStatePrepareStarted,
				Status:          claim.Status,
				Name:            claim.Name,
				Namespace:       claim.Namespace,
			}
		}
	})
	if err != nil {
		fail(toPrepare, fmt.Errorf("unable to update checkpoint: %w", err))
		return results
	}
	klog.V(6).Infof("t_prep_update_checkpoint %.3f s", time.Since(tucp0).Seconds())
	klog.V(6).Infof("checkpoint updated for %d claim(s)", len(toPrepare))

	prepared := make(map[string]PreparedDevices, len(toPrepare))
	var completed []*resourceapi.ResourceClaim
	for _, claim := range toPrepare {
		preparedDevices, err := s.prepareClaimDevices(ctx, claim)
		if err != nil {
			results[string(claim.UID)] = PrepareResult{Err: err}
			continue
		}
		prepared[string(claim.UID)] = preparedDevices
		completed = append(completed, claim)
	}
	if len(completed) == 0 {
		return results
	}

	tucp20 := time.Now()
	err = s.updateCheckpoint(ctx, func(cp *CheckpointState) {
		for _, claim := range completed {
			cp.PreparedClaims[string(claim.UID)] = PreparedClaim{
				CheckpointState: ClaimCheckpointStatePrepareCompleted,
				Status:          claim.Status,
				PreparedDevices: prepared[string(claim.UID)],
			}
		}
	})
	if err != nil {
		fail(completed, fmt.Errorf("unable to update checkpoint: %w", err))
		return results
	}
	klog.V(6).Infof("checkpoint updated for %d claim(s)", len(completed))
	klog.V(7).Infof("t_prep_ucp2 %.3f s", time.Since(tucp20).Seconds())

	for _, claim := range completed {
		results[string(claim.UID)] = PrepareResult{Devices: prepared[string(claim.UID)].GetDevices()}
	}
	return results
}

// overlapWithinCall reports a requested device that an earlier claim of the
// same kubelet call already requested.
func overlapWithinCall(requested map[string]struct{}, pending map[string]string) error {
	for device := range requested {
		if other, found := pending[device]; found {
			return fmt.Errorf("requested device %s is already allocated to different claim %s", device, other)
		}
	}
	return nil
}

// prepareClaimDevices prepares the devices of a claim in PrepareStarted state
// and writes its CDI spec.
func (s *DeviceState) prepareClaimDevices(ctx context.Context, claim *resourceapi.ResourceClaim) (PreparedDevices, error) {
	tprep0 := time.Now()
	preparedDevices, err := s.prepareDevices(ctx, claim)
	klog.V(6).Infof("t_prep_core %.3f s (claim %s)", time.Since(tprep0).Seconds(), ResourceClaimToString(claim))
	if err != nil {
		return nil, fmt.Errorf("prepare devices failed: %w", err)
	}

	if featuregates.Enabled(featuregates.PassthroughSupport) {
		for _, device := range preparedDevices.GetDevices() {
			allocatableDevice, ok := s.allocatable[device.DeviceName]
			if !ok {
				klog.Warningf("allocatable not found for device: %v", device.DeviceName)
				continue
			}
			// Why do we do that -- what does that mean?
			s.allocatable.RemoveSiblingDevices(allocatableDevice)
		}
	}

	tccsf0 := time.Now()
	if err := s.cdi.CreateClaimSpecFile(string(claim.UID), preparedDevices); err != nil {
		return nil, fmt.Errorf("unable to create CDI spec file for claim: %w", err)
	}
	klog.V(7).Infof("t_prep_ccsf %.3f s", time.Since(tccsf0).Seconds())
	return preparedDevices, nil
}

// DestroyUnknownMIGDevices() relies on the checkpoint as the source of truth.
// It tries to tear down any existing MIG device that is not referenced by
// currently checkpointed claims in ClaimCheckpointStatePrepareCompleted state.
//
// This routine is currently called once during startup before accepting
// requests from the kubelet. TODO: a better mechanism to make sure it does not
// conflict with overlapping Prepare() and Unprepare() activities (from e.g. a
// separate plugin process, during an upgrade) would be to hold on to file-based
// lock on the checkpoint (during the entire operation). Notworthy: the
// operation may potentially take significant wall time.
//
// We need to learn over time how workload running on a to-be-torn-down MIG
// device may and should affect the teardown attempt.
//
// There may be a fundamental need to invoke this type of cleanup periodically,
// instead of once during startup.
//
// Note: there are other cleanup strategies performed at runtime: (1) periodic
// cleanup of partially prepared but _stale_ claims (2) attempted rollback in
// the Prepare() path for a specific, non-stale claim). Especially once/if this
// method here is executed periodically, there is overlap with (1) -- but there
// are decisive differences:
//
// - This routine here (0) does not mutate the checkpoint. It only tears down
// devices. (1) removes entries from the checkpoint after confirming cleanup.
// (1) may also tear down MIG devices that (0) would otherwise tear down: one
// wins, and that is OK.
//
// - (2) is something that (1) cannot achieve, because the claim in question is
// not stale. A previous Prepare() attempt was executed partially and any state
// mutations performed may make an immediately retried Prepare() fail (with
// "insufficient resources"). In that case, (2) performs an active rollback in
// the business logic of the retried Prepare() call, to help resolve the
// conflict quickly (from the user's point of view). (0) may also help but not
// in a timely fashion.
//
// All cleanup strategies are critical but also dangerous -- when designed or
// implemented wrongly, they may affect workload.
//
// Significance of this cleanup:
//
// 1) Healing out-of-band MIG device creation. Forbidden by design (make sure to
// document tha). Sometimes, MIG devices however still get created manually,
// out-of-band). It is convenient for the system to recover from that
// automatically.
//
// 2) Recovering from interruptions within a multi-step transaction (as of bugs
// within this plugin, issues in the NVML management layer, invasive operations,
// etc). There is a lot of room, especially over time, for state to be drifting
// as of partially performed transactions.
func (s *DeviceState) DestroyUnknownMIGDevices(ctx context.Context) {
	logpfx := "Destroy unknown MIG devices"
	cp, err := s.getCheckpoint(ctx)
	if err != nil {
		klog.Errorf("%s: unable to get checkpoint: %s", logpfx, err)
		return
	}

	// Get checkpointed claims in PrepareCompleted state. Only MIG devices
	// referenced in those will be retained. That is, the below's logic tears
	// down MIG devices that correspond to claims in a PrepareStarted limbo
	// state -- that can only be correct when there are no overlapping
	// NodePrepareResources() executions.
	filtered := make(PreparedClaimsByUID)
	for uid, claim := range cp.PreparedClaims {
		if claim.CheckpointState == ClaimCheckpointStatePrepareCompleted {
			filtered[uid] = claim
		}
	}

	var expectedDeviceNames []DeviceName
	for _, cpclaim := range filtered {
		for _, res := range cpclaim.Status.Allocation.Devices.Results {
			expectedDeviceNames = append(expectedDeviceNames, res.Device)
		}
	}

	klog.Infof("%s: enter teardown routine (%d expect devices: %s)", logpfx, len(expectedDeviceNames), expectedDeviceNames)

	// For now, let this be best-effort. Upon error, proceed with the program,
	// do not crash it. TODO: maybe this should be timeout-controlled.
	if err := s.nvdevlib.obliterateStaleMIGDevices(expectedDeviceNames); err != nil {
		klog.Errorf("%s: obliterateStaleMIGDevices failed: %s", logpfx, err)
	}

	klog.Infof("%s: done", logpfx)
}

func (s *DeviceState) Unprepare(ctx context.Context, claimRef kubeletplugin.NamespacedObject) error {
	return s.UnprepareClaims(ctx, []kubeletplugin.NamespacedObject{claimRef})[string(claimRef.UID)]
}

// UnprepareClaims unprepares the claims of one kubelet call and removes them
// from the checkpoint with a single write.
func (s *DeviceState) UnprepareClaims(ctx context.Context, claimRefs []kubeletplugin.NamespacedObject) map[string]error {
	s.Lock()
	defer s.Unlock()

	results := make(map[string]error, len(claimRefs))
	checkpoint, err := s.getCheckpoint(ctx)
	if err != nil {
		for _, claimRef := range claimRefs {
			results[string(claimRef.UID)] = fmt.Errorf("unable to get checkpoint: %v", err)
		}
		return results
	}

	var removed []kubeletplugin.NamespacedObject
	for _, claimRef := range claimRefs {
		klog.V(6).Infof("Unprepare() for claim '%s'", claimRef.String())
		unprepared, err := s.unprepareClaim(ctx, checkpoint, claimRef)
		results[string(claimRef.UID)] = err
		if unprepared {
			removed = append(removed, claimRef)
		}
	}
	if len(removed) == 0 {
		return results
	}

	// Mutate checkpoint reflecting that all devices for these claims have been
	// unprepared, by virtue of removing their entries (based on claim UID) from
	// the PreparedClaims map.
	err = s.updateCheckpoint(ctx, func(cp *CheckpointState) {
		for _, claimRef := range removed {
			delete(cp.PreparedClaims, string(claimRef.UID))
		}
	})
	for _, claimRef := range removed {
		if err != nil {
			results[string(claimRef.UID)] = fmt.Errorf("error deleting claim from checkpoint: unable to update checkpoint: %w", err)
			continue
		}
		klog.V(6).Infof("Deleted claim from checkpoint: %s", claimRef.String())
	}
	return results
}

// unprepareClaim tears down the devices of one claim. It reports whether the
// claim must be removed from the checkpoint.
func (s *DeviceState) unprepareClaim(ctx context.Context, checkpoint *CheckpointState, claimRef kubeletplugin.NamespacedObject) (bool, error) {
	claimUID := string(claimRef.UID)
	pc, exists := checkpoint.PreparedClaims[claimUID]
	if !exists {
		// Not an error: if this claim UID is not in the checkpoint then this
		// device was never prepared or has already been unprepared (assume that
		// Prepare+Checkpoint are done transactionally). Note that
		// claimRef.String() contains namespace, name, UID.
		klog.V(2).Infof("Unprepare noop: claim not found in checkpoint data: %v", claimRef.String())
		return false, nil
	}

	switch pc.CheckpointState {
	case ClaimCheckpointStatePrepareStarted:
		if err := s.unpreparePartiallyPrepairedClaim(claimUID, pc, checkpoint); err != nil {
			return false, fmt.Errorf("unprepare failed for partially prepared claim %s failed: %w", claimRef.String(), err)
		}
	case ClaimCheckpointStatePrepareCompleted:
		if err := s.unprepareDevices(ctx, claimUID, pc.PreparedDevices); err != nil {
			return false, fmt.Errorf("unprepare devices failed for claim %s: %w", claimRef.String(), err)
		}
	default:
		return false, fmt.Errorf("unsupported ClaimCheckpointState: %v", pc.CheckpointState)
	}

	if featuregates.Enabled(featuregates.PassthroughSupport) {
		for _, device := range pc.PreparedDevices.GetDevices() {
			allocatableDevice, ok := s.allocatable[device.DeviceName]
			if !ok {
				klog.Warningf("allocatable not found for device: %v", device.DeviceName)
				continue
			}
			err := s.discoverSiblingAllocatables(allocatableDevice)
			if err != nil {
				return false, fmt.Errorf("error discovering sibling allocatables: %w", err)
			}
		}
	}

	// TODOMIG: we delete per-claim CDI spec files here in the happy path. In
	// regular operation, that means we don't leak files. However, upon program
	// start, or periodically, clean up CDI spec directory just in case we're
	// ever missing or failing to delete (a) file(s).
	if err := s.cdi.DeleteClaimSpecFile(claimUID); err != nil {
		// Just log an error -- if this fails, we still want to proceed
		// attempting to remove the claim from the checkpoint.
		klog.Errorf("unable to delete CDI spec file for claim %s: %s", claimRef.String(), err)
	}
	return true, nil
}

// Revert HAMi-Core cache setup or potentially partial MIG device creation (not
// acknowledged by transitioning the claim state to PrepareCompleted). For MIG,
// can we safely revert
// that based on the information in checkpoint? As we didn't pull through with
// the regular creation/prepare flow, we conceptually cannot use a specific MIG
// device UUID as input to this cleanup operation. The precise physical MIG
// device configuration however is known: it is encoded in the canonical device
// name. That is, we have the chance to reliably identify and tear down an
// orphaned MIG device (which was created by us, but never got user workload
// assigned). It is absolutely critical, however, that this cleanup method does
// not accidentally tear down the wrong device. At the time of writing, I
// believe that the correct way to achieve that is to verify that currently no
// other claim in the PrepareCompleted state refers to the same device.
//
// The information available to us here is sparse -- for example:
//
//	"checkpointState": "PrepareStarted", "status": {
//	  "allocation": {
//	    "devices": {
//	      "results": [
//	        {
//	          "request": "mig-1g",
//	          "driver": "gpu.nvidia.com",
//	          "pool": "gb-nvl-027-compute06",
//	          "device": "gpu-1-mig-2g47gb-14-0"
//	        }
//	      ]
//	    }
//
// Also note that a plugin restart would tear down such device as part of its
// `DestroyUnknownMIGDevices()` (which is executed before the driver accepts
// requests).
//
// Construct a list of those claims that, according to the current snapshot,
// have been properly prepared.
//
// This is called either for a claim that is known to be stale (not in the API
// server) or for a claim that is not stale but that _we_ are currently
// preparing. In both cases, the `checkpoint` data is fresh enough; there is no
// other entity that currently legitimately owns the device represented in `pc`.
func (s *DeviceState) unpreparePartiallyPrepairedClaim(cuid string, pc PreparedClaim, checkpoint *CheckpointState) error {
	if s.hamiCoreManager != nil {
		// The manager is created only when HAMiCoreSupport is enabled.
		// Prepare may have created the cache directory before a later step
		// failed. Ownership markers allow cleanup even without CUDA or a
		// completed device checkpoint. Re-prepare still skips this rollback.
		return s.hamiCoreManager.Unprepare(cuid, nil)
	}
	// For now, there's nothing to do when DynamicMIG is not enabled.
	if !featuregates.Enabled(featuregates.DynamicMIG) {
		klog.Infof("unprepare noop: preparation started but not completed for claim %s (devices: %v)", PreparedClaimToString(&pc, cuid), pc.Status.Allocation.Devices.Results)
	}

	// When DynamicMIG is enabled, try to identify an orphaned MIG device
	// corresponding to `pc`. To that end, inspect which currently (completely)
	// prepared claims use which devices.
	completedClaims := make(PreparedClaimsByUID)
	for cuid, c := range checkpoint.PreparedClaims {
		if c.CheckpointState == ClaimCheckpointStatePrepareCompleted {
			completedClaims[cuid] = c
		}
	}

	for _, r := range pc.Status.Allocation.Devices.Results {
		devname := r.Device
		ms, err := NewMigSpecTupleFromCanonicalName(devname)
		if err != nil {
			// This may be a regular, full GPU -- in which case there's nothing
			// to do. To be sure that we detect parser errors, log that error
			// though.
			klog.V(6).Infof("Device name %s failed NewMigSpecTupleFromCanonicalName() parsing (assume this is not a MIG device): %s", devname, err)
			continue
		}

		klog.V(1).Infof("Device %s is a MIG device, DynamicMIG mode: deleteMigDevIfExistsAndNotUsedByCompletedClaim()", devname)
		if err := s.deleteMigDevIfExistsAndNotUsedByCompletedClaim(ms, devname, completedClaims); err != nil {
			return fmt.Errorf("deleteMigDevIfExistsAndNotUsedByCompletedClaim failed: %w", err)
		}
	}

	return nil
}

func (s *DeviceState) createCheckpoint(ctx context.Context, cp *CheckpointState) error {
	klog.V(6).Info("acquire cplock (create cp)")
	release, err := s.cplock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return fmt.Errorf("error acquiring cplock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired cplock (createCheckpoint)")
	err = s.checkpoints.Write(checkpointStateToAPI(cp))
	klog.V(7).Info("create cp: done")
	return err
}

func (s *DeviceState) getCheckpoint(ctx context.Context) (*CheckpointState, error) {
	klog.V(7).Info("acquire cplock (getCheckpoint)")
	release, err := s.cplock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return nil, fmt.Errorf("error acquiring cplock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired cplock (getCheckpoint)")

	checkpoint, err := s.checkpoints.Read()
	if err != nil {
		return nil, err
	}

	klog.V(7).Info("checkpoint read")
	return checkpointStateFromAPI(checkpoint), nil
}

// Read checkpoint from store, perform mutation, and write checkpoint back. Any
// mutation of the checkpoint must go through this function. Perform the
// read-mutate-write sequence under a dedicated lock: we must be conceptually
// certain that multiple read-mutate-write actions never overlap. Currently,
// this is also ensured by the global PU lock -- but this inner lock is
// explicit, tested, and can replace the global PU lock if desired.
func (s *DeviceState) updateCheckpoint(ctx context.Context, mutate func(*CheckpointState)) error {
	tucp0 := time.Now()
	klog.V(7).Info("acquire cplock (updateCheckpoint)")
	release, err := s.cplock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return fmt.Errorf("error acquiring cplock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired cplock (updateCheckpoint)")

	err = s.checkpoints.Update(func(checkpoint *checkpointapi.Checkpoint) error {
		// The converted state always has a non-nil `PreparedClaims` map, so
		// insertion is safe.
		cp := checkpointStateFromAPI(checkpoint)
		mutate(cp)
		*checkpoint = *checkpointStateToAPI(cp)
		return nil
	})
	if err != nil {
		return fmt.Errorf("unable to create checkpoint: %w", err)
	}
	klog.V(6).Infof("t_checkpoint_update_total %.3f s", time.Since(tucp0).Seconds())
	return nil
}

func (s *DeviceState) prepareDevices(ctx context.Context, claim *resourceapi.ResourceClaim) (PreparedDevices, error) {
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim not yet allocated")
	}

	klog.V(6).Infof("Preparing devices for claim %s", ResourceClaimToString(claim))

	// Retrieve the full set of device configs for the driver.
	configs, err := GetOpaqueDeviceConfigs(
		configapi.StrictDecoder,
		DriverName,
		claim.Status.Allocation.Devices.Config,
	)
	if err != nil {
		return nil, fmt.Errorf("error getting opaque device configs: %v", err)
	}

	// Add the default GPU and MIG device Configs to the front of the config
	// list with the lowest precedence. This guarantees there will be at least
	// one of each config in the list with len(Requests) == 0 for the lookup below.
	configs = slices.Insert(configs, 0, &OpaqueDeviceConfig{
		Requests: []string{},
		Config:   configapi.DefaultGpuConfig(),
	})
	configs = slices.Insert(configs, 0, &OpaqueDeviceConfig{
		Requests: []string{},
		Config:   configapi.DefaultMigDeviceConfig(),
	})
	if featuregates.Enabled(featuregates.PassthroughSupport) {
		configs = slices.Insert(configs, 0, &OpaqueDeviceConfig{
			Requests: []string{},
			Config:   configapi.DefaultVfioDeviceConfig(),
		})
	}

	// Look through the configs and figure out which one will be applied to
	// each device allocation result based on their order of precedence and type.
	configResultsMap := make(map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult)
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != DriverName {
			continue
		}

		device, exists := s.allocatable[result.Device]
		if !exists {
			return nil, fmt.Errorf("requested device is not allocatable: %v", result.Device)
		}
		// only proceed with config mapping if device is healthy.
		if featuregates.Enabled(featuregates.NVMLDeviceHealthCheck) {
			if !device.IsHealthy() {
				return nil, fmt.Errorf("requested device is not healthy: %v", result.Device)
			}
		}
		for _, c := range slices.Backward(configs) {
			if slices.Contains(c.Requests, result.Request) {
				if _, ok := c.Config.(*configapi.GpuConfig); ok && device.Type() != GpuDeviceType && device.Type() != HAMiGpuDeviceType {
					return nil, fmt.Errorf("cannot apply GpuConfig to device type %s (request: %v)", device.Type(), result.Request)
				}

				if _, ok := c.Config.(*configapi.MigDeviceConfig); ok && !device.IsStaticOrDynMigDevice() {
					return nil, fmt.Errorf("cannot apply MigDeviceConfig to device type %s (request: %v)", device.Type(), result.Request)
				}

				if _, ok := c.Config.(*configapi.VfioDeviceConfig); ok && device.Type() != VfioDeviceType {
					return nil, fmt.Errorf("cannot apply VfioDeviceConfig to device type %s (request: %v)", device.Type(), result.Request)
				}
				configResultsMap[c.Config] = append(configResultsMap[c.Config], &result)
				break
			}
			if len(c.Requests) == 0 {
				if _, ok := c.Config.(*configapi.GpuConfig); ok && device.Type() != GpuDeviceType && device.Type() != HAMiGpuDeviceType {
					continue
				}
				if _, ok := c.Config.(*configapi.MigDeviceConfig); ok && !device.IsStaticOrDynMigDevice() {
					continue
				}
				if _, ok := c.Config.(*configapi.VfioDeviceConfig); ok && device.Type() != VfioDeviceType {
					continue
				}
				configResultsMap[c.Config] = append(configResultsMap[c.Config], &result)
				break
			}
		}
	}

	// Normalize and validate all configs associated with devices that need to
	// be prepared.
	validatedConfigs := make(map[runtime.Object]configapi.Interface)
	for c := range configResultsMap {
		// Cast the opaque config to a configapi.Interface type
		var config configapi.Interface
		switch castConfig := c.(type) {
		case *configapi.GpuConfig:
			config = castConfig
		case *configapi.MigDeviceConfig:
			config = castConfig
		case *configapi.VfioDeviceConfig:
			config = castConfig
		default:
			return nil, fmt.Errorf("runtime object is not a recognized configuration")
		}

		// Normalize the config to set any implied defaults.
		if err := config.Normalize(); err != nil {
			return nil, fmt.Errorf("error normalizing GPU config: %w", err)
		}

		// Validate the config to ensure its integrity.
		if err := config.Validate(); err != nil {
			return nil, fmt.Errorf("error validating GPU config: %w", err)
		}

		validatedConfigs[c] = config
	}

	if featuregates.Enabled(featuregates.HAMiCoreSupport) {
		mergeHAMiGpuGroups(configs, configResultsMap, s.allocatable)
	}

	// Apply all configs associated with devices that need to be prepared. Track
	// device group configs generated from applying the config to the set of
	// device allocation results.
	preparedDeviceGroupConfigState := make(map[runtime.Object]*DeviceConfigState)
	for c, results := range configResultsMap {
		// Apply the config to the list of results associated with it. If this
		// applies to a DynamicMIG device then at this point the device has not
		// yet been created (i.e., the UUID of the MIG device is not yet known).
		configState, err := s.applyConfig(ctx, validatedConfigs[c], claim, results)
		if err != nil {
			return nil, fmt.Errorf("error applying config: %w", err)
		}

		// Capture the prepared device group config in the map.
		preparedDeviceGroupConfigState[c] = configState
	}

	// Walk through each config and its associated device allocation results
	// and construct the list of prepared devices to return.
	var preparedDevices PreparedDevices
	for c, results := range configResultsMap {
		preparedDeviceGroup := PreparedDeviceGroup{
			ConfigState: *preparedDeviceGroupConfigState[c],
		}

		for _, result := range results {
			cdiDevices := []string{}
			// The claim-specific CDI spec (of kind `k8s.gpu.nvidia.com/claim`)
			// has not yet been generated. But we already know the name of a
			// ClaimDevice entry that it will enumerate (by convention).
			if d := s.cdi.GetClaimDeviceName(string(claim.UID), s.allocatable[result.Device], preparedDeviceGroupConfigState[c].containerEdits); d != "" {
				cdiDevices = append(cdiDevices, d)
			}

			device := &kubeletplugin.Device{
				Requests:     []string{result.Request},
				PoolName:     result.Pool,
				DeviceName:   result.Device,
				CDIDeviceIDs: cdiDevices,
			}

			adev := s.allocatable[result.Device]
			var preparedDevice PreparedDevice

			switch adev.Type() {
			case HAMiGpuDeviceType:
				preparedDevice.HAMiGpu = &PreparedHAMiGpu{
					Info:   s.allocatable[result.Device].HAMiGpu,
					Device: device,
				}
			case GpuDeviceType:
				preparedDevice.Gpu = &PreparedGpu{
					Info:   adev.Gpu,
					Device: device,
				}
			case MigStaticDeviceType:
				preparedDevice.Mig = &PreparedMigDevice{
					Concrete: adev.MigStatic.LiveTuple(),
					Device:   device,
				}
			case MigDynamicDeviceType:
				migspec := adev.MigDynamic
				// Note: immediately after createMigDevice() returns, we could
				// persist data to disk that may be useful for cleaning up a
				// partial prepare more reliably (such as the MIG device UUID).
				tcmig0 := time.Now()
				migdev, err := s.nvdevlib.createMigDevice(migspec)
				klog.V(6).Infof("t_prep_create_mig_dev %.3f s (claim %s)", time.Since(tcmig0).Seconds(), ResourceClaimToString(claim))
				if err != nil {
					return nil, fmt.Errorf("error creating MIG device: %w", err)
				}
				preparedDevice.Mig = &PreparedMigDevice{
					Concrete: migdev.LiveTuple(),
					Device:   device,
				}
			case VfioDeviceType:
				preparedDevice.Vfio = &PreparedVfioDevice{
					Info:   s.allocatable[result.Device].Vfio,
					Device: device,
				}
			}

			klog.V(6).Infof("Prepared device for claim '%s': %s", ResourceClaimToString(claim), device.DeviceName)
			// Here is a unique opportunity to update the checkpoint, reflecting
			// the current state of device preparation (still within
			// PrepareStarted state, but with more detail than before). There is
			// potential for crashes and early termination between here and
			// final claim preparation.
			preparedDeviceGroup.Devices = append(preparedDeviceGroup.Devices, preparedDevice)
		}

		preparedDevices = append(preparedDevices, &preparedDeviceGroup)
	}

	return preparedDevices, nil
}

// mergeHAMiGpuGroups moves the claim's HAMi GPUs into one config group. Each
// group gets its own HAMi-Core edits, which number the GPUs from zero, so GPUs
// split across groups would reuse limit indices. The merged configs differ
// only in sharing settings, and HAMiCoreSupport excludes the features that
// apply them.
func mergeHAMiGpuGroups(configs []*OpaqueDeviceConfig, configResultsMap map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult, allocatable AllocatableDevices) {
	var target runtime.Object
	for _, c := range configs {
		results := configResultsMap[c.Config]
		if !slices.ContainsFunc(results, func(r *resourceapi.DeviceRequestAllocationResult) bool {
			return allocatable[r.Device].Type() == HAMiGpuDeviceType
		}) {
			continue
		}
		if target == nil {
			target = c.Config
			continue
		}
		configResultsMap[target] = append(configResultsMap[target], results...)
		delete(configResultsMap, c.Config)
	}
}

func (s *DeviceState) unprepareDevices(ctx context.Context, claimUID string, devices PreparedDevices) error {
	klog.V(6).Infof("Unpreparing claim '%s', previously prepared devices from checkpoint: %v", claimUID, devices.GetDeviceNames())
	for _, group := range devices {
		// Unconfigure the vfio-pci devices.
		if featuregates.Enabled(featuregates.PassthroughSupport) {
			err := s.unprepareVfioDevices(ctx, group.Devices.VfioDevices())
			if err != nil {
				return err
			}
		}

		// TODOMIG: do this after MPS/TimeSlicing primitive teardown?
		for _, device := range group.Devices {
			switch device.Type() {
			case HAMiGpuDeviceType:
				klog.V(4).Infof("Unprepare: HAMi-Core GPU: clean up temporary files for HAMi-Core (GPU %s)", device.HAMiGpu.Info.String())
			case GpuDeviceType:
				klog.V(4).Infof("Unprepare: regular GPU: noop (GPU %s)", device.Gpu.Info.String())
			case PreparedMigDeviceType:
				if featuregates.Enabled(featuregates.DynamicMIG) {
					mig := device.Mig.Concrete
					klog.V(4).Infof("Unprepare: tear down MIG device '%s' for claim '%s'", mig.MigUUID, claimUID)
					// Errors during MIG device deletion are generally rare but
					// have to be expected, and should fail the
					// NodeUnprepareResources() operation. This may for example
					// be 'error destroying GPU Instance: In use by another
					// client' and resolve itself soon; when the conflicting
					// party goes away. Log an explicit warning, in addition to
					// returning an error.
					err := s.nvdevlib.deleteMigDevice(mig)
					if err != nil {
						klog.Warningf("Error deleting MIG device %s: %s", device.Mig.Device.DeviceName, err)
						return fmt.Errorf("error deleting MIG device %s: %w", device.Mig.Device.DeviceName, err)
					}
				} else {
					klog.V(4).Infof("Unprepare: static MIG: noop (MIG %s)", device.Mig.Concrete.MigUUID)
				}
			}
		}

		if featuregates.Enabled(featuregates.HAMiCoreSupport) {
			err := s.hamiCoreManager.Unprepare(claimUID, group.Devices.HAMiGpus())
			if err != nil {
				return fmt.Errorf("error cleanup hami devices: %w", err)
			}
		}

		// Stop any MPS control daemons started for each group of prepared devices.
		if featuregates.Enabled(featuregates.MPSSupport) {
			mpsControlDaemon := s.mpsManager.NewMpsControlDaemon(claimUID, group)
			if err := mpsControlDaemon.Stop(ctx); err != nil {
				return fmt.Errorf("error stopping MPS control daemon: %w", err)
			}
		}

		// Go back to default time-slicing for all full GPUs.
		if featuregates.Enabled(featuregates.TimeSlicingSettings) {
			tsc := configapi.DefaultGpuConfig().Sharing.TimeSlicingConfig
			if err := s.tsManager.SetTimeSlice(group.Devices.GpuUUIDs(), tsc); err != nil {
				return fmt.Errorf("error setting timeslice for devices: %w", err)
			}
		}

	}
	return nil
}

func (s *DeviceState) getAllocatableVfioDevice(uuid string) (*AllocatableDevice, error) {
	for _, allocatable := range s.allocatable {
		if allocatable.Type() != VfioDeviceType {
			continue
		}
		if allocatable.Vfio.UUID == uuid {
			return allocatable, nil
		}
	}
	return nil, fmt.Errorf("allocatable device not found for vfio device: %v", uuid)
}

func (s *DeviceState) unprepareVfioDevices(ctx context.Context, devices PreparedDeviceList) error {
	for _, device := range devices {
		vfioAllocatable, err := s.getAllocatableVfioDevice(device.Vfio.Info.UUID)
		if err != nil {
			return fmt.Errorf("error getting allocatable device for vfio device: %w", err)
		}
		if err := s.vfioPciManager.Unconfigure(ctx, vfioAllocatable.Vfio); err != nil {
			return fmt.Errorf("error unconfiguring vfio device: %w", err)
		}
	}
	return nil
}

// TODO: this needs a code comment -- what's the primary purpose, and how should
// this relate to MIG devices?
func (s *DeviceState) discoverSiblingAllocatables(device *AllocatableDevice) error {
	switch device.Type() {
	case GpuDeviceType:
		if !device.Gpu.vfioEnabled {
			return nil
		}
		vfio, err := s.nvdevlib.discoverVfioDevice(device.Gpu)
		if err != nil {
			return fmt.Errorf("error discovering vfio device: %w", err)
		}
		s.allocatable[vfio.CanonicalName()] = vfio
	case VfioDeviceType:
		gpu, migs, err := s.nvdevlib.discoverGPUByPCIBusID(device.Vfio.pcieBusID)
		if err != nil {
			return fmt.Errorf("error discovering gpu by pci bus id: %w", err)
		}
		s.allocatable[gpu.CanonicalName()] = gpu
		device.Vfio.parent = gpu.Gpu
		for _, mig := range migs {
			s.allocatable[mig.CanonicalName()] = mig
		}
	case MigStaticDeviceType:
		// TODO: Implement once dynamic MIG is supported.
		return nil
	case MigDynamicDeviceType:
		// TODO: Implement once dynamic MIG is supported.
		return nil
	}
	return nil
}

func (s *DeviceState) applyConfig(ctx context.Context, config configapi.Interface, claim *resourceapi.ResourceClaim, results []*resourceapi.DeviceRequestAllocationResult) (*DeviceConfigState, error) {
	switch castConfig := config.(type) {
	case *configapi.GpuConfig:
		klog.V(7).Infof("applySharingConfig() for GpuConfig")
		return s.applySharingConfig(ctx, castConfig.Sharing, claim, results)
	case *configapi.MigDeviceConfig:
		klog.V(7).Infof("applySharingConfig() for MigDeviceConfig")
		return s.applySharingConfig(ctx, castConfig.Sharing, claim, results)
	case *configapi.VfioDeviceConfig:
		klog.V(7).Infof("applySharingConfig() for VfioDeviceConfig")
		return s.applyVfioDeviceConfig(ctx, castConfig, claim, results)
	default:
		return nil, fmt.Errorf("unknown config type: %T", castConfig)
	}
}

func (s *DeviceState) applySharingConfig(ctx context.Context, config configapi.Sharing, claim *resourceapi.ResourceClaim, results []*resourceapi.DeviceRequestAllocationResult) (*DeviceConfigState, error) {
	// Get the list of claim requests this config is being applied over.
	var requests []string
	for _, r := range results {
		requests = append(requests, r.Request)
	}

	// Get the list of allocatable devices this config is being applied over.
	requestedDevices := make(AllocatableDevices)
	for _, r := range results {
		requestedDevices[r.Device] = s.allocatable[r.Device]
	}

	// Declare a device group state object to populate.
	var configState DeviceConfigState

	if featuregates.Enabled(featuregates.HAMiCoreSupport) {
		var err error
		configState.containerEdits, err = s.hamiCoreManager.GetCDIContainerEdits(ctx, claim, requestedDevices)
		if err != nil {
			return nil, fmt.Errorf("error configuring HAMi-Core claim %s: %w", claim.UID, err)
		}
	}

	// Apply time-slicing settings (if available and feature gate enabled).
	if featuregates.Enabled(featuregates.TimeSlicingSettings) && config.IsTimeSlicing() {
		tsc, err := config.GetTimeSlicingConfig()
		if err != nil {
			return nil, fmt.Errorf("error getting timeslice config for requests '%v' in claim '%v': %w", requests, claim.UID, err)
		}
		if tsc != nil {
			// Get UUIDs of physical GPUs for which to change the timeslicing
			// settings. Do this only for any requested full GPUs. Note:
			// timeslicing settings cannot be set on MIG devices directly.
			// Hence, the API does not allow for setting `timeSlicingConfig` on
			// a `MigDeviceConfig`. TODO: should we do this for passthrough
			// devices?
			uuids := requestedDevices.GpuUUIDs()
			klog.V(6).Infof("SetTimeSlice() for full GPUs with UUIDs: %s", uuids)
			err = s.tsManager.SetTimeSlice(uuids, tsc)
			if err != nil {
				return nil, fmt.Errorf("error setting timeslice config for requests '%v' in claim '%v': %w", requests, claim.UID, err)
			}
		}
	}

	// Apply MPS settings (if available and feature gate enabled).
	if featuregates.Enabled(featuregates.MPSSupport) && config.IsMps() {
		if featuregates.Enabled(featuregates.DynamicMIG) {
			// TODO: create MIG device first, get its UUID, and then enable MPS
			// for that device -- probably based on a `PreparedDevicesList`, and
			// not based on `AllocatableDevices`.
			return nil, fmt.Errorf("MPS is not yet supported when using featureGates.DynamicMIG=true")
		}
		mpsc, err := config.GetMpsConfig()
		if err != nil {
			return nil, fmt.Errorf("error getting MPS configuration: %w", err)
		}
		mpsControlDaemon := s.mpsManager.NewMpsControlDaemon(string(claim.UID), requestedDevices)
		if err := mpsControlDaemon.Start(ctx, mpsc); err != nil {
			return nil, fmt.Errorf("error starting MPS control daemon: %w", err)
		}
		if err := mpsControlDaemon.AssertReady(ctx); err != nil {
			return nil, fmt.Errorf("MPS control daemon is not yet ready: %w", err)
		}
		configState.MpsControlDaemonID = mpsControlDaemon.GetID()
		configState.containerEdits = mpsControlDaemon.GetCDIContainerEdits()
	}

	return &configState, nil
}

func (s *DeviceState) applyVfioDeviceConfig(ctx context.Context, config *configapi.VfioDeviceConfig, claim *resourceapi.ResourceClaim, results []*resourceapi.DeviceRequestAllocationResult) (*DeviceConfigState, error) {
	if !featuregates.Enabled(featuregates.PassthroughSupport) {
		return nil, nil
	}
	var configState DeviceConfigState

	// Configure the vfio-pci devices.
	for _, r := range results {
		info := s.allocatable[r.Device]
		err := s.vfioPciManager.Configure(ctx, info.Vfio)
		if err != nil {
			return nil, err
		}
	}

	return &configState, nil
}

// GetOpaqueDeviceConfigs returns an ordered list of the configs contained in possibleConfigs for this driver.
//
// Configs can either come from the resource claim itself or from the device
// class associated with the request. Configs coming directly from the resource
// claim take precedence over configs coming from the device class. Moreover,
// configs found later in the list of configs attached to its source take
// precedence over configs found earlier in the list for that source.
//
// All of the configs relevant to the driver from the list of possibleConfigs
// will be returned in order of precedence (from lowest to highest). If no
// configs are found, nil is returned.
func GetOpaqueDeviceConfigs(
	decoder runtime.Decoder,
	driverName string,
	possibleConfigs []resourceapi.DeviceAllocationConfiguration,
) ([]*OpaqueDeviceConfig, error) {
	// Collect all configs in order of reverse precedence.
	var classConfigs []resourceapi.DeviceAllocationConfiguration
	var claimConfigs []resourceapi.DeviceAllocationConfiguration
	var candidateConfigs []resourceapi.DeviceAllocationConfiguration
	for _, config := range possibleConfigs {
		switch config.Source {
		case resourceapi.AllocationConfigSourceClass:
			classConfigs = append(classConfigs, config)
		case resourceapi.AllocationConfigSourceClaim:
			claimConfigs = append(claimConfigs, config)
		default:
			return nil, fmt.Errorf("invalid config source: %v", config.Source)
		}
	}
	candidateConfigs = append(candidateConfigs, classConfigs...)
	candidateConfigs = append(candidateConfigs, claimConfigs...)

	// Decode all configs that are relevant for the driver.
	var resultConfigs []*OpaqueDeviceConfig
	for _, config := range candidateConfigs {
		// If this is nil, the driver doesn't support some future API extension
		// and needs to be updated.
		if config.Opaque == nil {
			return nil, fmt.Errorf("only opaque parameters are supported by this driver")
		}

		// Configs for different drivers may have been specified because a
		// single request can be satisfied by different drivers. This is not
		// an error -- drivers must skip over other driver's configs in order
		// to support this.
		if config.Opaque.Driver != driverName {
			continue
		}

		decodedConfig, err := runtime.Decode(decoder, config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("error decoding config parameters: %w", err)
		}

		resultConfig := &OpaqueDeviceConfig{
			Requests: config.Requests,
			Config:   decodedConfig,
		}

		resultConfigs = append(resultConfigs, resultConfig)
	}

	return resultConfigs, nil
}

// TODO: this needs a code comment.
func (s *DeviceState) UpdateDeviceHealthStatus(d *AllocatableDevice, hs HealthStatus) {
	s.Lock()
	defer s.Unlock()

	switch d.Type() {
	case GpuDeviceType:
		d.Gpu.health = hs
	case MigDynamicDeviceType:
		// Here we do not have access to a concrete MIG device. The
		// 'allocatable' MIG device is an abstract representation to a specific
		// MIG device.
		klog.Warningf("UpdateDeviceHealthStatus() called for abstract, dynamic MIG device %s: %s", d.MigDynamic.CanonicalName(), hs)
	case MigStaticDeviceType:
		// Does it make sense to update the health for a MIG device? Do we
		// receive health events that are specific to individual MIG devices? If
		// yes: does this allow for making conclusions about the parent device?
		d.MigStatic.health = hs
	default:
		klog.V(6).Infof("Cannot update health status for unknown device type: %s", d.Type())
		return
	}
	klog.V(4).Infof("Updated device: %s health status to %s", d.UUID(), hs)
}

// requestedNonAdminDevices returns the set of device names requested by the claim,
// excluding admin-access allocations.
func (s *DeviceState) requestedNonAdminDevices(claim *resourceapi.ResourceClaim) map[string]struct{} {
	requested := make(map[string]struct{}, len(claim.Status.Allocation.Devices.Results))

	for _, r := range claim.Status.Allocation.Devices.Results {
		if r.Driver != DriverName {
			continue
		}
		if r.AdminAccess != nil && *r.AdminAccess {
			continue
		}
		requested[r.Device] = struct{}{}
	}
	return requested
}

// validateNoOverlappingPreparedDevices checks whether the given claim requests any device that is
// already allocated (non-admin) to a different claim that has completed preparation.
func (s *DeviceState) validateNoOverlappingPreparedDevices(checkpoint *CheckpointState, claim *resourceapi.ResourceClaim) error {
	claimUID := string(claim.UID)

	// Get the set of requested non-admin devices for the current claim.
	requestedDevices := s.requestedNonAdminDevices(claim)
	if len(requestedDevices) == 0 {
		return nil
	}

	for existingClaimUID, pc := range checkpoint.PreparedClaims {
		// Skip the current claim.
		if existingClaimUID == claimUID {
			continue
		}
		if pc.CheckpointState != ClaimCheckpointStatePrepareCompleted {
			continue
		}

		// Get the non-admin devices from the prepared claim in the checkpoint.
		// We allow overlapping device allocations only if they are requested with admin access.
		preparedDevices := pc.GetNonAdminDevices()
		if len(preparedDevices) == 0 {
			continue
		}

		// Check for overlaps between requested devices from the current claim and others.
		for device := range requestedDevices {
			if _, found := preparedDevices[device]; found {
				return fmt.Errorf(
					"requested device %s is already allocated to different claim %s",
					device, existingClaimUID,
				)
			}
		}
	}
	return nil
}

// Make this best-effort for now (do not return an error, but log details).
func (s *DeviceState) deleteMigDevIfExistsAndNotUsedByCompletedClaim(ms *MigSpecTuple, dname DeviceName, completelyPreparedClaims PreparedClaimsByUID) error {
	for uid, claim := range completelyPreparedClaims {
		for _, res := range claim.Status.Allocation.Devices.Results {
			if res.Device == dname {
				klog.V(1).Infof("Device %s is in use by completely prepared claim %s", dname, PreparedClaimToString(&claim, uid))
				return nil
			}
		}
	}

	klog.V(1).Infof("Device '%s' is not in use by any completely prepared claim, find corresponding actual MIG device", dname)
	mlt, err := s.nvdevlib.FindMigDevBySpec(ms)
	if err != nil {
		return fmt.Errorf("FindMigDevBySpecTuple() failed for %s: %s", dname, err)
	}

	if mlt == nil {
		klog.V(1).Infof("No live MIG device corresponding to name %s currently exists (nothing to clean up)", dname)
		return nil
	}

	klog.V(1).Infof("MIG device corresponding to name %s found with UUID %s -- attempt to tear down", dname, mlt.MigUUID)
	if err := s.nvdevlib.deleteMigDevice(mlt); err != nil {
		return fmt.Errorf("MIG device deletion failed: %w", err)
	}

	return nil
}
