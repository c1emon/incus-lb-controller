# Migrating to incus-lb-controller v0.4.0

> [!WARNING]
> **Breaking change. Do not replace the image in place or run both versions together.**
> Schedule downtime. Keep the old controller running until it has cleaned up the old Services. If you cannot verify cleanup, stop the migration.

Use this procedure for v0.1.x, v0.2.0 and v0.3.0. You can migrate directly by recreating the affected LoadBalancer Services. The workload Pods and volumes can stay in place. You can request the same VIPs if you reserve them throughout the gap between controllers. Service UIDs will change. ClusterIPs and NodePorts may also change.

For a new installation, use the [v0.4.0 quick start](https://github.com/c1emon/incus-lb-controller/tree/v0.4.0#quick-start).

## 1. Inventory the old installation

Confirm the Kubernetes context, Incus project and OVN network. Run this read-only inventory across all managed namespaces. With restricted access, replace `-A` with `-n <namespace>` and repeat for each namespace.

```sh
kubectl config current-context
kubectl get services -A -o json | jq -r '
  .items[]
  | select(.spec.loadBalancerClass == "incus-lb-controller.io/ovn"
      or ((.metadata.finalizers // []) | index("incus-lb-controller.io/cleanup"))
      or .metadata.annotations["incus-lb-controller.io/binding"] != null)
  | [.metadata.namespace, .metadata.name, .metadata.uid,
     (.metadata.annotations["incus-lb-controller.io/vips"] // "-"),
     ([.status.loadBalancer.ingress[]?.ip] | join(","))]
  | @tsv'
```

Columns are namespace, name, UID, requested VIPs and published IPs. Investigate discrepancies before deleting anything. Check the Incus LB inventory for old ownership keys (`user.incus-lb-controller.*`), including entries missing from Service status. Match them to the deployment and Service UID.

Save the original Service manifests, controller version, replica count, configuration, RBAC, node labels and dependent mappings for rollback. Record any clients that rely on a specific ClusterIP or NodePort. Pause automated synchronization for the affected resources and prevent other allocators from taking the VIPs.

## 2. Prepare the replacements before downtime

Use a separate checkout of the [v0.4.0 tag](https://github.com/c1emon/incus-lb-controller/tree/v0.4.0). Prepare changes in the source manifests. Do not copy live status, UIDs, resource versions, binding annotations or finalizers into the new objects.

| Setting | Old | v0.4.0 |
| --- | --- | --- |
| `spec.loadBalancerClass` | `incus-lb-controller.io/ovn` | `incus-lb.clemon.icu/ovn` |
| VIP annotations | `incus-lb-controller.io/vips` | `incus-lb.clemon.icu/vip4` and/or `incus-lb.clemon.icu/vip6` |
| Default node selector and label | `incus-lb-controller.io/ingress` | `incus-lb.clemon.icu/ingress` |

For example, split a dual-stack VIP list by family. Merge this fragment into your Service definition, keeping the original name, namespace, IP family order, traffic policy, selectors and ports.

```yaml
metadata:
  annotations:
    incus-lb.clemon.icu/vip4: "192.0.2.40"
    incus-lb.clemon.icu/vip6: "2001:db8::41"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb.clemon.icu/ovn
  ipFamilyPolicy: RequireDualStack
  ipFamilies: [IPv4, IPv6]
```

For single-stack Services, keep only the matching address and family and use `SingleStack`. Direct VIPs do not require individual Claims. Choose one source per family, either a direct address or a Claim reference. See [Service examples](https://github.com/c1emon/incus-lb-controller/blob/v0.4.0/docs/services.md).

Check both `spec.loadBalancerSourceRanges` and `service.beta.kubernetes.io/load-balancer-source-ranges`. Either one stops forwarding when nonempty. Enforce required restrictions at the network layer before removing them.

Prepare the [installation manifests](https://github.com/c1emon/incus-lb-controller/tree/v0.4.0/config) without applying them yet.

- Set the image in `config/manager/deployment.yaml` to `ghcr.io/c1emon/incus-lb-controller:v0.4.0`. Check image pull access, the Incus TLS Secret and project permissions.
- For selected namespaces, set `INSTALL_DIR=config/default`, edit `config/manager/config.yaml` and include an application RoleBinding per watched namespace. For cluster-wide access, set `INSTALL_DIR=config/cluster-wide` and edit `config/cluster-wide/config.yaml`. Empty or omitted `services.watchNamespaces` means all namespaces.
- Check the endpoint, project, network, `services.allowedVIPCIDRs` and node selector. Add the new label to eligible nodes while retaining the old label for rollback.
- Confirm support for CRD IP validation in CEL and stable ValidatingAdmissionPolicy. Review `kubectl kustomize "$INSTALL_DIR"`. Coordinate shared CRDs, admission policies and RBAC across deployments. The commands below assume the default controller namespace and a single deployment.

## 3. Retire the old Services

**Downtime begins when traffic is withdrawn.** Pause new external mappings and resolve outstanding writes. Withdraw dependent mappings before freeing a VIP. Existing TCP connections may still reach the original backend. Coordinate connection handling with the firewall operator.

**Only for the earlier experimental Claim protocol:** freeze all participants. Have each old consumer remove its dependencies, request release and verify the matching `Released` acknowledgement before removing its own finalizer. Retire ordinary Claims through the old controller. Follow the [protocol cutover procedure](https://github.com/c1emon/incus-lb-controller/blob/v0.4.0/docs/claims.md#旧测试协议切换与回退) as well as the steps below.

Delete each reviewed Service normally while the old controller still has its original access. Set `NS` and `SVC` to one inventory entry at a time.

```sh
kubectl -n "${NS:?set namespace}" delete service "${SVC:?set Service name}" --wait=true --timeout=2m
```

Repeat the inventory. Verify that the old Services, bindings and cleanup finalizers are gone and that Incus has removed their LBs and ownership markers. If deletion stalls, restore the old controller's access and investigate. **Never force deletion, strip finalizers or rewrite ownership keys.**

Only after cleanup, stop the old controller and confirm all old Pods have exited.

```sh
kubectl -n incus-lb-system scale deployment/incus-lb-controller --replicas=0
kubectl -n incus-lb-system get pods -l app=incus-lb-controller
```

For the experimental protocol, stop all old writers. Independently establish that no delayed write or rollback can occur before asserting `--writers-settled`. Run the v0.4.0 binary in read-only `--check-cutover --writers-settled` mode with each deployment's configuration and identity for every network. Require an empty shared Claim inventory and no remaining bindings, cleanup protections or ownership markers. Stop on any failure or incomplete coverage.

## 4. Install v0.4.0 and restore traffic

From the prepared v0.4.0 checkout, run each command only if the previous one succeeded. Install the shared resources even when all Services use direct addresses.

```sh
kubectl apply -k config/claims
kubectl wait --for=condition=Established crd/vipreservationclaims.incus-lb.clemon.icu --timeout=60s
```

Verify the admission policies and Deny bindings. For the experimental cutover, also verify admission rejection and field round trips before starting the new controller.

```sh
kubectl apply -k "${INSTALL_DIR:?choose installation scope}"
kubectl -n incus-lb-system rollout status deployment/incus-lb-controller --timeout=3m
```

Verify the running image and desired replica count. Check that Claims are readable and synchronized. A ready Pod alone does not prove that a VIP is available.

Create required reservations first. Apply one prepared Service manifest, then check the result before continuing.

```sh
kubectl apply -f "${SERVICE_FILE:?set path to one migrated Service}"
kubectl -n "${NS:?set namespace}" describe service "${SVC:?set Service name}"
```

Verify the new Service UID, `incus-lb.clemon.icu/binding`, expected ingress IPs, Incus listeners and NodePort backends. Test a fresh connection from a client for each required family and port. Check dependent clients if ClusterIPs or NodePorts changed.

External NAT consumers must use the new API and new Claim UID. Require confirmation for the current request and generation before recreating mappings. Never reuse old acknowledgements. Test new connections through the gateway, then resume synchronization against the updated manifests.

## Rollback

Before the new controller takes ownership, restore the original deployment and its permissions, then recreate any deleted Services from the saved declarations. Verify the original VIPs and traffic before restoring dependencies.

After v0.4.0 has taken ownership, freeze consumers again. Withdraw mappings, release protections and let v0.4.0 clean up its Services and Claims. Verify cleanup and stop all new writers before restoring the old controller, configuration, RBAC and Services together. Coordinate shared policy changes with every deployment. Never delete a shared CRD to force cleanup. If ownership or pending writes remain uncertain, keep the current controller available for recovery and pause rollback.
