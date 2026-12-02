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

## 4. 现场验收（窗口待定）

- [ ] 4.1 在另行确认的 sea 窗口使用无 selector 的 Service 和两份独立 EndpointSlice，只清空并恢复 IPv6 端点，按设计中的 Local 场景核对精确前缀撤告与恢复、VIP 归属、Service 状态及两族 LAN 流量。以现场观测判定，保留结果和收敛时间。

### 2026-12-02 sea 数据面实测（4.1 部分验证）

在 sea-node-net 给无 selector 的双栈 Local Service 配置独立的 IPv4、IPv6 EndpointSlice。两族分别指向不同 worker 上的真实回显 Pod，监听 TCP 8080，实际 NodePort 为 30520。从 VLAN 99 的 Mac 经 OPNsense 发起新连接，后端看到该 LAN 客户端的对应地址。

| 阶段 | OPNsense 精确 BGP 路由 | LAN 新连接 |
| --- | --- | --- |
| 两族均有后端 | 172.24.33.10/32 与 fdef:45aa:4b75:1021::10/128 各有 3 条路径 | 两族分别到达 echo-01、echo-02 |
| 清空 IPv6 EndpointSlice，人工清空 IPv6 LB 转发 | /128 消失；/32 仍有 3 条路径。两个 Incus LB 均保留，IPv6 为 0 个监听、0 个后端 | IPv6 在 2 秒内未连通，IPv4 新连接成功 |
| 恢复 IPv6 EndpointSlice，人工恢复原 LB 转发 | 同一 /128 恢复 3 条路径；/32 仍有 3 条路径 | 两族新连接均成功 |

从发起 Incus 更新到首次观测撤告约 0.63 秒；恢复更新到观测到路由并成功连接约 0.66 秒。手工 LB 操作通过 Incus 管理端执行。没有运行 controller，Service ingress 发布、EndpointSlice 事件自动触发以及 controller 收敛耗时仍待验证。当前控制台入口终止 TLS，宿主 API 只允许 edge 来源，现有集群证书为自签叶证书。完整验收需提供可从 controller 访问的端到端 mTLS 入口、匹配的服务端信任配置及可维护目标 LB 的专用身份。
