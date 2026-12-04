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

	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

const (
	testClaimUID    = "claim-uid"
	testBootID      = "boot-current"
	testCDIDeviceID = "k8s.hami-core-gpu.project-hami.io/claim=claim-uid-gpu-0"
)

func newTestDeviceState(t *testing.T) *DeviceState {
	return newTestDeviceStateInDir(t, t.TempDir())
}

func newTestDeviceStateInDir(t *testing.T, dir string) *DeviceState {
	cm, err := checkpointmanager.NewCheckpointManager(dir)
	require.NoError(t, err)
	return &DeviceState{
		checkpointManager: cm,
		cplock:            flock.NewFlock(filepath.Join(dir, "cp.lock")),
		config:            &Config{flags: &Flags{nodeName: "node"}},
	}
}

func completedHAMiClaim() PreparedClaim {
	return PreparedClaim{
		CheckpointState: ClaimCheckpointStatePrepareCompleted,
		PreparedDevices: PreparedDevices{{
			Devices: PreparedDeviceList{{
				HAMiGpu: &PreparedHAMiGpu{
					Device: &CheckpointedDevice{
						Requests:     []string{"gpu"},
						PoolName:     "node",
						DeviceName:   "gpu-0",
						CDIDeviceIDs: []string{testCDIDeviceID},
					},
				},
			}},
		}},
	}
}

func TestPrepareReturnsCompletedHAMiClaim(t *testing.T) {
	ctx := context.Background()
	s := newTestDeviceState(t)
	require.NoError(t, s.createCheckpoint(ctx, &Checkpoint{V2: &CheckpointV2{
		NodeBootID:     testBootID,
		PreparedClaims: PreparedClaimsByUID{testClaimUID: completedHAMiClaim()},
	}}))

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "claim", UID: testClaimUID},
	}
	devices, err := s.Prepare(ctx, claim)
	require.NoError(t, err)
	require.Len(t, devices, 1)
	require.Equal(t, []string{testCDIDeviceID}, devices[0].CDIDeviceIDs)
}

// A node upgraded from v0.2.0 keeps its prepared claims. The checkpoint
// checksum covers the re-serialized JSON, so every field added since then must
// be omitted when empty, or the old checkpoint is rejected as corrupt.
func TestCheckpointFromV020(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := newTestDeviceStateInDir(t, dir)
	data, err := os.ReadFile(filepath.Join("testdata", "checkpoint-v0.2.0.json"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, DriverPluginCheckpointFileBasename), data, 0o600))

	cp, err := s.getCheckpoint(ctx)
	require.NoError(t, err, "a v0.2.0 checkpoint must pass checksum verification")
	require.Equal(t, "boot-v020", cp.GetNodeBootID())
	claim, exists := cp.V2.PreparedClaims["claim-uid"]
	require.True(t, exists)
	require.Equal(t, ClaimCheckpointStatePrepareCompleted, claim.CheckpointState)
	devices := claim.PreparedDevices.GetDevices()
	require.Len(t, devices, 1)
	require.Equal(t, "hami-gpu-0", devices[0].DeviceName)
	require.Equal(t, []string{"k8s.hami-core-gpu.project-hami.io/claim=claim-uid-hami-gpu-0"}, devices[0].CDIDeviceIDs)
	require.Equal(t, "GPU-test-0", claim.PreparedDevices[0].Devices[0].HAMiGpu.Info.UUID)
}
