# 本地验证与现场验收

## VIP 保留与交接

2026-12-27，`main` 上尚未发布的 Claim 协议通过了[单节点 Incus OVN 验证](vip-validation.md#隔离-incus-验收记录)和[两轮 M3 同址交接](vip-validation.md#m3-联验记录)。M3 覆盖单网关 IPv4 TCP 静态 DNAT。两轮均未发现旧流量误投给后继服务，第二轮原后端在交接后仍收到一条旧连接数据。

下文的 sea 双栈记录来自更早版本。新版 Claim 的 UDP、IPv6 和多节点联测仍待验证。

## 本地测试

普通 Go 测试使用生成的证书、模拟的 Kubernetes 对象和本地 Incus HTTP 替身。以下命令运行包含双 manager 接管用例的全仓竞态测试。可通过 `KUBEBUILDER_ASSETS` 指定 envtest 目录，或在 PATH 中提供 `setup-envtest`。脚本会先检查 kube-apiserver 和 etcd 两个可执行文件。

```sh
./hack/test-envtest.sh
```

集成测试启动本地 API server 和 etcd，使用共享 Lease 和可注入清理失败的 Incus 替身。多 namespace 用例分别加载受限和全集群 RBAC，验证同名 Service 的 EndpointSlice 隔离、Node 地址变化、跨 namespace 的 VIP 交接，以及启动后新建 namespace 的 Service 接管。

2026-12-02 在 sea 使用单副本 controller、双栈 Local Service 和真实 LAN 客户端，验证了按族更新 OVN 转发、保留客户端源地址、IPv6 精确路由撤告与恢复。2026-12-03 使用双副本验证了换址中途的 leader 接管和两个 Service 之间的同址交接。观测时间与清理结果见 [现场验收记录](../openspec/changes/archive/2026-12-03-add-incus-service-load-balancer/tasks.md)。

本次首版本地验证使用 Go 1.27.4 和 Kubernetes 1.37.0 envtest。双 manager 测试使用示例 RBAC 对应的 ServiceAccount 身份，通过 API server 验证启动同步、端点迁移、Lease 接管和未完成的旧地址清理。已通过完整 Go 测试、内部包竞态检查、构建、go vet 及 Kustomize 渲染。linux/arm64 镜像已在本地构建，并在隔离网络下验证了帮助入口和缺少配置时的失败退出。

## 2026-12-04 sea 指标实机验收

候选提交为 `6379301`。从干净工作树构建 linux/amd64 镜像，在 sea 的两个 worker 各运行一个副本。两个 Pod 的 imageID 均与构建产物的 config digest `sha256:d49d4f95161d36f1a1ae6c6a1e6b36eb4736119d0b5d3799087711721a7aaa57` 一致。以下时间为北京时间。测试使用受限业务 namespace 和 sea 项目专用临时证书。sea-node-net 上的测试 VIP 分别为 A（172.24.33.10）、B（172.24.33.11）和 IPv6（fdef:45aa:4b75:1021::10）。

| 时间 | 场景 | 现场观测 |
| --- | --- | --- |
| 00:09:54–00:09:59 | 逐 Pod 转发默认指标端口，发布双栈 Service | 空范围时主副本两族监听器和积压均为 0，备用副本省略三个 Gauge 样本。发布后 IPv4、IPv6 精确路由各有 3 条有效路径，LAN 分别经两族 VIP 收到本次回显。 |
| 00:10:02 | 只移除 IPv4 EndpointSlice 的两个端口 | IPv4 缺后端监听器为 2，IPv6 为 0。Kubernetes events.k8s.io 同时保留 TCP/8443、TCP/8888 的独立 Warning，IPv4 TCP/8080 继续配置。 |
| 00:10:30–00:11:01 | 清理中接管 | 暂时撤销测试 ServiceAccount 对 Service 状态的 update 权限，删除独立持有 B 的 Service。原主与接管的原备用副本均报告 IPv4=2、IPv6=0、积压=1。补起的备用副本省略 Gauge。此阶段 Incus 错误为 0，调谐错误增加。恢复权限后 finalizer 释放，积压降至 0。 |
| 00:11:11–00:11:13 | 中断测试专用 Incus 透传，同时恢复 EndpointSlice | 读取失败时保留 IPv4=2；同一副本的 Incus 错误计数从 0 增至 24，调谐错误从 9 增至 17。恢复透传后两族 Gauge 均为 0。读数为窗口采样，包含重试。 |
| 00:11 | 关闭指标与显式空地址 | 独立测试 Pod 使用 `--metrics-bind-address=0` 时 Ready，回环指标连接被拒绝。使用显式空值时经端口转发可抓取，另一个 Pod 可以访问其 8081 就绪探针，直连其 Pod IP 的 8080 被拒绝。 |
| 00:11:17–00:12:55 | 损坏绑定后退出管理，再移除绑定和 finalizer | B 的监听已关闭，Incus 对象仍在。积压在相隔 69 秒的两次抓取中均为 1。移除测试 Service 的绑定和 finalizer 后仍为 1，后台回收 B 后降至 0。B 的精确路由为 0，另一个 Service 的双栈 VIP 各保留 3 条有效路径，LAN 回显正常。 |
| 00:13:09–00:13:14 | VIP 已释放，旧绑定仍在，后续读取失败 | 暂时撤销测试身份对 Service 对象的 update 权限。Incus 已无 B，正在删除的 Service 仍带 finalizer 且绑定仍指向 B，此时积压为 0。中断测试透传并触发重试，Incus 错误从 27 增至 33，积压仍为 0。恢复链路和权限后 Service 正常删除。 |

本轮在真实集群制造了状态写入拒绝和测试链路中断。创建后立即回读 404、DELETE 超时但服务端已删除的精确时序，证据来自本地 Incus HTTP 替身及定向回归。

00:14 清场复核完成。sea-node-net 的 LB 和 forward 数均为 0，三个测试前缀的精确路径均为 0。两个测试 namespace、集群级测试 RBAC、节点标签、临时 Incus 信任项、edge-b 透传及回程规则和两台 worker 的候选镜像引用均已清除。5 个节点全部 Ready，原有双栈 API VIP 的 `/readyz` 均返回 `ok`。

## 2026-12-04 sea 多 namespace、清理指标与节点告警验收

北京时间 19:34–19:39，测试提交为 `957d38fcd7a879586e6c9c9e794b19186d6a5a25`。在开发机上用 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` 交叉编译，按仓库的 scratch 运行阶段打包。两个 sea worker 均从本次本地归档导入镜像，控制器 Pod 分置两台 worker，使用 `imagePullPolicy: Never`。两个 Pod 的 imageID 与归档中的 config digest 一致，均为 `sha256:fa25226c275b83bd481f9a45900fa262067e80ec5448bbbec4aa9d17097506a8`。

现场使用受限模式、两个业务 namespace、sea 项目专用临时证书和 sea-node-net。测试地址为 A（172.24.33.10）、B（172.24.33.11）和 V6（fdef:45aa:4b75:1021::10）。转发检查从 VLAN 99 发起，并在 OPNsense 独立读取精确 BGP 路径。以下为本轮实测。

| 场景 | 现场结果 |
| --- | --- |
| 跨 namespace 同名 Service | blue、green 各建一个名为 web 的 Service。不同 VIP 分别返回对应颜色，Incus 归属 UID、namespace、实际 NodePort 和 worker 一致。删除 blue 后，green 的 LB 对象及 LAN 回显保持原值。 |
| 共享 VIP 冲突和交接 | 等待方显示 VIPConflict，ingress 为空。先删等待方，持有方继续转发；重建等待方再删持有方，等待方无需修改即获得 B，LAN 回显从 green 变为 blue，LB 所有者变为等待方 UID。 |
| 双栈多端口与来源限制 | 两族的 8080、8443 均可访问；移除 IPv4 的 8443 后，缺后端计数为 IPv4=1、IPv6=0，并产生对应端口的 Warning。删除整个 IPv6 切片后只有 /128 撤告，IPv4 的 8080 继续转发。两个切片恢复后缺后端计数归零。设置非空 loadBalancerSourceRanges 后，两族 LB 保留归属、监听清空、精确路由均撤回。解除限制后遇到一次读取目标网络超时，约 31 秒后观察到两族重新宣告并返回 blue。 |
| 未确认候选与接管 | green 竞争已归 blue 的 A；中断测试专用 Incus 透传后，将 green 的申请改为 B。Incus 中 green 的对象数为 0，原主的清理积压为 0。此时删除 leader，接管副本在 Incus 不可达期间省略积压指标，blue 的双栈 LAN 回显继续成功。恢复透传后，green 获得 B、返回 green，积压为 0。故障期间新启动的替补 Pod 因 Incus 连接被拒而重启，链路恢复后两个 worker 的副本均 Ready。 |
| 已确认清理与接管 | 临时移除本次测试角色对 Service status 的 update 权限，再删除持有 B 的 green Service。B 的对象和 finalizer 均在，原主与接管副本先后报告积压 1。恢复权限后 Service 和 B 释放，积压降至 0，blue 的 IPv4、IPv6 各有 3 条有效精确路径。 |
| 换址、缩族与切片改挂 | 同一 UID 的双栈 Service 从 A 换到 B，IPv6 保持可用。从 Local 改为 Cluster 后，IPv4 后端由 worker-01 扩到两个 worker，改回 Local 后只剩 worker-01。缩为 IPv4 单栈后只撤回 /128。将同一 IPv4 切片从旧 Service 改挂到新 Service 后，旧 VIP 的监听清空并撤告，新 VIP 两个端口均恢复，缺后端计数为 2。 |
| 输入拒绝 | 将已发布 Service 改为请求 CIDR 外地址，观察到 InvalidVIPRequest，原 VIP 仍可访问，Incus 没有创建越界地址。使用相同镜像启动独立 Pod，配置中同时指定布尔键 true 和字符串键 'true'，控制器以退出码 1 拒绝启动。 |
| UDP 与节点标签变动 | 从 LAN 向 A:8080 发送随机 UDP 内容并收到原样回包；Incus 将 UDP 流量转发到 worker-02 的实际 NodePort 32020。移除该节点的测试入口标签后，监听清空、/32 撤回，UDP 探测超时。加回标签后恢复 3 条有效路径和 UDP 回显。 |

**节点告警使用单独的现场验证路径。** 在 sea-worker-01 运行由同一提交编译的定向测试程序，使用真实 client-go broadcaster 和 sea 的 events.k8s.io API。节点地址、Service 和 Incus 子网由测试夹具提供，测试账号仅有 blue namespace 的 Event 权限。实际读取到 7 条节点告警系列：无关 Node 版本更新继续累计，IPv4 匹配地址从 0 变成 2 时产生新正文，子网从 /16 改为 /24 时生成新系列，IPv6 保持独立。此次没有改写现有 sea 节点的 InternalIP 或 OVN 业务子网。

本地使用 API server、etcd 和 Incus 替身运行全仓竞态测试，四个 Go 包均通过。现场接管用例观测了指标从省略到输出的变化；最后一个候选仅由后台点查确认、且前台尚未重试的精确先后顺序，由本地调度回归覆盖。

19:41 清场复核：sea-node-net 的 LB 和 forward 均为 0，A、B、V6 的精确路径均为 0。三个测试 namespace、集群级测试 RBAC、worker 测试标签和测试镜像引用、Incus 临时信任、edge-b 的透传监听及两条回程规则均已清除，本地临时客户端私钥已删除。原有 5 个节点全部 Ready，控制面两个 API VIP 的 /readyz 均返回 ok。

### 同日 20:04–20:09 目标网络读取超时复测

复用同一 linux/amd64 镜像和 edge-b 透传，在 sea-worker-01、sea-worker-02 分别担任 leader 时各做 6 轮。每轮先设置来源限制，确认两族监听清空、精确路由撤回，再解除限制，依次检查两族监听、精确路由及 VLAN 99 到两个 VIP 的 8080、8443 回显。两组各有一轮加入 40 秒操作间隔。整个复测期间保留代理连接，未注入故障。

12 轮均恢复。从发出解除限制的补丁到观察到两族监听恢复用时 0.97–2.73 秒，到完成路由及四个 LAN 探测用时 2.06–31.91 秒。最慢一轮的监听在 2.63 秒时已恢复，该轮未分别计时后续路由和四个探测。两个 leader 的 Incus API 错误计数均为 0，业务 namespace 无 IncusOperationFailed 事件。

在 sea-worker-02 上另按上次顺序变更 EndpointSlice 和来源限制。部分监听阶段一次 IPv4 LAN 请求在 3 秒超时，保留现场后继续执行，随后 IPv4 返回 blue。最终解除来源限制后，路由检查用时 1.48 秒，两族各有 3 条有效路径，两个 VIP 的 8080 均返回 blue。此次未复现读取目标网络超时。同期 io 上仍有 129 条 vsock 关闭告警，无法据此推断上次 HTTP 请求超时的原因。

## 2026-12-13 sea 调谐与恢复回归

基于 [调谐加固变更](../openspec/changes/archive/2026-12-13-harden-service-reconciliation/tasks.md) 完成后的 `63d01f1`，在 sea K3s v1.36.6+k3s1 的两台 amd64 worker 上运行双副本。现场已有全局控制器。临时构建只替换了 class、VIP 和绑定注解、finalizer、两个状态条件的域名前缀，使用独立 Lease、受限 RBAC、独立测试 namespace 和 3 个空闲 VIP。未替换现网镜像，本次结果不覆盖原始发布镜像的升级过程。

08:07–08:11（UTC+8）对 Local Service 采集 18 组快照。每组同时核对 Service、Incus LB、OPNsense 精确 BGP 路径和 LAN 到 TCP 8080 的新连接。A、B 表示两个 IPv4 VIP，另有一个 IPv6 VIP。下表的可达表示收到测试后端的特定回显，撤告表示对应前缀路径数为 0 且新连接在 2 秒内未成功。

| 场景 | 现场结果 |
| --- | --- |
| 双栈与来源限制 | 初始两族各有 3 条路径并可达。分别单独设置 spec 来源限制与旧注解，两族均撤告，Incus 返回的 ports 和 backends 都为 null。两种限制并存后只清除一项仍保持关闭，重复调谐期间未观察到测试 LB 更新事件。清除全部限制后两族恢复。 |
| 双栈缩减与恢复 | 保留双栈 VIP 注解，实际缩减为 IPv4，同时把 NodePort 从 31781 改到 31681。A 使用新端口且可达。IPv6 预留保留，监听清空，ingress 移除并撤告，条件报告 InvalidVIPRequest。恢复双栈后两族均使用 31681 并可达。 |
| 换址与状态写入失败 | A → B 后 A 释放，B 和 IPv6 可达。仅撤销测试控制器对 services/status 的写权限，再申请 B → A。此时状态仍发布 B，绑定中 A 为候选，**A 和 B 均可达**。因此不能从 ingress 缺少某个 VIP 推断该地址已停止转发。 |
| leader 接管 | 删除测试 leader 后添加旧来源限制注解。另一台 worker 接管时状态写入仍受阻，3 个入口均清空监听并撤告，状态仍保留旧值。恢复写权限后报告来源限制，解除限制后 A 与 IPv6 恢复，B 释放。 |
| 删除与后台回收 | 正常删除释放两族 LB。同名新 Service 以新 UID 建立双栈入口。确认限制已关闭监听后，停止测试控制器，移除测试对象的绑定和清理 finalizer 再删除 Service。重启前两份空预留仍存在，重启后后台扫描将其回收。 |

清场后 3 个测试 VIP 均无地址分配或精确路径。原有 4 个业务 Service 的双栈 ingress 保持不变，8 个 Incus LB 与基线一致，forward 数为 0。临时 namespace、集群级 RBAC、Incus 信任项和两台 worker 的候选镜像引用已清理。原控制器 2/2 就绪，6 个节点 Ready，双栈 API VIP 的 /readyz 均返回 ok。以上为分阶段采样，未测量接管期间的连续可达时间。残缺响应、清单超时与精确的状态写入冲突仍由本地测试覆盖。
