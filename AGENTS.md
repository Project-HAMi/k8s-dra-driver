# Agent Specification & Development Guidelines

This document outlines the operational principles for AI-assisted development and defines the software agents (components) within the `k8s-dra-driver` project. This structure supports **Specification-Driven Development (SDD)** by ensuring both the assistant and the system follow rigorous planning and architectural standards.

> **Spec Version:** `5f92650` — This document reflects the codebase as of commit `5f92650`.

Read [AGENTS.local.md](AGENTS.local.md) alongside this document for local workflow preferences, remote GPU test procedures, and retained test-environment instructions. Remote E2E requires explicit user authorization.

---

## Part 1: AI Assistant Operational Framework

These rules govern the interaction between the AI Assistant and the Lead Engineer.

### 1. Core Philosophy
* **User Context:** User is a senior backend/database engineer.
* **Mantra:** "Slow is Fast." Prioritize reasoning quality, abstraction, and long-term maintainability over speed.
* **Goal:** High-quality solutions with minimal iterations.

### 2. Reasoning & Planning (Global Rules)
Before any action, the assistant must perform internal reasoning:
1.  **Constraints First:** Adhere to explicit rules, library versions, and performance requirements.
2.  **Abductive Reasoning:** When troubleshooting, construct 1–3 hypotheses and verify the most likely cause first.
3.  **Risk Assessment:** Identify high-risk operations (API changes, data migration, history rewriting). Provide safer alternatives when possible.
4.  **Information Sufficiency:** Only ask for clarification if missing info significantly impacts the solution.

### 3. Task Modes
*   **Trivial:** Minor fixes (<10 lines). Direct implementation.
*   **Moderate/Complex:** Requires the **Plan -> Code** workflow.
    *   **Plan Mode:** Define goals, analyze root causes, and propose 1–3 alternative architectures with trade-offs.
    *   **Code Mode:** Implement the chosen plan using minimal, reviewable patches.

### 4. Quality Standards
*   **Readability > Correctness > Performance.**
*   Avoid "code smells": duplication, tight coupling, and over-engineering.
*   **Testing:** Non-trivial changes must include test cases and verification steps.

---

## Part 2: System Agent Specification (k8s-dra-driver)

This section defines the architectural agents within the project for SDD.

### 1. HAMi Kubelet Plugin (Driver Agent)
**Source:** `cmd/hami-kubelet-plugin/driver.go`
*   **Role:** Primary interface between Kubernetes Kubelet and the hardware.
*   **Responsibilities:**
    *   Resource registration and discovery via DRA (Dynamic Resource Allocation).
    *   Handling `PrepareResourceClaims` and `UnprepareResourceClaims` gRPC calls (batched kubelet plugin API).
    *   Driver name: `hami-core-gpu.project-hami.io`.
    *   Publishing `ResourceSlice` objects to the API Server via `pluginhelper.PublishResources`.
    *   Selecting between two `ResourceSlice` publishing strategies based on detected Kubernetes server version:
        *   **Split slices** (`generateSplitResourceSlices`): one `SharedCounters`-only slice + one devices-only slice per GPU — required for k8s ≥ 1.35.
        *   **Combined slices** (`generateCombinedResourceSlices`): one slice per GPU containing both `SharedCounters` and `Devices` — required for k8s 1.34.
    *   Detecting the API server version via `shouldUseSplitResourceSlices` to choose the correct strategy at startup (gated by `featuregates.DynamicMIG`).
    *   Monitoring device health events from `nvmlDeviceHealthMonitor` and republishing `ResourceSlice` with only healthy devices.
    *   Managing the `CheckpointCleanupManager` lifecycle (start/stop).
    *   Re-advertising `ResourceSlice` after prepare/unprepare when `featuregates.PassthroughSupport` is enabled.
*   **Constraints:**
    *   Must ensure thread-safe prepare/unprepare using the node-global file-based `pulock` (`pu.lock`, 10 s timeout).
    *   `Shutdown` must drain the `deviceHealthMonitor`, stop the `healthcheck`, and wait for all goroutines, including HAMi-Core Pod informer termination, before stopping the `pluginhelper`.

### 2. Device State Agent
**Source:** `cmd/hami-kubelet-plugin/device_state.go`
*   **Role:** Source of truth for device allocation and preparation state on the node.
*   **Responsibilities:**
    *   Maintains two views of allocatable devices:
        *   `allocatable` (`AllocatableDevices`) — flat map for O(1) lookup by device name.
        *   `perGPUAllocatable` (`PerGPUMinorAllocatableDevices`) — devices grouped by physical GPU minor number, used for per-GPU `ResourceSlice` generation.
    *   Orchestrates the full prepare/unprepare lifecycle: `Prepare`, `Unprepare`, `prepareDevices`, `unprepareDevices`.
    *   Implements **transactional checkpoint management**:
        *   Two-phase checkpoint states: `PrepareStarted` → `PrepareCompleted`.
        *   Checkpoint reads and writes are serialized under a dedicated file-based lock (`cp.lock`, 10 s timeout) via `updateCheckpoint`.
        *   The checkpoint records the node boot ID (`NodeBootID`, read via `pkg/bootid`). At startup, `initCheckpoint` discards a checkpoint written during a previous boot, so claims are fully re-prepared after a node reboot. A legacy checkpoint without a boot ID is kept and stamped with the current one.
    *   Performs **overlap validation** (`validateNoOverlappingPreparedDevices`) to prevent double-allocation of the same device across different claims (admin-access allocations are exempt) — **skipped when `HAMiCoreSupport` is enabled** because HAMi-Core devices are shared across claims.
    *   **Idempotent prepare:** a claim in `PrepareCompleted` state returns its checkpointed devices without re-preparing (also when `HAMiCoreSupport` is enabled).
    *   **HAMiCore-specific prepare behavior:** When `HAMiCoreSupport` is enabled, rollback before re-prepare is skipped. Explicit Unprepare of a partially prepared HAMi-Core claim cleans up claim-owned cache directories.
    *   Manages sub-managers, each activated by a feature gate:
        *   `HAMiCoreManager` — HAMi-Core GPU virtualization (`featuregates.HAMiCoreSupport`).
        *   `TimeSlicingManager` — CUDA time-slicing (`featuregates.TimeSlicingSettings`).
        *   `MpsManager` — NVIDIA MPS daemon lifecycle (`featuregates.MPSSupport`).
        *   `VfioPciManager` — vfio-pci driver binding for GPU passthrough (`featuregates.PassthroughSupport`).
    *   Warms up the CDI device spec cache at startup for all discovered full GPUs.
    *   Implements `DestroyUnknownMIGDevices` — tears down orphaned MIG devices at startup when `featuregates.DynamicMIG` is enabled, using the checkpoint as the authoritative source of truth.
    *   Delegates MIG device creation/deletion to `deviceLib` (`createMigDevice`, `deleteMigDevice`).
    *   Exposes `UpdateDeviceHealthStatus` for the Driver Agent to update per-device health without a full re-enumerate.

### 3. HAMi Core Manager (Enforcement Agent)
**Source:** `cmd/hami-kubelet-plugin/hami_core.go`
*   **Role:** Implements GPU virtualization and soft resource-limit enforcement using the HAMi-Core library.
*   **Responsibilities:**
    *   Wraps a physical `GpuInfo` into a `HAMiGpuInfo` device (`wrapHAMiCoreGpu`), which exposes `cores` and `memory` as partitionable `CapacityRequestPolicy` fields with step/min/max constraints.
    *   Implements `GetCDIContainerEdits` to produce `CDI ContainerEdits` for a prepared claim:
        *   Resolves direct and template-generated ResourceClaims to Pod-local aliases and validates the reserving Pod UID.
        *   Resolves the reserving Pod through the informer cache, falling back to a context-aware live Pod GET on NotFound. Validates the Pod UID and assigned node before mapping direct/template claims to regular/init containers. Resolution failures propagate to preparation so kubelet can retry; no `<claimUID>_unknown` cache fallback is created.
        *   Adds `hami.io/vgpu-node=<nodeName>` for compatibility with upstream vGPUmonitor's legacy metric selector. Uses a live UID/node check and a resourceVersion/UID-guarded metadata patch; preserves unrelated labels and refuses conflicting node labels. The method accepts the prepare context and returns errors; resolution and label failures propagate to preparation before cache/CDI changes.
        *   Creates `/usr/local/vgpu/containers/<podUID>_<containerName>/<claimUID>.cache` (in-container path), with host CDI sources under `<hostHookPath>/vgpu/containers/`.
        *   Writes a `.claim-<claimUID>` ownership marker during preparation; the `.cache` file itself is created only by HAMi-Core on CUDA initialization. The marker is not a monitor cache and survives driver restart. Cache-directory setup or marker-write errors fail preparation.
        *   Mounts `<hostHookPath>/vgpu/libvgpu.so` on the host to `/usr/local/vgpu/libvgpu.so` in the container, and `<hostHookPath>/vgpu/ld.so.preload` to `/etc/ld.so.preload` (both read-only).
        *   `hostHookPath` defaults to `/usr/local` and can be overridden via `HAMI_HOST_HOOK_PATH` (Helm: `driver.hostHookPath`); the in-container path is fixed because the baked-in `ld.so.preload` refers to it.
        *   Mounts the claim cache directory and `/tmp/vgpulock` as read-write bind mounts.
        *   Injects per-device environment variables: `CUDA_DEVICE_SM_LIMIT_<idx>`, `CUDA_DEVICE_MEMORY_LIMIT_<idx>`, and `CUDA_DEVICE_MEMORY_SHARED_CACHE`.
        *   Reads actual consumed capacity (`cores`, `memory`) from `result.ConsumedCapacity` in the claim status.
    *   Implements `Unprepare` — removes all cache directories identified by the claim's ownership marker, or its `.cache` file for older preparations. Cleanup does not require CUDA initialization or a live Pod; directories with neither ownership evidence are left untouched. Ownership inspection/deletion errors propagate to retain retryable cleanup state.
        *   Also removes the exact pre-upgrade `vgpu/claims/<claimUID>/` path through the container-visible hook root, even without `containers/`. Legacy caches are retained during startup, checkpoint migration, idempotent Prepare and shutdown. Delete only on claim release/abandoned preparation through Unprepare, not on a Pod API phase check or a global migration sweep; kubelet orders normal Unprepare after containers stop. Invalid path-like claim UIDs and cleanup failures return errors without discarding checkpoint state.
        *   Retains the Pod's node label until Pod deletion, because another claim/container in the Pod may still need monitoring. HAMi-Core preparation requires `get` and `patch` access to Pods even if the optional monitor sidecar is disabled; custom RBAC must grant these permissions.
    *   Implements `GetCgroupMemoryLimitEdits`, used instead of `GetCDIContainerEdits` when `featuregates.CgroupMemoryLimits` is enabled: it injects only `NVIDIA_GPU_MEMORY_LIMIT=<MiB>` and `NVIDIA_GPU_MEMORY_REQUEST=0`, with no HAMi-Core mounts, cache directory or Pod label. It rejects a claim whose containers set `NVIDIA_GPU_MEMORY_*` variables themselves, directly or through a matching `envFrom` prefix, because runtimes built with CDI v1.1.0 or older (such as containerd before 2.4) append the CDI value after the container's environment and the hook applies the first value. On those runtimes, a value from the image `ENV` or from an `envFrom` source without a prefix still overrides the limit, because prepare cannot see either. The `apply-cuda-memory-limits` hook that nvcdi adds to each GPU device spec applies the limit to the container's cgroup. All GPUs of the claim must have the same memory limit, because the hook applies one value per container.
    *   Defines `HAMiGpuDeviceType` (`hami-gpu`) constant and `PreparedHAMiGpu` type for tracking prepared HAMi-Core allocations.
    *   `Stop` closes the Pod informer stop channel once, then calls the informer factory's `Shutdown` to await worker/event-handler termination. Repeated or concurrent calls wait for the same shutdown; managers without an informer are safe to stop.
    *   Startup waits up to 30 seconds for the Pod informer cache to sync. Timeout is best-effort: the informer keeps retrying and preparation can use live Pod lookups. Process-context cancellation stops and joins the informer and aborts startup; live lookup and labeling errors still fail preparation.
*   **Constraints:**
    *   HAMi-Core ResourceClaims require a 1:1 claim/container binding: one claim may serve only one container in one Pod, and each container may reference at most one HAMi-Core claim. Sharing across Pods, regular containers, or init containers is unsupported. These rules apply to direct and template-generated claims. Different containers may use separate HAMi-Core claims; unrelated device-type claims and multiple GPU devices within one HAMi-Core claim are allowed. Sharing a physical GPU through separate claims remains supported.
    *   These workload restrictions are not fully enforced by the current driver. `resolveClaimToPod` selects the first reservation, alias and matching container; completed claims return their checkpointed devices without revalidating consumers. Do not describe successful Prepare as validation of a unique consumer. Future rejection checks must precede Pod labeling and cache/CDI side effects, cover the completed-claim path, and include webhook validation for later consumers that may reuse a prepared claim without another Prepare RPC. See [ResourceClaim limitations](README.md#resourceclaim-limitations).
    *   `featuregates.HAMiCoreSupport` is mutually exclusive with `TimeSlicingSettings`, `MPSSupport`, `PassthroughSupport`, `DynamicMIG`, and `ComputeDomainCliques`.
    *   `SDD Interface:` Must support mapping arbitrary capacity requests to specific vendor-neutral CDI specifications.

### 4. Hardware Interface Agent (Device Lib)
**Source:** `cmd/hami-kubelet-plugin/nvlib.go`
*   **Role:** Low-level abstraction for NVIDIA hardware and driver libraries.
*   **Responsibilities:**
    *   Constructs a `deviceLib` struct that wraps `nvml.Interface`, `nvdev.Interface`, and `nvpci.Interface`.
    *   Enumerates all possible devices (`enumerateAllPossibleDevices`), returning both the flat `AllocatableDevices` map and the `PerGPUMinorAllocatableDevices` grouped map.
    *   Extracts hardware metadata: UUIDs, minor numbers, PCIe Bus IDs, memory size, driver versions, MIG profiles, addressing mode.
    *   Manages a **long-lived NVML session** when `featuregates.DynamicMIG` is enabled (initialized in `newDeviceLib`, shut down via `alwaysShutdown`).
    *   Provides MIG device lifecycle operations: `createMigDevice`, `deleteMigDevice`, `FindMigDevBySpec`, `obliterateStaleMIGDevices`.
    *   Discovers VFIO devices (`discoverVfioDevice`) and GPU-by-PCIe-bus-ID (`discoverGPUByPCIBusID`) for the passthrough flow.
    *   Wraps physical GPUs as HAMi-Core devices via `wrapHAMiCoreGpu` (defined in `hami_core.go`).
    *   Receives a resolved `deviceMemoryBytes` fallback from startup configuration. With `HAMiCoreSupport` enabled and a positive budget, `GetMemoryInfo` returning `ERROR_NOT_SUPPORTED` uses the budget on a non-MIG GPU and skips a MIG-enabled GPU. A zero budget keeps this NVML error fatal. Other NVML errors and discovery with HAMi-Core disabled retain the inherited semantics.
    *   Startup configuration (`device_memory_config.go`) fetches this Node once with a 30-second timeout. A present `hami.io/default-device-memory` annotation sets the budget, including `0` to disable fallback. A missing annotation or failed Node lookup uses the global default from `PRE_CONFIGURED_DEVICE_MEMORY` (Helm `driver.preConfiguredDeviceMemory`). Budgets use Kubernetes Quantity and round up to 1 MiB with overflow checks and startup diagnostics. The driver skips this configuration when HAMi-Core is disabled.
    *   Maintains internal lookup maps for hot-path operations: `gpuInfosByUUID`, `gpuUUIDbyMinor`, `devhandleByUUID`.

### 5. VFIO-PCI Manager (Passthrough Agent)
**Source:** `cmd/hami-kubelet-plugin/vfio-device.go`
*   **Role:** Manages GPU passthrough by binding/unbinding GPUs between the `nvidia` and `vfio-pci` kernel drivers.
*   **Responsibilities:**
    *   Validates passthrough prerequisites at startup: checks that the `vfio_pci` kernel module is loaded and IOMMU is enabled (`ValidatePassthroughSupport`).
    *   `Configure` — moves a GPU from the `nvidia` driver to `vfio-pci` by: waiting for GPU to be free, verifying no SR-IOV VFs are active, then calling the `unbind_from_driver.sh` / `bind_to_driver.sh` scripts.
    *   `Unconfigure` — rebinds the GPU back to the `nvidia` driver.
    *   Generates CDI `ContainerEdits` that expose the VFIO device node (`/dev/vfio/<iommu_group>`) and suppress `NVIDIA_VISIBLE_DEVICES` via `GetVfioCDIContainerEdits` / `GetVfioCommonCDIContainerEdits`.
    *   Uses per-PCIe-Bus-ID mutex (`perGpuLock`) to ensure concurrent configure/unconfigure operations for the same GPU do not interleave.
*   **Constraints:** Activated only when `featuregates.PassthroughSupport` is enabled. Mutually exclusive with `DynamicMIG`, `MPSSupport`, and `HAMiCoreSupport`.

### 6. Checkpoint Cleanup Manager
**Source:** `cmd/hami-kubelet-plugin/cleanup.go`
*   **Role:** Background reconciler that garbage-collects stale checkpoint entries for claims that no longer exist in the Kubernetes API.
*   **Responsibilities:**
    *   Runs a periodic cleanup loop (interval: `ResourceClaimCleanupInterval` = 10 min) that cross-references checkpoint entries against the live Kubernetes `ResourceClaim` API.
    *   For each stale checkpoint entry (claim not found in the API), invokes the driver's `nodeUnprepareResource` callback to perform a full, ordered unprepare.
    *   Exposes a `queue` channel so that other code paths can trigger an out-of-band cleanup immediately (e.g., after an `Unprepare` call).
*   **Constraints:** Holds a reference to `DeviceState` and the DRA `draclient.Client`. Must be started after the checkpoint is initialized and stopped cleanly before process exit.

### 7. Device Health Monitor
**Source:** `cmd/hami-kubelet-plugin/device_health.go`
*   **Role:** Detects GPU hardware faults in real time using NVML XID events.
*   **Responsibilities:**
    *   Subscribes to the NVML event set for all allocatable GPUs and MIG devices.
    *   Maps incoming NVML events to `AllocatableDevice` objects via a `devicePlacementMap` (keyed by `<parentUUID, GI, CI>`).
    *   Publishes unhealthy devices to the `Unhealthy() <-chan *AllocatableDevice` channel consumed by the Driver Agent.
    *   Filters known benign XIDs via a configurable skip-list (`additionalXidsToIgnore` flag).
*   **Constraints:** Activated only when `featuregates.NVMLDeviceHealthCheck` is enabled. Mutually exclusive with `DynamicMIG`.

### 8. MIG Management (Dynamic MIG)
**Source:** `cmd/hami-kubelet-plugin/mig.go`
*   **Role:** Provides data types and utilities for Dynamic MIG (Multi-Instance GPU) device lifecycle management.
*   **Responsibilities:**
    *   Defines `MigSpecTuple` — an abstract 3-tuple `(ParentMinor, ProfileID, PlacementStart)` that precisely identifies a desired MIG configuration without requiring a live device or UUID.
    *   Defines `MigLiveTuple` — the concrete counterpart, adding `MigUUID` and `ParentUUID` once the MIG device has been created.
    *   Provides `NewMigSpecTupleFromCanonicalName` for parsing canonical device names (e.g., `gpu-1-mig-2g47gb-14-0`) back into `MigSpecTuple`.
*   **Constraints:** Used exclusively within the `DynamicMIG` feature gate code paths.

### 9. HAMi Core Monitor (Metrics & QoS Agent)
**Source:** GitHub workflows default to extracting vGPUMonitor from HAMi v2.11.1, pinned by its multi-platform image digest (`HAMI_VGPUMONITOR_SOURCE=image` and `HAMI_VGPUMONITOR_IMAGE`). Local builds default to upstream HAMi `master` (`HAMI_VGPUMONITOR_SOURCE=source`, configurable `HAMI_VGPUMONITOR_REPO` and `HAMI_VGPUMONITOR_REF` for fork development). Workflows retain explicit source-mode overrides.
*   **Role:** Exports Prometheus GPU metrics and performs soft-QoS feedback for HAMi-Core virtualized workloads.
*   **Responsibilities:**
    *   Scans `<hostHookPath>/vgpu/containers/<podUID>_<containerName>/` for `.cache` files created by `libvgpu.so`.
    *   Auto-detects v0 (`1197897` byte) and v1 (`majorVersion == 1`) cache formats, providing backward compatibility.
    *   Emits per-container vGPU metrics with pod-aware labels.
    *   Emits host-level GPU metrics (`hami_host_gpu_memory_used_bytes`, `hami_host_gpu_utilization_ratio`) via NVML.
    *   Applies soft-QoS feedback (`recentKernel`/`utilizationSwitch`) by reading/writing the mmaped shared-region.
    *   Serves metrics on `:9394/metrics`.
*   **Constraints (DRA integration):**
    *   Runs as a DaemonSet sidecar in the kubelet plugin pod.
    *   There is no `DRA_MODE` switch. The shared scanner leaves cache-directory cleanup to the DRA driver. Do not assume MIG collection or lock setup is disabled.
    *   Requires `HOOK_PATH` and `NODE_NAME` environment variables.
    *   Requires `host-vgpu` and `host-tmp` volume mounts for cache access.
    *   Matches HAMi's NVIDIA runtime deployment model: the node's default NVIDIA Container Runtime injects NVML using `NVIDIA_VISIBLE_DEVICES=all` and `NVIDIA_DRIVER_CAPABILITIES=utility`. The monitor runs directly, without a `driver-root` mount or library-preload wrapper. The driver's own explicit driver-root loading remains unchanged.

---

## Part 3: Feature Gate Registry
**Source:** `pkg/featuregates/featuregates.go`

Feature gates are controlled at runtime via the `--feature-gates` CLI flag. They use the standard Kubernetes `featuregate.MutableVersionedFeatureGate` mechanism.

> **Implementation note:** The global feature gate registry is exposed through a lazily-initialized singleton accessor `FeatureGates()` (thread-safe via `sync.Once`). Code must call `featuregates.Enabled(...)` or `featuregates.FeatureGates()` rather than accessing a top-level variable directly. The `ValidateFeatureGates()` function enforces all mutual-exclusion and dependency rules at process startup.

| Feature Gate              | Stage | Default | Description |
|---------------------------|-------|---------|-------------|
| `HAMiCoreSupport`         | Alpha | **true** | Mount HAMi-Core `libvgpu.so` into containers; enables soft GPU core/memory limits. |
| `TimeSlicingSettings`     | Alpha | false | Allow per-claim CUDA time-slicing configuration. |
| `MPSSupport`              | Alpha | false | Lifecycle management for NVIDIA MPS control daemons. |
| `IMEXDaemonsWithDNSNames` | Beta  | true  | Use DNS names instead of raw IPs for IMEX daemons. |
| `PassthroughSupport`      | Alpha | false | Bind/unbind GPUs to `vfio-pci` for VM/container passthrough. |
| `DynamicMIG`              | Alpha | false | Dynamic on-demand MIG device creation and teardown. |
| `NVMLDeviceHealthCheck`   | Alpha | false | Real-time GPU health monitoring via NVML XID events. |
| `ComputeDomainCliques`    | Beta  | false | Use `ComputeDomainClique` CRDs for NVLink fabric topology. |
| `CrashOnNVLinkFabricErrors` | Beta | true | Crash instead of fallback on NVLink fabric initialization errors. |
| `CgroupMemoryLimits`      | Alpha | false | Limit HAMi device memory through the NVIDIA driver's cgroup support instead of HAMi-Core. |

**Mutual exclusion rules enforced at startup (`ValidateFeatureGates`):**
*   `HAMiCoreSupport` ⊕ `TimeSlicingSettings`, `MPSSupport`, `PassthroughSupport`, `DynamicMIG`, `ComputeDomainCliques`
*   `DynamicMIG` ⊕ `PassthroughSupport`, `NVMLDeviceHealthCheck`, `MPSSupport`
*   `ComputeDomainCliques` requires `IMEXDaemonsWithDNSNames`
*   `CgroupMemoryLimits` requires `HAMiCoreSupport`

---

## Part 4: Interaction & Workflow Standards

### SDD Development Cycle
1.  **Specification:** Update this document if a new component (Agent) is introduced or an interface changes.
2.  **Plan:** Describe how agents will interact to fulfill a feature (e.g., how `Driver` calls `HAMiCoreManager` to inject resource limits into CDI edits).
3.  **Implement:** Code changes must match the agent's defined scope in Part 2.
4.  **Verify:** Run `hack/ci/mock-nvml/e2e-test.sh` (BATS suite in `tests/bats/` on kind + Mokka, no GPU needed; see `tests/bats/README.md`) for end-to-end validation of agent coordination. Use `demo/yaml/` on a real GPU for what Mokka cannot cover, such as CUDA-level limit enforcement.

### Commit Guidelines
*   Messages should be concise and explain the "why".
*   Use `gh` CLI for PR management.
*   Never use `git push --force` or history-rewriting commands unless explicitly requested.

---

## Part 5: Build & Deployment Specification

This section details how the agents are packaged and delivered.

### 1. Project Versioning
**Source:** `versions.mk`

| Variable | Value | Purpose |
|---|---|---|
| `VERSION` | `v0.1.1` | HAMi DRA driver release version. |
| `NVVERSION` | `25.12.0` | Upstream `k8s-dra-driver-gpu` version this project is based on. |
| `REGISTRY` | `projecthami` | Default container registry. |
| `GOLANG_VERSION` | (from `hack/golang-version.sh`) | Go compiler version for the build stage. |

### 2. Container Image Structure
The project produces a single distroless-based container image that bundles all necessary agents and libraries.

**Source:** `deploy/container/Dockerfile`

*   **Base Image:** `nvcr.io/nvidia/distroless/cc:v4.0.1-dev` (Minimalist, secure).
*   **Build Stages:**
    1.  `hami-core-build`: Uses HAMi v2.11.1's digest-pinned `nvidia/cuda:13.4.3-cudnn-devel-ubi8` to compile `libvgpu.so` from `lib/hami-core/` via `build.sh`. Also stages `ld.so.preload` and `vgpu-init.sh`. Runs on the target platform (emulated in multi-arch builds) because `build.sh` uses the native compiler. It copies only `lib/hami-core/` and `lib/nvidia/`, so other changes reuse its cache.
    2.  `build`: Uses `nvcr.io/nvidia/base/ubuntu:jammy-20251013` to compile the `hami-kubelet-plugin` Go binary via `make cmds`. Supports cross-compilation for `amd64`/`arm64`.
    3.  `bash`: Pulls a pre-built static `bash` binary from `ghcr.io/nvidia/k8s-dra-driver-gpu:v25.12.0-dev-839e966a` (avoids slow/fragile cross-compiled bash builds).
    4.  `toolkit`: Extracts `nvidia-cdi-hook` from `${TOOLKIT_CONTAINER_IMAGE}`.
    5.  `vgpumonitor-source` / `vgpumonitor-image`: Builds HAMi's monitor from the selected Git repository and ref with target-architecture CGO, or extracts it from a verified release image. The driver and monitor source builds share a `go-toolchain` stage; monitor compilation does not depend on driver source. The `vgpumonitor` stage selects the configured mode; source mode defaults to upstream `master`.
    6.  `vgpumonitor-smoke` (distroless): Copies the selected monitor binary and runs `vGPUmonitor version` independently of driver/HAMi-Core compilation.
    7.  `image`: Inherits the smoke stage and its verified monitor binary, assembles the remaining artifacts, and smoke-tests the driver and bash versions.
    8.  `verify-arch`: Fails if any ELF file in `image` does not match `TARGETARCH` (`hack/verify-elf-arch.sh`). The default target depends on it, so every default build runs the check; `--target image` skips it. PR CI builds the default target for amd64 and arm64, with QEMU for arm64.

### 3. Key Artifacts in Image

| Path in Image | Source Stage | Purpose |
|---|---|---|
| `/usr/bin/hami-kubelet-plugin` | `build` | Main Driver Agent binary. |
| `/usr/bin/vGPUmonitor` | HAMi source build (local default) or verified release image (CI default) | GPU monitor and Prometheus metrics exporter for HAMi-Core. |
| `/usr/local/lib/hami/libvgpu.so` | `hami-core-build` | Enforcement library injected into containers. |
| `/usr/local/lib/hami/ld.so.preload` | `hami-core-build` | Preload config that activates `libvgpu.so` in containers. |
| `/usr/bin/vgpu-init.sh` | `hami-core-build` | Node-level initialization script for vGPU. |
| `/usr/bin/nvidia-cdi-hook` | `toolkit` | Helper hook for NVIDIA CDI device setup. |
| `/usr/bin/kubelet-plugin-prestart.sh` | host (`hack/`) | Pre-start script executed before the plugin binary. |
| `/usr/bin/bind_to_driver.sh` | `build` (from `scripts/`) | Binds a PCI device to a target kernel driver (used by `VfioPciManager`). |
| `/usr/bin/unbind_from_driver.sh` | `build` (from `scripts/`) | Unbinds a PCI device from its current kernel driver (used by `VfioPciManager`). |
| `/bin/bash` | `bash` | Statically linked bash for executing shell scripts in the distroless environment. |

### Helm Chart Deployment
The project also provides a Helm chart under `chart/hami-dra-driver/` for cluster installation. The Release Image workflow publishes it, versioned by the release tag, to `oci://registry-1.docker.io/projecthami/hami-dra-driver`.

```bash
# Install via Helm (example)
helm install hami-dra-driver ./chart/hami-dra-driver \
  --namespace hami-system --create-namespace \
  --set image.repository=projecthami/hami-kubelet-plugin \
  --set image.tag=v0.1.1
```

Key templates:
- `daemonset.yaml` — Deploys the kubelet plugin DaemonSet; conditionally injects the `vGPUmonitor` sidecar when `monitor.enabled=true`.
- `rbac-kubeletplugin.yaml.yaml` — RBAC including granular DRA status authorization rules.
- `deviceclass-hami-gpu.yaml` — The `DeviceClass` for `hami-core-gpu.project-hami.io`.
- `validation.yaml` — Helm validation hooks.

The `monitor.enabled` value (default `false`) controls whether the metrics sidecar is rendered. When enabled, the sidecar mounts `host-vgpu` and `host-tmp` and exposes port `9394`. The kubelet plugin itself does not expose metrics directly — the monitor container handles all metric scraping.

### 4. Build Commands
The build is orchestrated via `Makefile` (top-level) and `deploy/container/Makefile` (image builds).

```bash
# Build Go binaries only (local)
make cmds

# Build and run tests
make test

# Build the container image (single-platform, local arch)
make image
# or equivalently:
make -f deploy/container/Makefile build

# Multi-arch build (amd64 + arm64), push to registry
make -f deploy/container/Makefile build BUILD_MULTI_ARCH_IMAGES=true PUSH_ON_BUILD=true
```

**Key Build Arguments (passed to `docker buildx`):**

| Argument | Source | Purpose |
|---|---|---|
| `GOLANG_VERSION` | `hack/golang-version.sh` | Go compiler version. |
| `TOOLKIT_CONTAINER_IMAGE` | `hack/toolkit-container-image.sh` | Source image for `nvidia-cdi-hook`. |
| `HAMI_CORE_BUILD_IMAGE` | `versions.mk` | CUDA image used to compile `libvgpu.so`. |
| `HAMI_VGPUMONITOR_SOURCE` | `versions.mk` / workflow env | `source` (local default) or `image` (GitHub workflow default); selects monitor packaging mode. |
| `HAMI_VGPUMONITOR_REPO` | `versions.mk` | HAMi Git repository URL; defaults to `https://github.com/Project-HAMi/HAMi.git`. Source mode can select a fork. |
| `HAMI_VGPUMONITOR_REF` | `versions.mk` | HAMi source branch/tag/commit; defaults to upstream `master`. |
| `HAMI_VGPUMONITOR_IMAGE` | `versions.mk` / workflow env | Source image in image mode; workflows default to HAMi v2.11.1 pinned by multi-platform index digest. |
| `HAMI_VGPUMONITOR_RELEASE_IMAGE` | `versions.mk` | Shared, digest-pinned release-image default read by all GitHub workflow argument-loading steps. |
| `VERSION` | `versions.mk` | Embedded in the binary at link time. |
| `GIT_COMMIT` | `git describe` | Embedded in the binary at link time. |

---

## Part 6: Recent Updates

| Commit | Message | Key Impact |
|--------|---------|------------|
| `5f92650` | fix: missing granular DRA status authorization RBAC rules | Helm chart RBAC now includes granular DRA status authorization. |
| `d6aa6b6` | feat: upgrade hami-core for vLLM issues | Bumped `lib/hami-core` submodule to fix vLLM compatibility issues. |
| `0d0d90a` | feat: Support install with helm chart | Added `chart/hami-dra-driver/` for Helm-based cluster deployment. |
| `a2ad09e` | fix: inject failed for hami-gpu | Prepare logic bypasses overlap validation and partial-rollback when `HAMiCoreSupport` is enabled; completed claims are non-idempotent. |
| `6841f23` | fix: invalide featuregates | `pkg/flags/` package extracted for reusable CLI flags (`FeatureGateConfig`, `LoggingConfig`, `KubeClientConfig`); `ComputeDomainCliques` default changed to `false`. |
| `HEAD` | feat: add vGPUmonitor DRA support | Replaced `cmd/hami-core-monitor/` with upstream `vGPUmonitor`. DRA driver creates `<podUID>_<containerName>/<claimUID>.cache` layout. `HAMI_VGPUMONITOR_IMAGE` build-arg is configurable. |
