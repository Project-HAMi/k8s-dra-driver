# HAMi DRA Driver

## Overview

DRA is a Kubernetes feature that lets you request and share resources among Pods, it provides a flexible way for requesting, configuring, and sharing specialized devices like GPUs. To learn more about DRA in general, good starting points are: [Kubernetes docs](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/), [Kubernetes blog](https://kubernetes.io/blog/2025/05/01/kubernetes-v1-33-dra-updates/).

The HAMi DRA Driver brings the support of DRA for [HAMi-Core](https://github.com/Project-HAMi/HAMi-core)(the in-container GPU resource controller), it might be the first open source DRA Driver for NVIDIA GPU with [DRA Consumable Capacity](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5075-dra-consumable-capacity) feature enabled.

## Installation

### Prerequisites

The list of prerequisites for running the DRA Driver for HAMi-Core is described below
- NVIDIA drivers >= 440
- nvidia-docker version > 2.0
- default runtime configured as nvidia for containerd/docker/cri-o container runtime
  - `accept-nvidia-visible-devices-as-volume-mounts` option should be set to `true` for NVIDIA Container Runtime
- Kubernetes version >= 1.34 with DRA Consumable Capacity feature enabled
- glibc >= 2.17 & glibc < 2.30
- kernel version >= 3.10


### Install with Helm

Each release publishes its chart next to its image. Pick a version from the
[releases](https://github.com/Project-HAMi/k8s-dra-driver/releases), without
the leading `v`:

```bash
helm install hami-dra-driver oci://registry-1.docker.io/projecthami/hami-dra-driver \
  --version <version> --namespace hami-dra-driver --create-namespace
```

The chart installs the image of its own release.

## ResourceClaim limitations

Sharing a HAMi-Core (`hami-gpu`) ResourceClaim across Pods or containers is
unsupported, including regular and init containers. Each container may use at
most one HAMi-Core claim. These restrictions also apply to template-generated
claims. Separate claims may still share physical GPU capacity.

If a container uses multiple HAMi-Core claims, including one generated for `nvidia.com/gpu`, the driver rejects them during preparation and kubelet reports `FailedPrepareDynamicResources`.
Request all GPUs for that container in one ResourceClaim.

With DRA extended resources, only one container per Pod (including init containers) may request `nvidia.com/gpu`.
If multiple containers request it, Kubernetes generates a single ResourceClaim for them.
The driver cannot prepare the shared claim, so the Pod cannot start.
To use GPUs in multiple containers, give each container its own explicit ResourceClaim instead.

## Demo

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
...
spec:
  devices:
    requests:
    - name: double-gpu-0-0
      exactly:
        ...
        capacity:
          requests:
            cores: 30
            memory: "4Gi"
    - name: double-gpu-0-1
      exactly:
        ...
        capacity:
          requests:
            cores: 60
            memory: "8Gi"
```
![img](./imgs/hard_limit.jpg)

Please refer to the [demo.md](demo/demo.md) for more information.

## vGPUMonitor

Enable the optional vGPUMonitor sidecar with Helm's `--set monitor.enabled=true`
(default: disabled). It exposes Prometheus metrics on port `9394` at `/metrics`
and requires NVIDIA Container Runtime library injection.

## Contributing

Contributions require a Developer Certificate of Origin (DCO, see [CONTRIBUTING.md](https://github.com/Project-HAMi/HAMi/blob/master/CONTRIBUTING.md).

## Support

Please open an issue on the GitHub project for questions and for reporting problems.
Your feedback is appreciated!
