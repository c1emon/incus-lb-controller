# Proposal

## Why

The quick start currently asks operators to build and distribute a development image. A versioned GHCR image lets a new node pull the tested controller directly.

## What Changes

- Publish one multi-platform controller image after the release tag passes the repository tests.
- Make the published image and matching repository checkout the default README installation path. Keep local builds in development instructions.

## Capabilities

### New Capabilities

- `controller-image-distribution` covers versioned image publication and installation with the repository deployment files.

### Modified Capabilities

## Impact

GitHub Actions will build the existing Dockerfile and publish to GHCR. The README will use the existing restricted and cluster-wide Kustomize directories. The image is the sole release deliverable for this milestone.
