# Copyright 2025 The HAMi Authors.
# 
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
# 
#     http://www.apache.org/licenses/LICENSE-2.0
# 
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

DRIVER_NAME := k8s-dra-driver
HELM_DRIVER_NAME := k8s-dra-driver
MODULE := github.com/Project-HAMi/$(DRIVER_NAME)

REGISTRY ?= projecthami

VERSION  ?= v0.2.1

# vVERSION represents the version with a guaranteed v-prefix
# Note: this is probably not consumed in our build chain.
# `VERSION` above is expected to have a `v` prefix, which is
# then automatically stripped in places that must not have it
# (e.g., in context of Helm).
vVERSION := v$(VERSION:v%=%)

# Match HAMi v2.11.1's NVIDIA_IMAGE and the Dockerfile default.
HAMI_CORE_BUILD_IMAGE=nvidia/cuda:13.4.3-cudnn-devel-ubi8@sha256:53d7fab8667b6524238d2ff5b03b4be788e7afd7c00e5cd15cc2af8f911d8010

# Local builds default to HAMi's development branch (master). Pin REF to a
# commit for reproducible source builds. GitHub workflows override these values
# to extract the monitor from a pinned HAMi v2.11.1 image by default.
HAMI_VGPUMONITOR_SOURCE ?= source
HAMI_VGPUMONITOR_REPO ?= https://github.com/Project-HAMi/HAMi.git
HAMI_VGPUMONITOR_REF ?= master
HAMI_VGPUMONITOR_IMAGE ?= scratch
# Shared release-image default for GitHub workflows; local source builds keep
# the independent SOURCE/REPO/REF/IMAGE overrides above.
HAMI_VGPUMONITOR_RELEASE_IMAGE := projecthami/hami:v2.11.1@sha256:b38b7dcb9d6009ff9aa737d23f4a7d5214adc76799c89e365d8b9970f3276093

GOLANG_VERSION := $(shell ./hack/golang-version.sh)
TOOLKIT_CONTAINER_IMAGE := $(shell ./hack/toolkit-container-image.sh)
BASH_STATIC_GIT_REF := 021f5f29f665c92ca16a369d9f27e288c3aed0c6

# These variables are only needed when building a local image
BUILDIMAGE_TAG ?= devel-go$(GOLANG_VERSION)
BUILDIMAGE ?=  $(DRIVER_NAME):$(BUILDIMAGE_TAG)

GIT_COMMIT ?= $(shell git describe --match="" --dirty --long --always --abbrev=40 2> /dev/null || echo "")
GIT_COMMIT_SHORT ?= $(shell git rev-parse --short=8 HEAD)

# Shape: v25.8.0-dev-f2eaddd6
VERSION_W_COMMIT = $(VERSION)-$(GIT_COMMIT_SHORT)

# Shape: 25.8.0-dev-f2eaddd6-chart (no leading v)
VERSION_GHCR_CHART ?= $(VERSION_W_COMMIT:v%=%)-chart

# NVVERSION is the sigs.k8s.io/dra-driver-nvidia-gpu release this project is based on.
NVVERSION := 0.5.1

print-%:
	@echo $($*)
