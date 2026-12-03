# 本地验证与现场验收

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
