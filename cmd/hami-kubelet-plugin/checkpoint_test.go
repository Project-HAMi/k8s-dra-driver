/*
 * Copyright 2026 The HAMi Authors.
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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
)

// fixtureCheckpointState is the content of testdata/legacy-checkpoint.json,
// which was written by the kubelet checkpointmanager-based code.
func fixtureCheckpointState() *CheckpointState {
	dev := func(req, name string) *kubeletplugin.Device {
		return &kubeletplugin.Device{Requests: []string{req}, PoolName: "node-a", DeviceName: name, CDIDeviceIDs: []string{"k8s.gpu.nvidia.com/device=" + name}}
	}
	return &CheckpointState{
		NodeBootID: "boot-id-1",
		PreparedClaims: PreparedClaimsByUID{
			"claim-uid-1": {
				CheckpointState: ClaimCheckpointStatePrepareCompleted,
				Name:            "claim-1",
				Namespace:       "default",
				Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{{Request: "gpu", Driver: DriverName, Pool: "node-a", Device: "gpu-0"}},
				}}},
				PreparedDevices: PreparedDevices{
					{Devices: PreparedDeviceList{
						{HAMiGpu: &PreparedHAMiGpu{Info: &HAMiGpuInfo{GpuInfo{UUID: "GPU-bbbb"}}, Device: dev("hami", "hami-gpu-1")}},
						{Gpu: &PreparedGpu{Info: &GpuInfo{UUID: "GPU-aaaa"}, Device: dev("gpu", "gpu-0")}},
					}},
					{Devices: PreparedDeviceList{
						{Mig: &PreparedMigDevice{Concrete: &MigLiveTuple{ParentMinor: 1, GIID: 2, CIID: 0, MigUUID: "MIG-cccc", ParentUUID: "GPU-dddd"}, Device: dev("mig", "gpu-1-mig-1g10gb-2")}},
						{Vfio: &PreparedVfioDevice{Info: &VfioDeviceInfo{UUID: "GPU-eeee"}, Device: dev("vfio", "gpu-3-vfio")}},
					}, ConfigState: DeviceConfigState{MpsControlDaemonID: "mps-claim-uid-1"}},
				},
			},
			"claim-uid-2": {
				CheckpointState: ClaimCheckpointStatePrepareStarted,
				Name:            "claim-2",
				Namespace:       "team-a",
			},
		},
	}
}

// fixtureCheckpointStateV1 is the content of testdata/legacy-checkpoint-v1.json:
// the oldest format, which only holds completed claims without names.
func fixtureCheckpointStateV1() *CheckpointState {
	state := fixtureCheckpointState()
	claim := state.PreparedClaims["claim-uid-1"]
	claim.Name, claim.Namespace = "", ""
	return &CheckpointState{PreparedClaims: PreparedClaimsByUID{"claim-uid-1": claim}}
}

func TestCheckpointRoundtrip(t *testing.T) {
	s := newTestDeviceState(t)
	ctx := context.Background()

	got, err := s.getCheckpoint(ctx)
	require.NoError(t, err)
	assert.Equal(t, newCheckpointState(), got)

	require.NoError(t, s.createCheckpoint(ctx, fixtureCheckpointState()))
	got, err = s.getCheckpoint(ctx)
	require.NoError(t, err)
	assert.Equal(t, fixtureCheckpointState(), got)
}

// TestLegacyCheckpointMigrates checks that checkpoints written by the kubelet
// checkpointmanager-based driver are migrated (deprecated, will be removed in a future version).
func TestLegacyCheckpointMigrates(t *testing.T) {
	for fixture, want := range map[string]*CheckpointState{
		"testdata/legacy-checkpoint.json":    fixtureCheckpointState(),
		"testdata/legacy-checkpoint-v1.json": fixtureCheckpointStateV1(),
	} {
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			legacy, err := os.ReadFile(fixture)
			require.NoError(t, err)
			s := newTestDeviceState(t)
			ctx := context.Background()
			require.NoError(t, os.WriteFile(s.checkpointPath, legacy, 0o600))

			got, err := s.getCheckpoint(ctx)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			migrated, err := os.ReadFile(s.checkpointPath)
			require.NoError(t, err)
			assert.Contains(t, string(migrated), `"apiVersion":"checkpoint.internal.project-hami.io/v1"`)
			assert.Contains(t, string(migrated), `"driverName":"hami-core-gpu.project-hami.io"`)

			got, err = s.getCheckpoint(ctx)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			again, err := os.ReadFile(s.checkpointPath)
			require.NoError(t, err)
			assert.Equal(t, migrated, again)
		})
	}
}
