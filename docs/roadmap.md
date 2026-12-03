# Roadmap

Today, each controller deployment watches one application namespace and manages explicitly requested VIPs on one Incus OVN network. The next milestone is to let several namespaces share that deployment. The [current specification](../openspec/specs/incus-service-load-balancing/spec.md) describes shipped behavior.

## Next milestone

1. **Share one OVN network across namespaces.** Let an administrator select the namespaces a controller may manage. Extend watches, RBAC, ownership checks and cleanup to that scope. Existing single-namespace configurations should keep their behavior. Verify that same-named Services in two namespaces can publish different VIPs, that only one Service can acquire a contested VIP, and that deleting either Service preserves the other's load balancer.
2. **Expose controller metrics.** This can ship alongside namespace support. Surface reconciliation failures, Incus API errors, address families without eligible backends and pending cleanup. Operators should be able to tell when a controller cannot apply a change and when a configured listener lacks backends.

### Release and installation

Image distribution can ship independently of multi-namespace support. When a maintainer pushes a release tag such as `v1.2.3`, a GitHub Actions workflow should test that revision and publish a single multi-platform image to GitHub Container Registry (GHCR) for `linux/amd64` and `linux/arm64`. Attach a deployment manifest to the corresponding GitHub Release that references the published image by digest.

Make the release installation the default README path. An operator should be able to supply the Incus configuration and TLS Secret, apply the release manifests, and see the controller become Ready on a node that has never cached the image. Keep local image builds in the development instructions.

## When a second OVN network is needed

Let each Service use one OVN network from those its namespace is authorized to use. Before implementation, verify that the controller can identify an eligible node address for the second network and that the network can reach its NodePort. Persist the selected Incus project and network with the VIP binding. After a namespace default changes or the controller restarts, verify that updates and deletion of an existing Service still reach its original load balancer.

## Demand-driven features

- **Automatic VIP allocation.** Add network-scoped pools when application teams need self-service allocation. Preserve explicit VIP requests. Verify exclusive allocation under concurrent requests, stable assignments across restarts and reuse after cleanup.
- **Source CIDR restrictions.** Prioritize `loadBalancerSourceRanges` when a workload requires per-Service access control. First identify where the original client address is visible and the policy can be enforced. Verify allowed and denied traffic for each supported address family before relying on the feature.

## Operational boundary

End-to-end VIP probes belong in workload monitoring or [field acceptance tests](validation.md). A probe measures reachability from its own source, which can be affected by upstream routing and firewall policy. Namespace and network support can proceed independently of those probes. Revisit automatic backend removal only if an observed failure identifies a specific unhealthy path and the component responsible for withdrawing and restoring that backend.
