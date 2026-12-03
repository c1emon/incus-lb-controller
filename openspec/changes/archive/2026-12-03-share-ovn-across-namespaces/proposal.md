# Proposal

## Why

多个业务 namespace 共用同一 Incus OVN 网络时，需要以网络为单位协调 VIP，并按 Service 身份独立回收监听。

## What Changes

- **BREAKING**：用可选的 services.watchNamespaces 列表替代 watchNamespace。省略或空列表表示全部 namespace，旧字段按未知字段拒绝启动。
- 将事件分发、VIP 等待者索引和重启回收扩展到配置的范围；继续使用一个部署、一份 Lease 和一个目标网络。
- 提供与指定列表、全集群两种模式相符的 RBAC 安装说明和清单。

## Capabilities

### Modified Capabilities

- `incus-service-load-balancing` 增加共享网络内的 namespace 选择、争用与隔离清理合同。

## Impact

涉及配置解析、manager 缓存、Service 调谐和恢复、Incus 清单过滤、RBAC、测试及安装文档。现有开发环境更新 ConfigMap 后重启。
