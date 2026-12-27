# incus-lb-controller

Expose a Kubernetes application at a reserved IP address on an Incus OVN network. Set the load balancer class and virtual IP (VIP) on a Kubernetes `LoadBalancer` Service. The controller creates the corresponding Incus load balancer and keeps its listeners and backends in sync.

## Why use it?

With a manually configured Incus load balancer, changing a Service port or moving its last local Pod off a node can leave Incus forwarding to the wrong destination. This controller lets the cluster operator choose the OVN network, permitted VIP ranges and ingress nodes. Application owners can then publish, change or remove an entry point through the Service they already manage.

## How it works

The controller is written in Go and uses Kubernetes controller-runtime to watch Services and EndpointSlices in selected namespaces (or across the cluster), along with the cluster's Nodes. It calls the Incus HTTPS API using a project-scoped client certificate.

```mermaid
flowchart TB
    svc["Service<br/>VIP and ports"] --> ctl["Controller"]
    claims["VIPReservationClaim<br/>Address and authorized Service"] --> ctl
    nodes["Nodes<br/>Addresses and readiness"] --> ctl
    eps["EndpointSlices<br/>Local endpoints"] --> ctl
    ctl -->|"Configure listeners and backends"| ovn["Incus OVN load balancer"]
    ctl -->|"Publish VIP and conditions"| status["Service status"]
```

Once configured, OVN accepts traffic at the VIP. The cluster's NodePort implementation (Cilium in the tested deployment) forwards each request from an ingress node to a backend Pod.

```mermaid
flowchart TB
    client["Client"] -->|"VIP and Service port"| ovn["Incus OVN load balancer"]
    ovn -->|"Node IP and NodePort"| node["Ingress node"]
    node -->|"Cluster policy"| anypod["Backend Pod on any node"]
    node -->|"Local policy"| localpod["Backend Pod on this node"]
```

For both policies, an ingress node must match the configured labels, be Ready and have a unique InternalIP in the OVN subnet for that address family. With `externalTrafficPolicy: Local`, the controller also checks for a ready local endpoint for that family and port. IPv4 and IPv6 are reconciled independently.

## Quick start

These instructions target `v0.4.0`. If you run `v0.3.0`, use the [Service examples for that release](https://github.com/c1emon/incus-lb-controller/blob/v0.3.0/docs/services.md). See the [v0.4.0 release notes](docs/release-v0.4.0.md) for breaking changes and migration steps.

### 1. Prepare the environment

> [!WARNING]
> **BREAKING CHANGE — Do not replace the v0.3.0 image in place.** The Service class, annotations, finalizers and Incus ownership markers are incompatible. Plan for downtime. Follow the [migration steps](docs/operations.md#升级前检查) before stopping the old controller. Never run both protocols together.

Use a Kubernetes API server with CRD IP validation in CEL and stable ValidatingAdmissionPolicy support. The local test baseline is Kubernetes 1.37. For a new installation, use `ghcr.io/c1emon/incus-lb-controller:v0.4.0` with the [matching manifests](https://github.com/c1emon/incus-lb-controller/tree/v0.4.0/config). Test in an isolated environment first.

Point `kubectl` at your cluster. The example uses namespaces `incus-lb-system` and `lb-test`. Create them if needed.

- If pulling an image, make sure the registry is reachable from every eligible node. For a private package, configure node pull credentials or create a registry pull Secret in `incus-lb-system` and reference it in the Deployment's `spec.template.spec.imagePullSecrets`. Use a separate Secret for Incus TLS in step 2.
- Reserve an IPv4 VIP on a subnet routed to your Incus OVN network. Choose an ingress node whose NodePort is reachable from that network.
- Choose the installation scope below. Set the Incus HTTPS endpoint, project, OVN network, reserved VIP CIDRs and ingress node selector in the configuration file for that scope.
- Prepare a project-scoped Incus client certificate with access to manage load balancers and read the network and its forwards. See the [operations guide](docs/operations.md) for the required permissions and certificate setup.

| Scope | Configuration | Set in your shell |
| --- | --- | --- |
| Selected namespaces | Edit [the restricted configuration](config/manager/config.yaml). Keep `services.watchNamespaces: [lb-test]` for this example. To add namespaces, list them and include a copy of the [application RoleBinding](config/rbac/restricted/binding.yaml) in each one. | `INSTALL_DIR=config/default` |
| Cluster-wide | Edit [the cluster-wide configuration](config/cluster-wide/config.yaml). An empty or omitted `services.watchNamespaces` includes namespaces created after startup. The install grants cluster-wide application access. | `INSTALL_DIR=config/cluster-wide` |

### 2. Deploy the controller

In the [shared Deployment](config/manager/deployment.yaml), set the controller container's image to the reference from step 1. Both installation scopes use this Deployment.

Set `INGRESS_NODE` to the Kubernetes name of your chosen node. Supply the paths to the Incus server CA, client certificate and matching key.

```sh
kubectl label node "$INGRESS_NODE" incus-lb.clemon.icu/ingress=true
kubectl -n incus-lb-system create secret generic incus-lb-controller-tls \
  --from-file=ca.crt=/path/to/ca.crt \
  --from-file=tls.crt=/path/to/tls.crt \
  --from-file=tls.key=/path/to/tls.key
kubectl kustomize "${INSTALL_DIR:?choose the installation scope in step 1}"
kubectl apply -k config/claims
kubectl wait --for=condition=Established crd/vipreservationclaims.incus-lb.clemon.icu --timeout=60s
kubectl apply -k "$INSTALL_DIR"
kubectl -n incus-lb-system rollout status deployment/incus-lb-controller
```

Both scopes install cluster-wide Claim access for the controller. External consumers need [separate authorization](docs/claims.md). A new assignment must satisfy every active Claim. If incompatible eligible requests compete for an unassigned VIP, they all wait until the conflict clears. When switching an existing installation between modes, copy its current configuration into the destination mode’s config file before changing the namespace list. Follow the cleanup and RBAC steps in the [operations guide](docs/operations.md#变更范围与故障恢复).

### 3. Expose an application

Start an HTTP backend in the watched namespace. Set `VIP` to the IPv4 address you reserved in step 1.

```sh
kubectl -n lb-test create deployment web --image=nginx:stable-alpine
kubectl -n lb-test rollout status deployment/web
kubectl apply -f - <<EOF_SERVICE
apiVersion: v1
kind: Service
metadata:
  name: web
  namespace: lb-test
  annotations:
    incus-lb.clemon.icu/vip4: "${VIP:?set VIP to your reserved IPv4 address}"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb.clemon.icu/ovn
  ipFamilyPolicy: SingleStack
  ipFamilies: [IPv4]
  externalTrafficPolicy: Cluster
  selector:
    app: web
  ports:
    - name: http
      port: 80
      targetPort: 80
EOF_SERVICE
```

### 4. Verify access

Run `kubectl -n lb-test get service web --watch` and wait for your VIP to appear under `EXTERNAL-IP`. From a client with a route to that VIP, run `curl --fail "http://${VIP}/"`. A successful request returns the nginx welcome page. If either check fails, `kubectl -n lb-test describe service web` shows the controller's conditions and events.

To remove the example, run `kubectl -n lb-test delete service web` while the controller is running so it can clear forwarding. An active Claim keeps the empty Incus load balancer in place. Then run `kubectl -n lb-test delete deployment web`.

## Changing a live Service

- **Address sources.** Choose exactly one source per actual family. Use `incus-lb.clemon.icu/vip4` or `incus-lb.clemon.icu/vip6` for a single address, or append `-claim` to reference an authorized pre-reservation by name. [Mixed example](docs/services.md#混用引用和直接地址).
- **Moving a VIP.** Reserve the new address before changing `incus-lb.clemon.icu/vip4`. The controller configures the new listener before writing Service status. If that write fails, both addresses can accept traffic while `EXTERNAL-IP` still shows only the old address. Check the Incus listeners and test both addresses before reusing the old one.
- **Removing an address family.** Update `ipFamilyPolicy`, `ipFamilies` and the VIP annotation together. If an annotation still requests the removed family, the controller closes its listeners and keeps its reservation until the declarations agree.
- **Restricting clients.** The controller does not filter traffic by source CIDR. A nonempty `spec.loadBalancerSourceRanges` or `service.beta.kubernetes.io/load-balancer-source-ranges` annotation stops forwarding. Enforce any required access policy independently before clearing either setting.

## Development

From the repository root, build a development image for your node's architecture.

```sh
docker build -t incus-lb-controller:dev .
```

Load the image onto each node that can run the controller, or push it to your registry and set that image reference in the [Deployment](config/manager/deployment.yaml).

Run `./hack/test-envtest.sh` for the full race-enabled test suite. See [local test prerequisites](docs/validation.md#本地验证与现场验收) for the Kubernetes API server and etcd binaries.

## Further reading

- [Roadmap](docs/roadmap.md) covers completed milestones and plans for multi-network support.
- [Service examples and troubleshooting (中文)](docs/services.md) covers dual stack, Local traffic policy, VIP changes and status conditions.
- [Deployment and operations (中文)](docs/operations.md) covers authentication, RBAC, configuration changes, [per-Pod metrics](docs/operations.md#抓取控制器指标), recovery and downgrade.
- [VIP claim administration (中文)](docs/claims.md) covers consumer permissions, explicit release and recovery.
- [Testing and field validation (中文)](docs/validation.md) covers local test prerequisites and earlier dual-stack K3s results.
- [VIP reservation tests (中文)](docs/vip-validation.md) cover single-node Incus OVN and two IPv4 TCP handoffs with External NAT and OPNsense. Neither run delivered A's traffic to B. An existing connection still delivered data to A after the second handoff.
