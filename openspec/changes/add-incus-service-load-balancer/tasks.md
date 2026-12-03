# 首版实施任务

## 1. 接管与声明

- [x] 1.1 按设计目录建立单 Go 模块、cmd/main.go 和 controller 入口，接入部署配置及 TLS 校验；用 go build ./... 和非默认配置、缺少必填字段、非法 CIDR、证书密钥不匹配的启动用例验证。
- [x] 1.2 实现 class、观察范围、VIP 和端口校验；用设计中的两份 Service 示例和越界、错族、缺少 NodePort 用例验证，并在使用说明记录声明和换址方式。

- [x] 1.3 在期望监听生成前处理 `loadBalancerSourceRanges`；验证缺省和空列表正常、非空首次声明不创建、运行中新增限制后所有自有监听关闭（覆盖换址中的候选地址与失败重试），以及清空限制后按最新状态恢复。

## 2. 监听与外部对象

- [x] 2.1 实现按族选择 Cluster/Local 节点与生成各端口后端；以两节点双栈用例验证单族端点清空、节点失去 Ready 和逐端口切片不对称、单个未命名端口及多网卡零个/一个/多个地址匹配。
- [x] 2.2 接入 Incus 客户端、归属检查和带 ETag 的更新；用 API 替身验证同址冲突、版本冲突、空后端时保留地址并清除转发规则、端点恢复后重配。

## 3. 生命周期与运行

- [x] 3.1 实现首次绑定、finalizer、事件、地址请求 Condition 和按族更新 status；以双栈部分成功、换址冲突保旧、切换前后重启、A→B→C 清理超时跨重启、双栈降单栈、地址归他人和清理超时用例验证，并断言每项 ingress 的 ipMode=Proxy。
- [x] 3.2 接入三类资源事件、启动同步、定期重查和 leader election；用本地控制器集成测试验证启动前已有 Service 与端点迁移都能触发重新调谐。以两个 manager 共用一个 Lease 和 Incus 替身，验证仅主副本写入，以及换址发布后退出时备用副本接管清理。
- [x] 3.3 记录收窄范围前清理及误改后恢复原配置的流程，用收窄 CIDR 后恢复配置并删除的用例验证 finalizer 可完成。提供最小运行配置、所需 RBAC 及专用 Incus 身份的配置说明；核对 ConfigMap、Secret、--config、Downward API 与 Lease RBAC 的路径及 namespace 一致，运行 go test ./... 和 go build ./...，记录本地验证范围。

## 4. 现场验收

- [x] 4.1 在另行确认的 sea 窗口使用无 selector 的 Service 和两份独立 EndpointSlice，只清空并恢复 IPv6 端点，按设计中的 Local 场景核对精确前缀撤告与恢复、VIP 归属、Service 状态及两族 LAN 流量。以现场观测判定，保留结果和收敛时间。

### 2026-12-02 sea 数据面实测（4.1 部分验证）

在 sea-node-net 给无 selector 的双栈 Local Service 配置独立的 IPv4、IPv6 EndpointSlice。两族分别指向不同 worker 上的真实回显 Pod，监听 TCP 8080，实际 NodePort 为 30520。从 VLAN 99 的 Mac 经 OPNsense 发起新连接，后端看到该 LAN 客户端的对应地址。

| 阶段 | OPNsense 精确 BGP 路由 | LAN 新连接 |
| --- | --- | --- |
| 两族均有后端 | 172.24.33.10/32 与 fdef:45aa:4b75:1021::10/128 各有 3 条路径 | 两族分别到达 echo-01、echo-02 |
| 清空 IPv6 EndpointSlice，人工清空 IPv6 LB 转发 | /128 消失；/32 仍有 3 条路径。两个 Incus LB 均保留，IPv6 为 0 个监听、0 个后端 | IPv6 在 2 秒内未连通，IPv4 新连接成功 |
| 恢复 IPv6 EndpointSlice，人工恢复原 LB 转发 | 同一 /128 恢复 3 条路径；/32 仍有 3 条路径 | 两族新连接均成功 |

从发起 Incus 更新到首次观测撤告约 0.63 秒；恢复更新到观测到路由并成功连接约 0.66 秒。手工 LB 操作通过 Incus 管理端执行。没有运行 controller，Service ingress 发布、EndpointSlice 事件自动触发以及 controller 收敛耗时仍待验证。当前控制台入口终止 TLS，宿主 API 只允许 edge 来源，现有集群证书为自签叶证书。完整验收需提供可从 controller 访问的端到端 mTLS 入口、匹配的服务端信任配置及可维护目标 LB 的专用身份。

### 2026-12-02 sea controller 端到端验收

使用提交 `403b5f0` 的 linux/amd64 单副本 controller，在 K3s v1.36.6+k3s1 上通过 edge-b 临时 TCP 透传连接 Incus。专用客户端身份限制在 sea 项目；controller 显式信任由管理端取得的自签服务端证书，按主机名 io 验证。Service 为无 selector 的双栈 Local 模式，端口 8080，NodePort 30271。IPv4、IPv6 EndpointSlice 分别指向两台 worker 的真实回显 Pod。

| 操作 | controller、Incus 和 Service | OPNsense 与 VLAN 99 LAN |
| --- | --- | --- |
| 建立基线 | 自动创建两个归属标记与 Service UID 一致的 LB，每族 1 个监听、1 个后端；两项 ingress 均为 Proxy，请求条件为 True | IPv4 /32、IPv6 /128 各 3 条 BGP 路径；连接分别到达两台 worker，Pod 看到 LAN 客户端源地址 |
| 仅清空 IPv6 EndpointSlice | IPv6 LB 保持归属，监听与后端清零，产生 NoEligibleBackends 事件；双栈 ingress 和请求条件保持 | 从发起切片更新到首次看到 /128 撤告约 1.05 秒；IPv6 新连接超时；IPv4 /32 保有 3 条路径 |
| 恢复原 IPv6 EndpointSlice | 同一 VIP 自动恢复 1 个监听、1 个后端 | 从发起切片更新到确认 /128 恢复 3 条路径并成功建立 IPv6 新连接约 0.94 秒；跨撤告与恢复采样的 14 次 IPv4 新连接全部成功 |
| 删除 Service | controller 完成 finalizer 清理，目标网络的 LB 数为 0 | 两个精确前缀均消失 |

时间为单次观测值，包含 kubectl、SSH 查询或 LAN 请求耗时。测试只操作 EndpointSlice 和 Service，LB 变更全部由 controller 执行。多副本接管另由本地 envtest 覆盖。

验收后已删除测试 namespace、临时集群 RBAC、节点标签、测试镜像和专用 Incus 信任项。edge-b 的临时监听及回程规则已撤除，Nginx 原配置经比对恢复，原有 API 的双栈连通已复核。

### 2026-12-03 sea 双副本换址与 Service 交接验收

在 sea K3s v1.36.6+k3s1 的两台 worker 各运行一个从 `57cb9b8` 构建的 linux/amd64 controller 副本。通过 edge-b 临时 TCP 透传和仅限 sea 项目的客户端证书访问 Incus。用独立 EndpointSlice 指定双栈 Local Service 的实际后端，从 LAN 对 8080/TCP 发起新连接，在 OPNsense 只读核对精确 BGP 前缀。IPv4 A、B 分别为 `172.24.33.10`、`172.24.33.11`，IPv6 为 `fdef:45aa:4b75:1021::10`。

| 操作 | Service 和 Incus 观测 | 路由和 LAN 观测 |
| --- | --- | --- |
| 建立基线，临时 Service 占住 B | 双栈 Service 发布 A 和 IPv6，临时 Service 取得 B，B 没有后端 | A 和 IPv6 各有 3 条有效路径，B 无精确前缀。两族请求分别返回 echo-01、echo-02 |
| 将 IPv4 请求从 A 改为 B，删除持有 Lease 的 Pod | 删 Pod 前已观测到绑定 current=A、candidate=B、VIPConflict，原双栈 ingress 保留。原备用 Pod 接手 Lease 后删除占位 Service。新 leader 完成发布与退役，绑定仅余 B 和 IPv6，两项 Condition 均为 True，Incus 仅余两个对应 LB | A 的 /32 撤告，B 的 /32 和 IPv6 的 /128 各有 3 条有效路径；B 返回 echo-01。从变更请求前至换址完成的约 21 秒中，81 次 IPv6 新连接均返回 echo-02 |
| 第二个 Service 申请 B，确认 VIPConflict 后删除持有者 | 原 Service 完成 finalizer 清理并消失。等待方发布 B，ipMode 为 Proxy，两项 Condition 均为 True。目标网络仅余一个 LB，UID 与等待方一致，后端为 sea-worker-02 | 仅 B 有精确前缀（3 条有效路径），同一 B 上的新连接改为返回 echo-02 |
| 删除等待方 | finalizer 完成，目标网络 LB 数为 0 | A、B、IPv6 精确路径数均为 0，最长前缀查找分别命中 IPv4 或 IPv6 默认路由 |

本次通过删除 leader Pod 验证副本接管，采样结果限于本次窗口。已清除测试 namespace、集群级 RBAC、节点标签、专用信任项、edge-b 临时监听与单条策略路由。未修改 OPNsense 配置。两台 worker 和本机的测试镜像标签均已清理。清场后使用原有 IPv4、IPv6 API VIP 分别访问 Kubernetes `/readyz`，两者均返回 `ok`。

### 2026-12-03 sea 在 b03e477 上的恢复与数据面复验

从 `b03e477` 构建的 linux/amd64 controller 通过 edge-b 的临时 mTLS 透传访问 Incus。两副本分布在 sea 的两台 worker。测试使用双栈 Local Service、真实回显 Pod 和 8080/TCP。下表中的 A、B 和 IPv6 VIP 分别为 `172.24.33.10`、`172.24.33.11` 和 `fdef:45aa:4b75:1021::10`。路由数字取自 OPNsense 的精确 BGP 前缀，回显从 LAN 发起。

| 场景 | 现场观测 |
| --- | --- |
| 基线、移除及恢复 IPv6 EndpointSlice | 两族均发布 Proxy ingress，各有 3 条有效路径，分别返回 echo-01、echo-02。移除切片后 IPv6 监听与后端清零、/128 撤告，双栈 ingress 和请求满足条件保留，IPv4 仍返回 echo-01。恢复切片后 IPv6 的 3 条路径和回显恢复。 |
| B 已由占位 Service 持有时申请 A→B，删除 leader Pod | 观察到 current=A、candidate=B，原备用副本取得 Lease。删除占位 Service 后 B 成为 current，A 撤告，B 返回 echo-01。测试窗口内 96 次 IPv6 新连接均返回 echo-02。 |
| 恢复仅含 IPv4 candidate=A 的旧检查点，而 B 仍在转发 | 暂停两副本，在测试 Service 内构造旧绑定并移除 IPv4 发布证据，保留 IPv6 证据。恢复前已实查 Incus 中 B 和 IPv6 各有 1 个监听。重启后只余 A 和 IPv6，两个条件均为 True，B 精确路由为 0，A 和 IPv6 各有 3 条路径且能回显。该场景验证最终收敛，未对两个 Incus 写入之间逐瞬间采样。 |
| 加入来源限制，在限制生效时缩为 IPv4 单栈 | 两个自有 LB 均保留归属、监听和后端清零，两个前缀撤告。移除 IPv6 后只余关闭的 A，Service ingress 只含 A。解除限制后 A 恢复监听、3 条路径及 echo-01 回显。 |
| 不同 Service 交接同一 IPv4 | 等待方因 A 遇到 VIPConflict，同时已成功发布 IPv6。删除原持有者后，A 的 Incus UID 与等待方 Service 一致，实际回显从 echo-01 变为 echo-02，两项 Condition 恢复 True。 |

额外从 edge-b 自身直连同一测试 Service，IPv4 返回 HTTP 200，IPv6 TCP 握手超时。同步抓包期间，OPNsense 的 vlan0030 收到这次 IPv6 连接的 4 个 SYN，pflog0 对同一四元组记录 4 次入站阻断，命中 PF 的 IPv6 默认拒绝规则。此时 IPv6 VIP 的 /128 路由仍在，worker-02 未收到对应请求，LAN 来源仍能访问 IPv6 VIP。edge-b 的控制面 mTLS 透传在本轮正常工作。验收未调整 OPNsense 放行策略。

清场后 sea-node-net 的 LB 数为 0，三个测试前缀的精确路径数均为 0。两个测试 namespace、集群级 RBAC、节点标签、客户端信任项、本轮镜像、edge-b 临时监听与回程规则均已清理。5 个节点全部 Ready，原有 IPv4、IPv6 API VIP 的 /readyz 均返回 ok。

### 2026-12-03 sea 最终复验（1d950f7）

两台 worker 各运行一个从 `1d950f7` 构建的 linux/amd64 副本，经 edge-b 临时 mTLS 透传访问 Incus。使用上述 A、B 和 IPv6 VIP，从 LAN 新建 TCP 连接验证后端，在 OPNsense 读取精确路由。测试前 5 个节点均 Ready，sea-node-net 无 LB，三个测试前缀均未宣告。

- **损坏绑定时的关停与归属隔离。** 测试 Service 已通过 A、IPv6 转发，另一 Service 通过 B 转发。将测试 Service 的绑定改为无效的 `{}`，同时设置非空来源网段。A 和 IPv6 的自有 LB 均保留，监听与后端清零，两个前缀撤告。Service 保留 finalizer 并报告 `OwnershipUnknown`。另一 Service 的 B 仍有 3 条有效路径，返回 echo-02。恢复原绑定并解除限制后，两族路由与回显恢复。此次验证数据面及归属结果，本地定向测试另核对 Store 调用次数，现场未统计 HTTP 请求数。
- **按族撤告与主备换址。** 删除 IPv6 EndpointSlice 后，双栈 Proxy ingress 保留，IPv6 /128 从 3 条有效路径降至 0，IPv4 仍返回 echo-01。恢复切片后 IPv6 路由与回显恢复。B 被占用时发起 A→B 换址并删除 leader Pod，原备用副本接管后完成换址，A 撤告，B 发布并返回 echo-01。换址窗口内 88 次 IPv6 新连接全部返回 echo-02。
- **旧检查点、缩族和跨 Service 接管。** 暂停两副本，构造仅记 candidate=A 的 IPv4 检查点并清除 IPv4 发布证据，确认 Incus 上 B 仍在转发。恢复后 B 退役，A 和 IPv6 均发布且可达。在来源限制生效时缩为单栈，IPv6 LB 被清理，解除限制后 A 恢复。另一 Service 申请 A 时先报告 VIPConflict，同时独立发布 IPv6。删除原持有者后，A 的 Incus UID 与等待方一致，LAN 回显由 echo-01 变为 echo-02，等待方两项 Condition 均为 True。

首轮为占位 Service 开通 B 的监听后，首次 LAN 请求在 3 秒内未收到响应。当时尚未采样 B 的精确路由。随后确认 /32 已有 3 条有效路径，复测返回 echo-02；本次观测无法单独判定首次超时的原因。

清场后 sea-node-net 的 LB 数和三个测试前缀的精确路径数均为 0。两个测试 namespace、集群 RBAC、节点标签、两台 worker 和本机的测试镜像、edge-b 临时监听与回程规则、临时证书及 Incus 信任项均已清理。原有 IPv4 和 IPv6 API VIP 的 /readyz 均返回 ok，5 个节点全部 Ready。本轮只读查询 OPNsense 路由。
