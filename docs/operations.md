# 部署与运维

## 构建与运行配置

用仓库 go.mod 指定的 Go 工具链运行 `go test ./...` 和 `go build ./...`。容器构建命令为 `docker build -t incus-lb-controller:dev .`。部署前将镜像分发至节点，或替换成集群可拉取的镜像引用。

1. 按下表选择观察范围，在对应配置文件中填写真实的 Incus HTTPS endpoint、项目、OVN 网络名、预留的 VIP CIDR 和入口节点标签。准备控制器 namespace `incus-lb-system`。指定列表模式还需准备所选业务 namespace，默认示例为 `lb-test`。节点地址根据 Incus 网络的 IPv4/IPv6 业务子网分别筛选。
2. 为该部署配置专用的 Incus 客户端身份，限制到目标项目。它需要读取服务器 API 能力和目标网络，列出该网络的 LB，并读取、创建、更新和删除 LB。要识别同址 network forward 占用，还需允许读取目标网络的单个 forward。多个副本共用这一身份。用能够验证 endpoint 主机名的服务端 CA，准备 PEM 格式的 ca.crt、客户端 tls.crt 及匹配的 tls.key。用已有凭据管理流程在控制器 namespace 创建名为 `incus-lb-controller-tls` 的 Secret，键名与三个文件名一致。
3. [RBAC](../config/rbac/common/access.yaml) 允许按名称读取控制器 namespace 的 UID，将 Node 读取授予集群范围，通过公共 ClusterRole 定义 Service、状态、EndpointSlice 和业务事件权限，Lease 权限授予控制器 namespace。调整 namespace 时同步修改 Deployment、ConfigMap generator、Role、RoleBinding、ClusterRole 中的 namespace resourceNames 及绑定的 ServiceAccount 引用。
4. 从仓库根目录运行 `kubectl kustomize <安装目录>`，核对生成的 ConfigMap 中的 Incus 目标、VIP 范围、节点选择器和业务 namespace，并核对对应的应用 RBAC 绑定。在选定集群执行 `kubectl apply -k <安装目录>`。Deployment 的 `--config` 指向只读挂载的 ConfigMap，TLS 文件来自独立的只读 Secret 卷。两者在启动时加载，更新后滚动重启。每个副本完成 Incus 认证、API 能力检查和目标 OVN 网络校验，并同步 Service、Node、EndpointSlice 三类缓存后，`/readyz` 探针才会通过。多副本在 Downward API 提供的 Pod namespace 竞争同一个 `incus-lb-controller` Lease，备用副本也可就绪，获选副本执行调谐。

### 选择观察范围

| 模式 | 配置与授权 | 安装目录 |
| --- | --- | --- |
| 指定 namespace | 在[列表模式配置](../config/manager/config.yaml)填写 `services.watchNamespaces`，默认是 `[lb-test]`。每增加一个 namespace，复制一份 [lb-test 绑定](../config/rbac/restricted/binding.yaml)，修改 `metadata.namespace` 并加入安装清单。 | `config/default` |
| 全集群 | 在[全集群配置](../config/cluster-wide/config.yaml)省略 `services.watchNamespaces` 或设置为 `[]`。ClusterRoleBinding 将应用权限授予所有现有和后续新建的 namespace。 | `config/cluster-wide` |

### 升级前检查

从 `v0.2.0` 升级到包含本次调谐变更的版本前，先检查受管 Service 及其声明源。以下只读命令依次列出 namespace、Service 名称、实际地址族、请求的 VIP、是否设置了 spec 来源限制、是否存在非空旧注解。使用指定 namespace 模式时，可将 `-A` 换成 `-n <namespace>`，逐个检查观察范围内的 namespace。

```sh
kubectl get services -A -o json | jq -r '
  .items[]
  | select(.spec.type == "LoadBalancer" and .spec.loadBalancerClass == "incus-lb-controller.io/ovn")
  | [.metadata.namespace, .metadata.name, ((.spec.ipFamilies // []) | join(",")),
     (.metadata.annotations["incus-lb-controller.io/vips"] // "-"),
     ((.spec.loadBalancerSourceRanges | length) > 0),
     ((.metadata.annotations["service.beta.kubernetes.io/load-balancer-source-ranges"] // "") != "")]
  | @tsv'
```

- **检查两处来源限制**。即使 `spec.loadBalancerSourceRanges` 为空，旧注解的任何非空值也会导致新版停止转发。需要限制来源时，先在可验证来源地址的网络层落实访问控制，再决定是否移除两处限制。
- **核对地址族**。若 `ipFamilies` 已缩减，先同步 VIP 注解，确认已移除族的 Incus LB 已释放后再分配旧地址。
- **回退前复核外部访问控制、地址族和遗留 LB**。旧版本可能重新开放入口，尤其是仅通过旧注解声明来源限制的 Service。

旧字段 `services.watchNamespace` 会使新版启动失败。升级单 namespace 部署时先将其改为单元素列表，应用新版 RBAC 并滚动升级控制器。确认新版就绪后，可移除旧业务 namespace 中名为 `incus-lb-controller` 的 RoleBinding 和 Role。两种模式均使用一个控制器部署、一个 Lease、同一个 Incus 项目、网络和 VIP 地址范围。扩展范围时先授予新范围权限，再更新配置并滚动重启。

### Incus 客户端证书

使用 Incus 原生 TLS 授权时，管理员可用下列命令将客户端公钥证书限制到目标项目。若服务器对受限 TLS 身份配置了其他授权后端，需在该后端授予对应权限。[Incus 项目证书配置](https://linuxcontainers.org/incus/docs/main/howto/projects_confine/) · [授权后端](https://linuxcontainers.org/incus/docs/main/authorization/)

```sh
incus config trust add-certificate tls.crt --projects "$INCUS_PROJECT" --restricted
```

对于使用自签服务端叶证书的 Incus，部署方可通过独立管理通道确认该证书后，将其作为 `ca.crt` 挂载。TLS 仍校验 endpoint 主机名、证书有效期和服务端用途；轮换时须更新受信证书并滚动重启。

## 变更范围与故障恢复

两种安装目录分别从各自的配置文件生成完整的 ConfigMap。切换模式时，将现用配置复制到上表中目标模式的配置文件，只调整 `services.watchNamespaces`。渲染目标目录，核对 Incus endpoint、项目、网络、`services.allowedVIPCIDRs` 和 `nodes.selector` 与当前部署一致，再按下述顺序切换权限和配置。

收窄业务 namespace、VIP CIDR，或切换 Incus 项目、网络、服务器前，先在旧配置和权限下删除受影响的 Service，等其 finalizer 完成，确认新旧 VIP 的自有 LB 已清理，再调整配置并滚动重启。确认新配置就绪后，移除已退出 namespace 的应用 RoleBinding。由全集群切换到列表时先为保留的 namespace 建立 RoleBinding，再移除旧的应用 ClusterRoleBinding。仅执行 kubectl apply 不会删除旧授权。若已经误改，先恢复原配置、身份及权限并滚动重启，再继续清理。撤除部署时也应先清理 Service。管理员应在清理完成后再重新分配地址，Incus 按地址执行删除，归属读取与删除之间存在并发窗口。Kubernetes Lease 可协调副本接管，但旧副本已提交给 Incus 的请求仍可能执行；人工操作和其他地址分配器也须等待清理完成。

Kubernetes 事件用于定位地址冲突、端口错误、无可用后端和外部 API 错误。应用状态可查看 `status.loadBalancer.ingress` 及 `incus-lb-controller.io/IPRequestSatisfied`。在 Local 策略下某族失去所有合格后端时，该族地址继续保留，控制器清空该族监听及后端。

换址时若 `services/status` 写入失败，ingress 和条件都可能停留在上次成功写入的值。检查控制器日志中的状态写入错误，核对新旧 VIP 的 Incus 监听、后端及实际连通性。恢复写权限后，等待控制器完成发布和旧入口清理。参见[现场接管记录](validation.md#2026-12-13-sea-调谐与恢复回归)。

恢复旧绑定或删除 Service 时，尚未发布的候选 VIP 可能只存在于 Incus。正常调谐每分钟共享一次目标网络 LB 快照，以发现绑定和状态均已遗漏的入口。发现额外 VIP 后会重新读取归属，再执行清理。请保留控制器列出目标网络 LB 的权限。若 finalizer 等待归属确认，先恢复原有范围和读取权限，让控制器按 Service UID 重试。

出现 `InventoryScanFailed` 或 `OwnershipUnknown` 时，检查目标网络及 LB 列表读取权限。清单不可用时控制器仍会核实绑定、已发布状态、共享 ingress 和请求中的已知地址。非法注解每族最多提供两个额外查询目标，只用于核实并关闭自有转发。超出上限或没有线索的地址须等待清单恢复。部分关闭成功不代表全部完成，请核对重试后的条件和实际预留。

若看到 `missing or invalid Incus load balancer rules`，检查单址 GET 的同步响应和中间代理。规则比较要求 `ports` 和 `backends` 都存在，空数组和显式 null 均可表示空集合。缺字段或类型错误时控制器不覆盖规则，待正常读取恢复后重试。退出清理仍可依据完整身份删除并复核释放；无法确认归属或释放时保留 finalizer。

如果绑定注解或 finalizer 丢失，而 Service 设置了来源网段限制或端口无效，控制器会按当前目标网络、允许的 CIDR、部署身份和 Service 身份重新核实预留，关闭匹配对象的监听。若报告 `OwnershipUnknown`，应检查 GitOps 或恢复流程是否覆盖了控制器维护的元数据。旧版本创建且缺少部署标记的 LB 需要根据原绑定核对归属。

新建和恢复的绑定带有 `requireReservationIdentity`。旧格式绑定升级时，`legacyVIPs` 只记录升级前绑定中的地址。这些地址的 LB 在三个部署和 Service 名称标记均缺失时，可凭原有 UID 和地址族继续维护。完整标记指向他人的对象会保留，标记不完整时等待核实。地址退役后即失去这项兼容资格。若清理遇到同 UID、无完整标记且未记入旧绑定的 LB，管理员须在原目标网络核实归属。

回退到只支持单 namespace 的版本前，先按上述步骤收窄至一个业务 namespace，并在旧版本的配置中恢复单值字段 `services.watchNamespace`。

回退到无法读取当前绑定格式的版本（包括 `a5e17f4` 及更早版本）时，旧版会拒绝含未知字段的绑定。即使换址已经完成，绑定仍可含有持久字段 `requireReservationIdentity` 和 `legacyVIPs`。请保留受影响 Service 的声明，在当前版本删除这些 Service，确认 finalizer 已释放且其 Incus LB 已清理，再降级并按原声明重建。

新建 VIP 时，控制器先在 Incus 创建无监听端口的对象，随后核对归属并配置转发。如果创建请求超时，且 Incus 在 Service 清理完成后才创建对象，获选副本会定期扫描目标网络。它只回收带有本部署标记、具有完整 Service 身份、属于当前观察范围且位于允许 CIDR 内的遗留对象，并从 Kubernetes API 直接核对 Service 的身份。部署标记使用控制器 namespace 的 UID，跨副本和滚动升级保持稳定。删除并重建该 namespace 前，应先确认遗留对象已清理。升级前缺少部署标记的对象仍由对应的 Service 按原绑定管理；其 Service 已消失时需要管理员核对归属。

## 抓取控制器指标

每个 Pod 默认在 `127.0.0.1:8080/metrics` 提供 HTTP 指标。先列出副本，选定一个 Pod 做端口转发。在另一个终端抓取，检查其他副本时更换 Pod 名称。

```sh
kubectl -n incus-lb-system get pods -l app=incus-lb-controller
kubectl -n incus-lb-system port-forward pod/<pod-name> 18080:8080
```

```sh
curl -fsS http://127.0.0.1:18080/metrics | grep -E '^(incus_lb_controller_|controller_runtime_reconcile_errors_total)'
```

集群内持续采集时，在 Deployment 的容器参数中加入 `--metrics-bind-address=:8080`，用 NetworkPolicy 将该 HTTP 端口限制给采集端。配置 Prometheus 发现并逐 Pod 抓取，保留独立的实例标签。使用 `--metrics-bind-address=0` 可关闭指标端口，原就绪探针仍使用 8081。

每个进程独立累计错误，重启后从零开始。以下 PromQL 在每条序列上先计算最近五分钟的每秒错误率，再汇总副本。多部署环境请加上本部署的抓取标签。

```promql
sum(rate(controller_runtime_reconcile_errors_total{controller="service"}[5m]))
sum(rate(incus_lb_controller_incus_api_errors_total[5m]))
```

前者按返回错误的调谐轮次计数，后者按实际失败的 Incus 请求计数，涵盖前台调谐和后台回收。一轮中的两次独立请求都失败时，后者增加二。配置拒绝原因可从 Service 的 Condition 和 Warning 事件读取。

| 当前值 | 含义 |
| --- | --- |
| `incus_lb_controller_listeners_without_backends{family="IPv4"}`（另有 `IPv6`） | 每个 Service 的每个协议、端口在所属地址族只计一次。即使同族其他端口正常也会计入，换址时不会翻倍。 |
| `incus_lb_controller_pending_cleanup_vips` | 已确认待清理的不同 VIP 数，包括旧地址及后台确认应回收的自有遗留地址。 |

仅主副本在对应观察基线建立后输出当前值。备用副本省略这两个 Gauge。接管后，主副本先观察初始 Service；待清理 VIP 数还要等首次归属核查完成才会出现。零表示已完成观察且没有对应异常。查询时保留缺失状态，结合抓取目标的 `up` 和 Lease 判断。建立基线后的读取失败会保留最后确认的结果，可结合错误率判断数据是否滞后。

按原因查询事件，逐行查看受影响的 namespace、Service 和消息中的地址族、协议、端口（例如 IPv4 TCP/443）。查询单个业务 namespace 时，将 `-A` 换为 `-n <namespace>`。

```sh
kubectl get events -A --field-selector involvedObject.kind=Service,reason=NoEligibleBackends \
  -o custom-columns='NAMESPACE:.metadata.namespace,SERVICE:.involvedObject.name,MESSAGE:.message'
```
