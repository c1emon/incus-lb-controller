# Roadmap

One controller deployment can serve selected application namespaces or the entire Kubernetes cluster on one Incus OVN network. All watched Services share the configured VIP ranges.

## Completed milestones

### VIP reservations on main (unreleased)

`main` implements [per-family Service annotations](services.md) and the cluster-scoped [VIPReservationClaim protocol](vip-reservation.md). External NAT can keep a VIP reserved after a Service exits and explicitly release it once the gateway mapping is cleared.

[Single-node Incus OVN tests](vip-validation.md#隔离-incus-验收记录) covered reservation, contention and recovery. [Two M3 handoffs](vip-validation.md#m3-联验记录) verified that the replacement Service received the VIP only after release. These runs covered static IPv4 TCP DNAT on one gateway.

For `v0.3.0`, use the [tagged Service examples](https://github.com/c1emon/incus-lb-controller/blob/v0.3.0/docs/services.md). Read the [upgrade checklist](operations.md#升级前检查) before migrating. Replacing the image alone is unsafe.

### Service reconciliation in v0.3.0

The [`v0.3.0` image](https://github.com/c1emon/incus-lb-controller/releases/tag/v0.3.0) checks source restrictions in both the Service spec and the legacy annotation. It closes listeners for a removed address family while the VIP annotation catches up, recovers known VIPs after binding loss and checks Incus rule data before reporting a listener closed. See the [design](../openspec/changes/archive/2026-12-13-harden-service-reconciliation/design.md) and [field results](validation.md#2026-12-13-sea-调谐与恢复回归).

### Controller image publication

GitHub Actions tested `v0.1.1` and published a single GHCR image tag for `linux/amd64` and `linux/arm64`. On the sea cluster, an amd64 node pulled the image with an empty controller image cache, and the controller reached Ready using the restricted manifests from the same tag. [Release verification](../openspec/changes/archive/2026-12-04-publish-controller-image/tasks.md#workflow-follow-up)

## When a second OVN network is needed

1. **Multiple networks within one Incus cluster.** When a workload needs a second network, start by letting each Service select one OVN network authorized for its namespace. The networks can belong to the same or different Incus projects. First verify that the second network has an eligible node InternalIP in its subnet and can reach the Service's NodePort at that address. Persist the selected project and network with the VIP binding so that updates and deletion reach the original load balancer after a restart or a change of namespace defaults.
2. **Networks across Incus clusters.** Consider this when one Kubernetes cluster needs ingress through a second Incus cluster. Each target also needs an Incus cluster identity, API endpoint and credentials. Preserve the cluster identity with the project and network so cleanup retries reach the owning cluster even if another cluster has an identically named project and network. Verify backend reachability for each target.

**Publishing one Service to several targets** is a separate decision at either level. Defer it until a workload needs simultaneous ingress through multiple networks. If one target succeeds while another fails, the controller must track publication per target, report which VIPs are ready, and retry the failed target independently. Deletion must retain enough state to finish cleanup on an unavailable target after it recovers.

## Demand-driven features

- **Automatic VIP allocation.** Add network-scoped pools when application teams need self-service allocation. Preserve explicit VIP requests. Verify exclusive allocation under concurrent requests, stable assignments across restarts and reuse after cleanup.
- **Source CIDR filtering.** Today a source restriction stops forwarding for the whole Service. If a workload needs selective access, first identify where the original client address is visible and the policy can be enforced. Verify allowed and denied traffic for each supported address family before relying on the feature.

## Operational boundary

End-to-end VIP probes belong in workload monitoring or [field acceptance tests](validation.md). A probe measures reachability from its own source, which can be affected by upstream routing and firewall policy. Namespace and network support can proceed independently of those probes. Revisit automatic backend removal only if an observed failure identifies a specific unhealthy path and the component responsible for withdrawing and restoring that backend.
