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
	"os"
	"testing"

	featuregatetesting "k8s.io/component-base/featuregate/testing"

	"github.com/Project-HAMi/k8s-dra-driver/pkg/featuregates"
)

// TestMain runs this package's tests with HAMiCoreSupport disabled. The
// upstream unit tests copied into this package assume upstream's feature gate
// defaults, where the gate does not exist. HAMi tests enable it explicitly.
func TestMain(m *testing.M) {
	if err := featuregates.FeatureGates().SetFromMap(map[string]bool{
		string(featuregates.HAMiCoreSupport): false,
	}); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// setHAMiCoreForTest sets HAMiCoreSupport for the duration of the test, and
// disables the gates it excludes: some upstream tests enable those gates
// without restoring them.
func setHAMiCoreForTest(t *testing.T, enabled bool) {
	t.Helper()
	featuregatetesting.SetFeatureGatesDuringTest(t, featuregates.FeatureGates(), featuregatetesting.FeatureOverrides{
		featuregates.HAMiCoreSupport:           enabled,
		featuregates.TimeSlicingSettings:       false,
		featuregates.MPSSupport:                false,
		featuregates.PassthroughSupport:        false,
		featuregates.DynamicMIG:                false,
		featuregates.ComputeDomainCliques:      false,
		featuregates.ConsumableShares:          false,
		featuregates.FabricManagerPartitioning: false,
	})
}
