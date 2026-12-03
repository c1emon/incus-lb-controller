# Tasks

## 1. Release workflow

- [x] 1.1 Add a GitHub Actions workflow for stable version tags. Check the tag filter with `v1.2.3` and a non-release tag, provision the envtest assets and run `./hack/test-envtest.sh` against the checked-out revision.
- [x] 1.2 Configure Buildx to publish the existing Dockerfile as one versioned GHCR image after tests pass. Validate the workflow syntax, the dependency on successful tests, both target platforms and the publishing job's package permissions.

## 2. Installation instructions

- [x] 2.1 Update the README quick start to use the matching repository tag, published image, registry access prerequisites, scope-specific configuration, Incus TLS Secret and rollout check. Move local build instructions to the development section. Follow the documented edits in a disposable checkout and render both directories with `kubectl kustomize` to confirm their image reference and scope.

## Workflow follow-up

- At the first maintainer-initiated release, inspect the remote image index for both supported architectures. Follow the quick start on one node without a cached controller image and confirm the rollout reaches Ready.

On 2026-12-04, the v0.1.1 release passed envtest and published an OCI index with linux/amd64 and linux/arm64 manifests. The index digest was `sha256:3f5a100d7931038cc8d9daccbae1260dd2fa59d20ff3aaa18f9556549891216d`. [GitHub Actions run](https://github.com/c1emon/incus-lb-controller/actions/runs/47152684383)

Using the restricted manifests from v0.1.1, sea-worker-02 (linux/amd64) pulled the image in 7.496 seconds. The single replica reached Ready with zero restarts, reported the published index digest and acquired the leader Lease. The temporary deployment, RBAC, namespaces, Incus trust entry and relay were removed after the check.
