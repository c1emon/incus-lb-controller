# Service 与 Incus 对象的对应关系

## Context

仓库目前只有 OpenSpec 骨架。目标数据路径为 OPNsense → Incus OVN LB → worker NodePort → Cilium → Pod。一个 Service 可有两个 VIP，而 Incus 按网络及监听地址寻址，单次 API 操作只能改变一个对象。

## Goals / Non-Goals

首版用 Go、controller-runtime 和 Incus 官方 Go 客户端实现单部署目标的入口调谐。部署方提供项目、网络、每族允许范围、入口节点选择器、观察 namespace 和经服务端证书验证的专用身份。BGP 策略、现场 VIP 预留和 DNS 由管理员维护。

## Decisions

### 首版项目结构

仓库当前只有 OpenSpec 和项目技能。实施时采用单 Go 模块，沿用 Kubebuilder 的 manager 入口、控制器目录和部署清单布局。控制器使用 Kubernetes 原生 Service、Node 和 EndpointSlice，首版无需自定义 API 或 webhook。

| 拟建路径 | 职责 |
| --- | --- |
| `go.mod`、`cmd/main.go` | 固定依赖，读取配置，构造 Incus 客户端和 controller-runtime manager，注册监听并启动 |
| `internal/controller/` | Service 调谐、事件到 Service 的映射、逐端口后端选择、状态和 finalizer；测试与实现同包存放 |
| `internal/incus/` | 封装目标项目、网络及 LB 的官方客户端调用，处理归属、ETag、冲突和未找到；不决定 Service 状态 |
| `config/manager/`、`config/rbac/`、`config/default/` | Deployment、身份与权限、可组合的 Kustomize 入口 |
| `Dockerfile`、`README.md` | 构建 controller 镜像，说明配置、使用和清理顺序 |

Kubebuilder 的 v4 示例在 cmd/main.go 装配 manager，在 internal/controller 实现 reconcile。Cilium LB IPAM 将 Service 视图及相关测试与分配逻辑放在同一功能包，可借鉴其测试组织；本项目的归属仍由 Incus controller 管理。Incus Cluster API provider 单独组织 OVN LB 的读写，这里缩为一个 internal/incus 包。[Kubebuilder v4 示例](https://github.com/kubernetes-sigs/kubebuilder/tree/787494174c14a220a32fe5fa4c754badd0fbb06e/testdata/project-v4) · [Cilium 1.20.4 LB IPAM](https://github.com/cilium/cilium/tree/v1.20.4/operator/pkg/lbipam) · [Incus provider OVN 实现](https://github.com/lxc/cluster-api-provider-incus/blob/1a176ac02b821cd818466d284e3d656adbdf5df3/internal/loadbalancer/manager_ovn.go)

### 部署配置与副本

Deployment 通过 `--config=/etc/incus-lb-controller/config.yaml` 指定配置文件。将 ConfigMap 的 `config.yaml` 键只读挂载至该路径，将专用 Secret 的 `tls.crt`、`tls.key` 和 `ca.crt` 只读挂载至 `/var/run/incus-lb-controller/tls/`。Pod 通过卷读取凭据。以下是配置文件内容，地址、项目和 namespace 仅作示例。

```yaml
incus:
  endpoint: "https://incus.example.net:8443"
  project: example-project
  network: example-ovn
services:
  watchNamespace: lb-test
  allowedVIPCIDRs:
    - "192.0.2.40/32"
    - "2001:db8::40/128"
nodes:
  selector:
    incus-lb-controller.io/ingress: "true"
```

上述字段均必填。endpoint 须为带主机的 HTTPS URL，VIP 允许列表须含有效 CIDR，selector 是非空的标签等值映射。每个 Pod 启动时校验配置、CA 和客户端证书密钥对，Incus 连接校验服务端证书及主机名；部署方也可在 ca.crt 中显式信任经独立管理通道确认的自签服务端叶证书。错误信息只含字段名、文件路径或失败原因。更新 ConfigMap 或轮换 Secret 后滚动重启；变更管理范围前须按迁移章节清理。

副本数由 Deployment 的 `spec.replicas` 设置，默认示例为 1。所有副本均启用同一选主逻辑，在 **Deployment 所在 namespace** 竞争名为 `incus-lb-controller` 的 Lease。Pod 通过 Downward API 获取自身 namespace，Lease RBAC 授予此 namespace；业务观察范围来自 `services.watchNamespace`。同一部署各副本使用同一 Incus 身份、配置和 Lease，获选后启动调谐，失去领导权时终止调谐。接管者从持久绑定、Service 状态和 Incus 对象恢复进度。

### 用户声明

以下为两个独立的 Service 示例。文档地址仅用于展示格式；实际部署须填写已预留且符合允许范围的 VIP。省略 nodePort 交给 Kubernetes 分配。

```yaml
apiVersion: v1
kind: Service
metadata:
  name: web-v4
  annotations:
    incus-lb-controller.io/vips: "192.0.2.40"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb-controller.io/ovn
  ipFamilyPolicy: SingleStack
  ipFamilies: [IPv4]
  externalTrafficPolicy: Cluster
  selector: {app: web}
  ports:
    - {name: http, protocol: TCP, port: 80, targetPort: 8080}
```

```yaml
apiVersion: v1
kind: Service
metadata:
  name: web-dual
  annotations:
    incus-lb-controller.io/vips: "192.0.2.41, 2001:db8::41"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb-controller.io/ovn
  ipFamilyPolicy: RequireDualStack
  ipFamilies: [IPv4, IPv6]
  externalTrafficPolicy: Local
  selector: {app: web}
  ports:
    - {name: http, protocol: TCP, port: 80, targetPort: 8080}
```

按解析后的地址族匹配，支持 IPv6 优先的 Service。显式 VIP 使用一个 annotation。参考 Cilium，ingress 表达地址归属，地址请求是否全部满足由独立 Condition 表达。端点变化只影响转发和宣告。[Cilium LB IPAM](https://docs.cilium.io/en/stable/network/lb-ipam/)

### 控制器职责和来源限制扩展点

Incus controller 独立负责显式 VIP 的归属校验、OVN LB 和本 class 的 Service 状态。Cilium 负责从 NodePort 到 Pod 的转发。自动换址依据 Incus 已成功配置候选入口、Kubernetes 存在合格后端以及新地址成功写入 ingress。OPNsense 的前缀策略和路由接收由管理员负责，现场观测用于验收，运行时无需连接 OPNsense。

来源限制的实现占位在**生成各 VIP 的期望监听之前**。首版遇非空列表时记录不支持原因，对已绑定的自有入口生成空监听和空后端，对尚未创建的目标跳过创建。该分支应独立于其他输入校验的提前返回，以便已有 Service 即使同时带有无效 VIP，也能按持久绑定关闭旧转发。删除路径优先。ingress 和地址请求 Condition 继续表达地址归属，停转发失败通过事件报告并重试。

后续若支持来源过滤，可在同一处生成过滤要求，确认过滤生效后再开放监听。启用前应验证实际过滤点看到的客户端源 IP，并在 OVN → NodePort 路径上分别验证允许与禁止来源。Cilium 的 `bpf.lbSourceRangeAllTypes` 是可评估的部署选项，由集群管理员管理。[Cilium 1.20.4 来源网段说明](https://github.com/cilium/cilium/blob/v1.20.4/Documentation/network/kubernetes/kubeproxy-free.rst#loadbalancer-source-ranges-checks)

### 调谐与恢复

- 启动时入队已有 Service；Service 变化入队自身，EndpointSlice 变化按所属 Service 入队（标签变动同时处理旧、新归属），Node 变化触发受管 Service 重算。定期重查以发现 Incus 侧漂移。
- 校验完整声明后，通过带 resourceVersion 的写入把已接受绑定和 finalizer 一起持久化，再调用 Incus。原地换址时持久记录原地址和候选地址。重读最新请求并确认候选入口配置成功且有合格后端，再以带版本检查的状态写入切换 ingress。只有确认切换成功后才删除旧对象。同族上一轮清理结束前保留原记录并暂缓下一轮切换。合法缩减 ipFamilies 时清理被移除族的全部自有目标，其余族继续工作。重试或重启时核对请求、已发布地址和两端归属；请求再次变化时仅回收已失效且未公布的自有候选。绑定记录用于恢复，涉及外部写入时仍校验部署目标、允许范围和 Incus 对象的 UID/族标记；发现记录缺损或与现场矛盾时报告错误，保留清理线索。删除路径优先于普通输入校验。
- 后端按节点、地址族和端口生成，以稳定顺序比较；Ready 条件取 Node Ready=True，EndpointSlice ready 缺省按就绪处理，terminating=true 排除。读取目标项目 OVN 网络配置，分别取业务子网筛选 InternalIP，先按地址去重。网络读取失败时保留上次确认的配置并重试；无法确定业务子网时报告配置错误。按 Service 端口名和协议关联同族切片，单独计算每个监听的候选节点，实际转发使用该 ServicePort 的 nodePort。单个监听没有合格后端时移除该监听。仅当成功确认该族所有监听都没有合格后端时，保留该族 Incus LB 及 listen_address，清空 ports 和 backends；读取失败则重试。已有有效绑定的 Service 若端口配置变为无效，则撤下自有监听并报告错误，避免继续开放过期端口。
- 使用 Incus 的地址和端口独立字段。通过 user.* 配置标记 UID 和族；创建遇同址冲突则重读，更新使用读取所得 ETag。每项 ingress 写入 ipMode=Proxy。状态通过 status 子资源写入，冲突时重读并保留其他控制器的字段。
- 清理时逐个区分不存在、归他人和查询失败。删除 API 若无法将 UID/版本作为原子前置条件，读后删除仍有竞争窗口；同一项目、网络、VIP 池应由单一写入方管理，管理员重新分配 VIP 须等待清理结束。多个副本使用 leader election；这不能约束外部写入方。

### 评审场景

| 输入变化 | Incus 预期结果 | 用户能观察到的结果 |
| --- | --- | --- |
| 换址时新地址已被占用 | 继续维护旧入口，重试候选地址 | ingress 保留旧地址，请求条件为 False；切换成功后公布新地址 |
| 双栈创建，IPv6 首次因占用失败 | IPv4 创建一次；保留他人的 IPv6 对象，释放后补齐 | 先见 IPv4 和冲突事件，随后见两族 |
| Local 仅剩 IPv4 就绪端点 | 保留 IPv6 LB，清空其转发规则；恢复后重配原对象 | 两族 ingress 均保留，IPv6 报无后端，IPv4 继续转发 |
| 旧 Service 删除重试，地址已归新 UID | 重读归属，跳过新对象；其余旧绑定清理完毕 | 旧 finalizer 移除，新对象保持可用 |

## Risks / Trade-offs

- Incus 7.7 的前缀发布路径检查 OVN LB 的在线状态。保留 Incus 对象并清空转发规则后能否实际撤告，须以现场结果判定。若仍宣告，记录现场验收未通过，保留 VIP 归属并复核 Incus 行为。[Incus 7.7 路由发布](https://github.com/lxc/incus/blob/v7.7.0/internal/server/network/driver_ovn.go#L10264-L10295)
- Kubernetes 与 Incus 的更新无法组成事务。故障后从绑定、实际对象和归属标记恢复，按族修正 Service 状态。

## Migration Plan

首次实现以本地替身验证调谐，再由用户另定 sea 的 namespace、VIP、身份和窗口。撤销试用时先删除测试 Service，等 finalizer 完成清理，再停止控制器。变更管理范围前，在旧配置下清理受影响的 Service 和全部绑定；误改则先恢复原配置及权限，再完成清理。现场另用无 selector 的 Local 双栈 Service，手工维护标有同一 kubernetes.io/service-name 的 IPv4、IPv6 两份 EndpointSlice，填写独立的 managed-by、真实测试 Pod 地址、nodeName、ready 以及与 Service 匹配的端口名、协议和实际 Pod 端口。以两族均就绪建立基线，在 OPNsense 核对来自 Incus 的 /32、/128，在 LAN 发起两族新连接。只清空 IPv6 切片的 endpoints，保持 IPv4 切片和 Pod 就绪，核对该族 LB 归属和 ingress 保留、旧后端停止接收新流量、精确前缀自动撤告且另一族仍可达。恢复端点后核对同一精确前缀重新出现和 LAN 新连接成功。记录收敛时间与后端所见源地址，单独辨认已有覆盖路由。
