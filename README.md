# incus-lb-controller

将 Kubernetes LoadBalancer Service 声明的显式 VIP 调谐为指定 Incus 项目、OVN 网络上的负载均衡器。监听转发至入口节点的同族 InternalIP 和实际 NodePort。Cilium 负责从 NodePort 到 Pod 的转发。Service 声明和原地换址示例见 [Service 使用说明](docs/services.md)。

## 构建与运行配置

用仓库 go.mod 指定的 Go 工具链运行 `go test ./...` 和 `go build ./...`。容器构建命令为 `docker build -t incus-lb-controller:dev .`。部署前将镜像分发至节点，或替换成集群可拉取的镜像引用。

1. 准备控制器和业务 namespace。示例分别使用 `incus-lb-system`、`lb-test`，须预先存在。在 [ConfigMap 源文件](config/manager/config.yaml) 填入真实的 HTTPS endpoint、项目、OVN 网络名、业务 namespace、预留的 VIP CIDR 和入口节点标签。节点地址根据 Incus 网络的 IPv4/IPv6 业务子网分别筛选。
2. 为该部署配置专用的 Incus 客户端身份，限制到目标项目。它需要读取服务器 API 能力和目标网络，列出该网络的 LB，并读取、创建、更新和删除 LB。要识别同址 network forward 占用，还需允许读取目标网络的单个 forward。多个副本共用这一身份。用能够验证 endpoint 主机名的服务端 CA，准备 PEM 格式的 ca.crt、客户端 tls.crt 及匹配的 tls.key。用已有凭据管理流程在控制器 namespace 创建名为 `incus-lb-controller-tls` 的 Secret，键名与三个文件名一致。
3. [RBAC](config/rbac/access.yaml) 允许按名称读取控制器 namespace 的 UID，将 Node 读取授予集群范围，Service、状态、EndpointSlice 和业务事件权限授予业务 namespace，Lease 权限授予控制器 namespace。调整 namespace 时同步修改 Deployment、ConfigMap generator、Role、RoleBinding、ClusterRole 中的 namespace resourceNames 及绑定的 ServiceAccount 引用。
4. 运行 `kubectl kustomize config/default` 检查组合清单，再在选定集群部署。Deployment 的 `--config` 指向只读挂载的 ConfigMap，TLS 文件来自独立的只读 Secret 卷。两者在启动时加载，更新后滚动重启。每个副本完成 Incus 认证、API 能力检查和目标 OVN 网络校验，并同步 Service、Node、EndpointSlice 三类缓存后，`/readyz` 探针才会通过。多副本在 Downward API 提供的 Pod namespace 竞争同一个 `incus-lb-controller` Lease，备用副本也可就绪，获选副本执行调谐。

使用 Incus 原生 TLS 授权时，管理员可用下列命令将客户端公钥证书限制到目标项目。若服务器对受限 TLS 身份配置了其他授权后端，需在该后端授予对应权限。[Incus 项目证书配置](https://linuxcontainers.org/incus/docs/main/howto/projects_confine/) · [授权后端](https://linuxcontainers.org/incus/docs/main/authorization/)

```sh
incus config trust add-certificate tls.crt --projects "$INCUS_PROJECT" --restricted
```

对于使用自签服务端叶证书的 Incus，部署方可通过独立管理通道确认该证书后，将其作为 `ca.crt` 挂载。TLS 仍校验 endpoint 主机名、证书有效期和服务端用途；轮换时须更新受信证书并滚动重启。

## 变更范围与故障恢复

收窄业务 namespace、VIP CIDR，或切换 Incus 项目、网络、服务器前，先在旧配置和权限下删除受影响的 Service，等其 finalizer 完成，确认新旧 VIP 的自有 LB 已清理，再调整配置。若已经误改，先恢复原配置、身份及权限并滚动重启，再继续清理。撤除部署时也应先清理 Service。管理员应在清理完成后再重新分配地址，Incus 删除调用与先前的归属读取之间存在并发窗口。

Kubernetes 事件用于定位地址冲突、端口错误、无可用后端和外部 API 错误。应用状态可查看 `status.loadBalancer.ingress` 及 `incus-lb-controller.io/IPRequestSatisfied`。在 Local 策略下某族失去所有合格后端时，该族地址继续保留，控制器清空该族监听及后端。

恢复旧绑定或删除 Service 时，尚未发布的候选 VIP 可能只存在于 Incus。正常调谐每分钟共享一次目标网络 LB 快照，以发现绑定和状态均已遗漏的入口。发现额外 VIP 后会重新读取归属，再执行清理。请保留控制器列出目标网络 LB 的权限。若 finalizer 等待归属确认，先恢复原有范围和读取权限，让控制器按 Service UID 重试。

如果绑定注解或 finalizer 丢失，而 Service 设置了来源网段限制或端口无效，控制器会按当前目标网络、允许的 CIDR、部署身份和 Service 身份重新核实预留，关闭匹配对象的监听。若报告 `OwnershipUnknown`，应检查 GitOps 或恢复流程是否覆盖了控制器维护的元数据。旧版本创建且缺少部署标记的 LB 需要根据原绑定核对归属。

新建和恢复的绑定带有 `requireReservationIdentity`。旧格式绑定升级时，`legacyVIPs` 只记录升级前绑定中的地址。这些地址的 LB 在三个部署和 Service 名称标记均缺失时，可凭原有 UID 和地址族继续维护。完整标记指向他人的对象会保留，标记不完整时等待核实。地址退役后即失去这项兼容资格。若清理遇到同 UID、无完整标记且未记入旧绑定的 LB，管理员须在原目标网络核实归属。

回退到无法读取当前绑定格式的版本（包括 `a5e17f4` 及更早版本）时，旧版会拒绝含未知字段的绑定。即使换址已经完成，绑定仍可含有持久字段 `requireReservationIdentity` 和 `legacyVIPs`。请保留受影响 Service 的声明，在当前版本删除这些 Service，确认 finalizer 已释放且其 Incus LB 已清理，再降级并按原声明重建。

## 本地验证与现场验收

普通 Go 测试使用生成的证书、模拟的 Kubernetes 对象和本地 Incus HTTP 替身。以下命令运行包含双 manager 接管用例的全仓竞态测试。可通过 `KUBEBUILDER_ASSETS` 指定 envtest 目录，或在 PATH 中提供 `setup-envtest`。脚本会先检查 kube-apiserver 和 etcd 两个可执行文件。

```sh
./hack/test-envtest.sh
```

集成测试启动本地 API server 和 etcd，使用共享 Lease 和可注入清理失败的 Incus 替身。2026-12-02 在 sea 使用单副本 controller、双栈 Local Service 和真实 LAN 客户端，验证了按族更新 OVN 转发、保留客户端源地址、IPv6 精确路由撤告与恢复。2026-12-03 使用双副本验证了换址中途的 leader 接管和两个 Service 之间的同址交接。观测时间与清理结果见 [现场验收记录](openspec/changes/archive/2026-12-03-add-incus-service-load-balancer/tasks.md)。

本次首版本地验证使用 Go 1.27.4 和 Kubernetes 1.37.0 envtest。双 manager 测试使用示例 RBAC 对应的 ServiceAccount 身份，通过 API server 验证启动同步、端点迁移、Lease 接管和未完成的旧地址清理。已通过完整 Go 测试、内部包竞态检查、构建、go vet 及 Kustomize 渲染。linux/arm64 镜像已在本地构建，并在隔离网络下验证了帮助入口和缺少配置时的失败退出。

新建 VIP 时，控制器先在 Incus 创建无监听端口的对象，随后核对归属并配置转发。如果创建请求超时，且 Incus 在 Service 清理完成后才创建对象，获选副本会定期扫描目标网络。它只回收带有本部署标记、属于业务 namespace 且位于允许 CIDR 内的遗留对象，并从 Kubernetes API 直接核对 Service 的身份。部署标记使用控制器 namespace 的 UID，跨副本和滚动升级保持稳定。删除并重建该 namespace 前，应先确认遗留对象已清理。升级前缺少部署标记的对象仍由对应的 Service 按原绑定管理；其 Service 已消失时需要管理员核对归属。
