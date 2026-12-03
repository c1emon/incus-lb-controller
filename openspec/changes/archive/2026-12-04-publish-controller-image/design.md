# Design

## Context

The existing Dockerfile builds a static Go executable. Both Kustomize installation scopes include the manager Deployment, which currently references `incus-lb-controller:dev`. The envtest script runs the full Go race suite and requires matching Kubernetes test binaries.

## Goals / Non-Goals

Ship a tagged image and keep site-specific configuration in the operator's checkout. Standalone release manifests and changes to the controller runtime are outside this milestone.

## Decisions

- Use a tag-triggered workflow with a stable-version check. Run `./hack/test-envtest.sh` on the tag's commit with the required envtest assets. Make publication depend on that job succeeding.
- Build the existing Dockerfile for both platforms with Buildx and push a single tagged index to the lowercase GHCR repository path. Use the workflow token with package write access only in the publishing job. This avoids maintaining registry credentials or separate architecture tags.
- Document the image override in the shared manager Deployment of the checked-out release. Both installation scopes consume it, so the same edit works with their existing configuration and RBAC instructions.
- Document registry access as an installation prerequisite. If the package is private, the node needs pull credentials distinct from the Incus TLS Secret.

## Risks / Trade-offs

- A successful build for one architecture could hide a missing second platform. Inspect the published index for both required platform entries.
- Rendering the local manifests verifies the image reference and wiring. Pulling and starting the published image requires an actual release and an eligible node.

## Migration Plan

Introduce the workflow and README together. On the first intended release, check the published index and follow the README on one supported node without a cached image. Operators can continue using the existing local build procedure during development.
