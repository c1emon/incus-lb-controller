# Design

## Context

当前缓存、Node 事件、等待者查询和孤儿回收均使用单个业务 namespace。Incus 预留已有部署身份、namespace、Service 名称和 UID 标记。

## Goals / Non-Goals

本次交付两种观察范围、跨 namespace 的 VIP 接手及清理隔离。指标、发布流水线和多网络另行推进。

## Decisions

- 启动时校验列表并形成统一范围判断。空列表使用全集群缓存，指定列表使用 controller-runtime 的多 namespace 缓存。保留严格 YAML 解析，显式拒绝旧字段，避免拼写错误导致意外扩大范围。
- Node 变更和 VIP 释放查询整个受管缓存；EndpointSlice 始终以事件自身 namespace 和 Service 名组成键。仍使用单个 Lease 和串行调谐队列。
- 使用一个独立的周期性回收请求，即使没有 Service 也执行。按目标网络列举预留，再按部署身份、完整所有者、允许 namespace 和 CIDR 筛选。对单个 Service 的操作继续要求具体的非空 namespace；避免将空所有者字段解释为通配符。
- 用 ClusterRole 定义应用资源权限，指定列表模式在每个入选 namespace 用 RoleBinding 授权，全集群模式使用 ClusterRoleBinding。选主权限保留在控制器 namespace。

## Risks / Trade-offs

收窄范围前先在原授权下清理即将移出的 Service 并等待 finalizer 和预留释放，否则后续回收失去权限。首次使用全集群模式需授予全集群 watch 权限。示例保留显式单元素列表，方便沿用受限安装。
