# 部署与运维

## 构建与运行配置

用仓库 go.mod 指定的 Go 工具链运行 `go test ./...` 和 `go build ./...`。容器构建命令为 `docker build -t incus-lb-controller:dev .`。部署前将镜像分发至节点，或替换成集群可拉取的镜像引用。

1. 按下表选择观察范围，在对应配置文件中填写真实的 Incus HTTPS endpoint、项目、OVN 网络名、预留的 VIP CIDR 和入口节点标签。准备控制器 namespace `incus-lb-system`。指定列表模式还需准备所选业务 namespace，默认示例为 `lb-test`。节点地址根据 Incus 网络的 IPv4/IPv6 业务子网分别筛选。
2. 为该部署配置专用的 Incus 客户端身份，限制到目标项目。它需要读取服务器 API 能力和目标网络，列出该网络的 LB，并读取、创建、更新和删除 LB。要识别同址 network forward 占用，还需允许读取目标网络的单个 forward。多个副本共用这一身份。用能够验证 endpoint 主机名的服务端 CA，准备 PEM 格式的 ca.crt、客户端 tls.crt 及匹配的 tls.key。用已有凭据管理流程在控制器 namespace 创建名为 `incus-lb-controller-tls` 的 Secret，键名与三个文件名一致。
3. [RBAC](../config/rbac/common/access.yaml) 允许按名称读取控制器 namespace 的 UID，将 Node 读取授予集群范围，通过公共 ClusterRole 定义 Service、状态、EndpointSlice 和业务事件权限，Lease 权限授予控制器 namespace。调整 namespace 时同步修改 Deployment、ConfigMap generator、Role、RoleBinding、ClusterRole 中的 namespace resourceNames 及绑定的 ServiceAccount 引用。
4. 从仓库根目录运行 `kubectl kustomize <安装目录>`，核对生成的 ConfigMap 中的 Incus 目标、VIP 范围、节点选择器和业务 namespace，并核对对应的应用 RBAC 绑定。在选定集群执行 `kubectl apply -k <安装目录>`。Deployment 的 `--config` 指向只读挂载的 ConfigMap，TLS 文件来自独立的只读 Secret 卷。两者在启动时加载，更新后滚动重启。每个副本完成 Incus 认证、API 能力检查和目标 OVN 网络校验，并同步 Service、Node、EndpointSlice 三类缓存后，`/readyz` 探针才会通过。多副本在 Downward API 提供的 Pod namespace 竞争同一个 `incus-lb-controller` Lease，备用副本也可就绪，获选副本执行调谐。

两个安装入口均包含[集群级 Claim 资源](../config/claims)。新集群先安装 `config/claims`，等 CRD 就绪再部署控制器。受限模式需要集群级读取和监听 Claim、维护普通 Claim 清理标记、单向消耗 Explicit 初始注解、更新 Claim 状态、核验 Service 准入和自身身份，Service 和 EndpointSlice 权限仍按业务 namespace 授予。外部消费者另行授权，步骤见[安装与授权](claims.md)。更换部署 namespace 时同步更新共享策略的 LB 用户名和 Claim 绑定。多部署统一维护共享资源，分别使用独立的控制器 namespace、互不重叠的 VIP 范围和业务 namespace。

Claim 独立监听，`/readyz` 通过不代表 Claim 已同步或地址可以接管。切主后先核实 Claim、Incus 清单和现有 Service 绑定。Claim API 不可读时仍尝试关闭可核实的旧转发，暂停新增分配、发布、解绑、删除 LB 和确认释放。先检查 CRD、角色绑定及列表权限，再核实实际状态。

### 选择观察范围

| 模式 | 配置与授权 | 安装目录 |
| --- | --- | --- |
| 指定 namespace | 在[列表模式配置](../config/manager/config.yaml)填写 `services.watchNamespaces`，默认是 `[lb-test]`。每增加一个 namespace，复制一份 [lb-test 绑定](../config/rbac/restricted/binding.yaml)，修改 `metadata.namespace` 并加入安装清单。 | `config/default` |
| 全集群 | 在[全集群配置](../config/cluster-wide/config.yaml)省略 `services.watchNamespaces` 或设置为 `[]`。ClusterRoleBinding 将应用权限授予所有现有和后续新建的 namespace。 | `config/cluster-wide` |

### 升级前检查

从 `v0.3.0` 等旧版切换时，类名、注解、条件、Finalizer、节点标签和 Incus 归属标记均不兼容。不要原地替换镜像。先用下列只读命令核对旧版 Service 和声明源。受限范围可将 `-A` 换成 `-n <namespace>`。

```sh
kubectl get services -A -o json | jq -r '
  .items[]
  | select(.spec.loadBalancerClass == "incus-lb-controller.io/ovn"
      or ((.metadata.finalizers // []) | index("incus-lb-controller.io/cleanup")))
  | [.metadata.namespace, .metadata.name, ((.spec.ipFamilies // []) | join(",")),
     (.metadata.annotations["incus-lb-controller.io/vips"] // "-"),
     ((.spec.loadBalancerSourceRanges | length) > 0),
     ((.metadata.annotations["service.beta.kubernetes.io/load-balancer-source-ranges"] // "") != "")]
  | @tsv'
```

1. 停止新增协作，按原协议核清外部映射、保留和未决写入。保存业务声明，在原权限下让旧控制器完成受影响 Service 的退出。核对旧 Finalizer、绑定和 Incus 上的 `user.incus-lb-controller.*` 标记已清理，再停止旧部署。无法核实时暂停切换。
2. 使用同一版本的镜像与安装清单，配置 `services.watchNamespaces`、VIP 范围、入口节点 `incus-lb.clemon.icu/ingress` 标签和选择器。按[分族示例](services.md)将旧列表拆为每族一个来源，改用 `incus-lb.clemon.icu/ovn` 重建 Service。检查两处来源限制，任一非空都会停止转发。需要限制来源时先在网络层落实访问控制。
3. 核对新 UID、正式绑定、监听和实际访问。验证管理员预留与准入后再授予外部写权限。协作端须切换到新 API、使用新 Claim UID 并获得本轮确认后才能创建映射。没有自动迁移、旧回执继承或跨版本接管。

### Incus 客户端证书

使用 Incus 原生 TLS 授权时，管理员可用下列命令将客户端公钥证书限制到目标项目。若服务器对受限 TLS 身份配置了其他授权后端，需在该后端授予对应权限。[Incus 项目证书配置](https://linuxcontainers.org/incus/docs/main/howto/projects_confine/) · [授权后端](https://linuxcontainers.org/incus/docs/main/authorization/)

```sh
incus config trust add-certificate tls.crt --projects "$INCUS_PROJECT" --restricted
```

对于使用自签服务端叶证书的 Incus，部署方可通过独立管理通道确认该证书后，将其作为 `ca.crt` 挂载。TLS 仍校验 endpoint 主机名、证书有效期和服务端用途；轮换时须更新受信证书并滚动重启。

## 变更范围与故障恢复

两种安装目录分别从各自的配置文件生成完整的 ConfigMap。切换模式时，将现用配置复制到上表中目标模式的配置文件，只调整 `services.watchNamespaces`。渲染目标目录，核对 Incus endpoint、项目、网络、`services.allowedVIPCIDRs` 和 `nodes.selector` 与当前部署一致，再按下述顺序切换权限和配置。

收窄业务 namespace、VIP CIDR，或切换 Incus 项目、网络、服务器前，先在原配置和权限下执行以下步骤。

1. 核对受影响的 Service、Claim 和 Incus 对象，包括纯预留、候选、退役地址及原 Service 已消失的保护。外部消费者核清映射后请求释放，等本轮 `Released` 后移除自己的 Finalizer 并删除原 Claim。删除普通 Claim 时等待原部署完成清理。
2. 删除受影响的 Service，等待绑定及 Finalizer 清理完毕，核实新旧 VIP 均无遗留责任和未决操作。Incus 按地址删除，读取归属与删除之间有并发窗口。Lease 不能撤回旧主已提交的请求。无法排除迟到写入或回滚时，暂停复用该地址。
3. 调整配置前先授予新增范围权限。全集群切回列表时先建立保留范围的 RoleBinding。滚动重启并核实新配置后，移除退出范围的 RoleBinding 或旧应用 ClusterRoleBinding。仅执行 `kubectl apply` 不会移除旧授权。若已经误改，恢复原范围、身份及权限后再清理。

**卸载和回退。** 单部署卸载只移除该部署的专属资源和授权，保留共享 CRD、准入策略、Binding 及其他部署依赖的 RBAC。不要对完整安装目录执行 `kubectl delete -k`。彻底卸载时，确认全部依赖方已退出且撤销了全部外部写权限，才能移除共享准入。CRD 默认保留，全局无遗留对象或责任后才能另行删除。回退前先按上述顺序清空新版本责任，再恢复旧标签、旧镜像与匹配的旧清单，按旧声明重建 Service。

Kubernetes 事件用于定位地址冲突、端口错误、无可用后端和外部 API 错误。应用状态可查看 `status.loadBalancer.ingress` 及 `incus-lb.clemon.icu/IPRequestSatisfied`。在 Local 策略下某族失去所有合格后端时，该族地址继续保留，控制器清空该族监听及后端。

换址时若 `services/status` 写入失败，ingress 和条件都可能停留在上次成功写入的值。检查控制器日志中的状态写入错误，核对新旧 VIP 的 Incus 监听、后端及实际连通性。恢复写权限后，等待控制器完成发布和旧入口清理。参见[现场接管记录](validation.md#2026-12-13-sea-调谐与恢复回归)。

恢复旧绑定或删除 Service 时，尚未发布的候选 VIP 可能只存在于 Incus。正常调谐每分钟共享一次目标网络 LB 快照，以发现绑定和状态均已遗漏的入口。发现额外 VIP 后会重新读取归属，再执行清理。请保留控制器列出目标网络 LB 的权限。若 finalizer 等待归属确认，先恢复原有范围和读取权限，让控制器按 Service UID 重试。

出现 `InventoryScanFailed` 或 `OwnershipUnknown` 时，检查目标网络及 LB 列表读取权限。清单不可用时控制器仍会核实绑定、已发布状态、共享 ingress 和请求中的已知地址。同族来源冲突时，分别核实合法直接地址和能安全解析的引用目标。逗号列表不拆分查询，线索不授予写权限。没有线索的地址须等待清单恢复。部分关闭成功不代表全部完成，请核对重试后的条件和实际预留。

若看到 `missing or invalid Incus load balancer rules`，检查单址 GET 的同步响应和中间代理。规则比较要求 `ports` 和 `backends` 都存在，空数组和显式 null 均可表示空集合。缺字段或类型错误时控制器不覆盖规则，待正常读取恢复后重试。仅在身份完整、没有其他使用者或保留、没有未决写入时，退出清理才可删除并复核释放。有保护时保留原 LB 和清理责任，直到核实旧转发已清空并安全解绑。

如果绑定注解或 finalizer 丢失，而 Service 设置了来源网段限制或端口无效，控制器会按当前目标网络、允许的 CIDR、部署身份和 Service 身份重新核实预留，关闭匹配对象的监听。若报告 `OwnershipUnknown`，应检查 GitOps 或恢复流程是否覆盖了控制器维护的元数据。控制器使用部署 namespace 的 UID 识别部署。同名重建 namespace 会获得新 UID，不能据此接管旧 LB 或移除原部署的 Claim 清理标记。旧域标记、共享 ingress 和描述字段均不能证明归属。清单只提供线索，写前须核实项目、网络、VIP、地址族、部署、使用者与每份保留。遇到归属缺失或不一致时请保留现场，按[归属核实说明](claims.md#核实-incus-归属)排查。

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
| `incus_lb_controller_pending_cleanup_vips` | 按目标网络的 VIP 去重，前台和后台对同址的清理重试只计一次。结果不明时保留待办，核实已释放、不存在、归他人或原 Service 安全解绑后移除对应待办。 |

只有 Claim 持有且没有 Service 的空 LB 不计作无后端监听，也不因持续占址计入清理积压。两个指标均为零也不能推断该 VIP 可用。

仅主副本在对应观察基线建立后输出当前值。备用副本省略这两个 Gauge。接管后，主副本先观察初始 Service；待清理 VIP 数还要等首次归属核查完成才会出现。零表示已完成观察且没有对应异常。查询时保留缺失状态，结合抓取目标的 `up` 和 Lease 判断。建立基线后的读取失败会保留最后确认的结果，可结合错误率判断数据是否滞后。

按原因查询事件，逐行查看受影响的 namespace、Service 和消息中的地址族、协议、端口（例如 IPv4 TCP/443）。查询单个业务 namespace 时，将 `-A` 换为 `-n <namespace>`。

```sh
kubectl get events -A --field-selector involvedObject.kind=Service,reason=NoEligibleBackends \
  -o custom-columns='NAMESPACE:.metadata.namespace,SERVICE:.involvedObject.name,MESSAGE:.message'
```

## VIP 保护协议故障处置

切换与回退先执行[只读核查](claims.md#旧测试协议切换与回退)。禁止混跑或自动接管旧协议。两套安装均须保留共享 Service 策略、Deny 绑定、预检读取权限和身份自查权限。Explicit 初始注解只能由 LB 在检查点持久化后移除。

| 现象 | 核实与处理 |
| --- | --- |
| 首次读取失败、切主 | 恢复 API，按初始凭据和 protection 核实原轮。不得根据 watch、公开消息或 ManagedFields 补历史。 |
| Service 准入未生效 | 恢复共享策略、受信身份及绑定，检查缺口期间原 UID 的保障和未决记录。保留紧急停转。 |
| 旧 Service 消失或同名重建 | 只关闭核实失效的自有转发，保留 LB、保护和归属线索，人工核实后处理。不得借新 UID 执行旧清理。 |
| Prepared 或 Settled | 恢复读取，控制器按原操作版本撤销未发计划或复核实际状态。不重放旧请求体。 |
| Dispatching 或 emergencyStop | 依照[人工核实步骤](claims.md#未决操作人工核实)分别核清迟到与回滚风险。禁止整体清空或仅凭重启解阻。 |
| 端点误投 | 独立核对每个协议的原监听和后端。连带停转不能单独证明保护失效。 |

### Service 准入缺口的人工解除

确认策略或 Deny 绑定缺失、范围失效时，控制器在本部署的选主 Lease `incus-lb-controller` 上写入 `incus-lb.clemon.icu/admission-gap`，值为 `open-<事件 ID>`。策略恢复并通过检查后转为 `review-<同一事件 ID>`。再次确认失效会生成新的事件 ID，必须重新核实。存在该键时，切主及策略恢复均不解除阻塞，`--check-cutover` 也会失败。检查超时、读权限不足或类型检查尚未完成时暂停并重试，不凭读取失败认定对象已删除。

备用副本启动时确认的缺口也会写入同一 Lease。遇到续租冲突时重新读取最新版本再更新。Lease 尚未创建或 API 暂时不可用时，备用副本独立重试，直到写入成功或进程退出。若写入响应丢失，重试发现同一事件已进入 `review`，会保留该核实状态。

1. 恢复准入并核实身份、范围、拒绝绑定及当前代次的类型检查。核对缺口前后的 Service UID、Binding、Finalizer、Claim 和实际 Incus 清单，包括已退出对象及槽外地址。隔离旧执行者，核实迟到与回滚，分别保留或结清每条争议。证据不足时继续阻塞。
2. 仅由授权运维者读取当前 Lease，以一次 JSON Patch 依次 test `/metadata/uid`、`/metadata/resourceVersion`、`/metadata/annotations/incus-lb.clemon.icu~1admission-gap`，值分别为本次核实的 UID、版本和完整的 `review-<事件 ID>`。不得解除 `open-` 状态的事件。全部匹配后仅 remove 最后一条路径。续租冲突时重新读取并确认仍是同一事件。禁止删除 Lease 或修改选主字段。
3. 复核控制器重新读取了责任清单。未观测到的缺口、记录失败且原进程消失或 Lease 丢失无法通过该标记排除，须在恢复写入前另行隔离核实。
