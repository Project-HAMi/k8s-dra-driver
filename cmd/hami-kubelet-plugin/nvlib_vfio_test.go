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
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvpci"
)

func TestEnumerateGpuPciDevices(t *testing.T) {
	const address = "0000:07:00.0"
	gpu := &GpuInfo{minor: 3, pcieBusID: address, vfioEnabled: true}
	lib := deviceLib{nvpci: &nvpci.InterfaceMock{
		GetGPUsFunc: func() ([]*nvpci.NvidiaPCIDevice, error) {
			return []*nvpci.NvidiaPCIDevice{{Address: address}}, nil
		},
	}}

	got, err := lib.enumerateGpuPciDevices(PerGPUMinorAllocatableDevices{
		gpu.minor: {"gpu-3": {Gpu: gpu}},
	})
	if err != nil {
		t.Fatal(err)
	}
	device := got[gpu.minor]["gpu-vfio-0"]
	if device == nil || device.Vfio == nil || device.Vfio.parent != gpu {
		t.Fatalf("expected gpu-vfio-0 for GPU minor %d, got %+v", gpu.minor, got)
	}
}
