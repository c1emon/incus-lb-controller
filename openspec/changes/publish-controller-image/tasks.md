# Tasks

## 1. Release workflow

- [x] 1.1 Add a GitHub Actions workflow for stable version tags. Check the tag filter with `v1.2.3` and a non-release tag, provision the envtest assets and run `./hack/test-envtest.sh` against the checked-out revision.
- [x] 1.2 Configure Buildx to publish the existing Dockerfile as one versioned GHCR image after tests pass. Validate the workflow syntax, the dependency on successful tests, both target platforms and the publishing job's package permissions.

## 2. Installation instructions

- [x] 2.1 Update the README quick start to use the matching repository tag, published image, registry access prerequisites, scope-specific configuration, Incus TLS Secret and rollout check. Move local build instructions to the development section. Follow the documented edits in a disposable checkout and render both directories with `kubectl kustomize` to confirm their image reference and scope.

## Workflow follow-up

- At the first maintainer-initiated release, inspect the remote image index for both supported architectures. Follow the quick start on one node without a cached controller image and confirm the rollout reaches Ready.
