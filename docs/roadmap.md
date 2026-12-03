# Roadmap

One controller deployment can serve selected application namespaces or the entire Kubernetes cluster on one Incus OVN network. All watched Services share the configured VIP ranges.

## Next milestone

**Expose controller metrics.** Surface reconciliation failures, Incus API errors, address families without eligible backends and pending cleanup. Operators should be able to tell when a controller cannot apply a change and when a configured listener lacks backends.

### Release and installation

When a maintainer pushes a release tag such as `v1.2.3`, a GitHub Actions workflow should test that revision and publish a single multi-platform image to GitHub Container Registry (GHCR) for `linux/amd64` and `linux/arm64`. Attach a deployment manifest to the corresponding GitHub Release that references the published image by digest.

Make the release installation the default README path. An operator should be able to supply the Incus configuration and TLS Secret, apply the release manifests, and see the controller become Ready on a node that has never cached the image. Keep local image builds in the development instructions.

## When a second OVN network is needed

1. **Multiple networks within one Incus cluster.** When a workload needs a second network, start by letting each Service select one OVN network authorized for its namespace. The networks can belong to the same or different Incus projects. First verify that the second network has an eligible node InternalIP in its subnet and can reach the Service's NodePort at that address. Persist the selected project and network with the VIP binding so that updates and deletion reach the original load balancer after a restart or a change of namespace defaults.
2. **Networks across Incus clusters.** Consider this when one Kubernetes cluster needs ingress through a second Incus cluster. Each target also needs an Incus cluster identity, API endpoint and credentials. Preserve the cluster identity with the project and network so cleanup retries reach the owning cluster even if another cluster has an identically named project and network. Verify backend reachability for each target.

**Publishing one Service to several targets** is a separate decision at either level. Defer it until a workload needs simultaneous ingress through multiple networks. If one target succeeds while another fails, the controller must track publication per target, report which VIPs are ready, and retry the failed target independently. Deletion must retain enough state to finish cleanup on an unavailable target after it recovers.

## Demand-driven features

- **Automatic VIP allocation.** Add network-scoped pools when application teams need self-service allocation. Preserve explicit VIP requests. Verify exclusive allocation under concurrent requests, stable assignments across restarts and reuse after cleanup.
- **Source CIDR restrictions.** Prioritize `loadBalancerSourceRanges` when a workload requires per-Service access control. First identify where the original client address is visible and the policy can be enforced. Verify allowed and denied traffic for each supported address family before relying on the feature.

## Operational boundary

End-to-end VIP probes belong in workload monitoring or [field acceptance tests](validation.md). A probe measures reachability from its own source, which can be affected by upstream routing and firewall policy. Namespace and network support can proceed independently of those probes. Revisit automatic backend removal only if an observed failure identifies a specific unhealthy path and the component responsible for withdrawing and restoring that backend.
