# 由 Kubernetes Service 管理 Incus OVN 负载均衡器

## Why

Service 的 NodePort、可接流量的 worker 和本地就绪端点都可能变化。手工维护 Incus LB 会使入口继续指向过期后端，双栈时还可能只更新一个地址族。

## What Changes

- 通过 ConfigMap 配置部署目标和观察范围，使用挂载的 TLS Secret 连接 Incus，并支持通过 Kubernetes Lease 完成副本接管。
- 用专属 LoadBalancer class 和显式 VIP 声明入口，按地址族维护 Incus LB。
- 依据 Service、Node 和 EndpointSlice 的实际状态更新监听端口与后端，向使用者报告每族进度。
- 允许原地换址，新入口配置成功并公布后再释放旧地址。Local 某族无后端时保留 VIP 归属和状态，自动撤告该族精确路由列入现场验收。
- 首版仅为来源网段列表为空的 Service 开放入口，已接管的 Service 新增来源限制时停止自有入口转发。
- 以 Service UID 标记归属，支持重启、部分失败重试和删除清理。

## Capabilities

### New Capabilities

- `incus-service-load-balancing` 管理 Service 从声明入口到删除自有 LB 的生命周期。

### Modified Capabilities

## Impact

首版新增一个 Go controller，读写 Kubernetes API 和指定项目、网络的 Incus LB API。部署方提供入口节点选择器、VIP 允许范围及专用 TLS 身份。自动 IPAM、DNS 和路由器配置留在本变更范围以外。
