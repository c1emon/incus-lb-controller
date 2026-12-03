# controller-image-distribution Specification

## Purpose

Distribute tested controller versions that Kubernetes nodes can pull and run using the deployment files from the matching repository tag.

## Requirements

### Requirement: Versioned multi-platform image

For a pushed release tag of the form `vMAJOR.MINOR.PATCH` with numeric components, GitHub Actions SHALL test the tagged revision before publishing one GHCR image reference with that exact tag for both `linux/amd64` and `linux/arm64`.

#### Scenario: Successful release

- **WHEN** a maintainer pushes a release tag and the tagged revision passes the repository test suite
- **THEN** the versioned GHCR reference resolves to an image index containing runnable images built from that revision for both platforms

#### Scenario: Tests fail

- **WHEN** tests of the tagged revision fail
- **THEN** that workflow run does not publish or update the versioned GHCR reference

### Requirement: Install from a matching checkout

The README quick start SHALL describe installing the published image from the corresponding repository tag using either existing Kustomize scope, with the operator's Incus configuration and TLS Secret. Local image builds SHALL be documented in the development instructions.

#### Scenario: Operator installs a release on a fresh node

- **GIVEN** a supported node with access to GHCR, no cached controller image, and a correctly configured Kubernetes and Incus environment
- **WHEN** the operator follows the quick start, selects the scope, supplies the configuration and TLS Secret, sets the versioned image and applies the directory with `kubectl apply -k`
- **THEN** Kubernetes pulls the image for the node architecture and the controller becomes Ready
