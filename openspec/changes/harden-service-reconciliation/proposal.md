# Proposal

## Why

本地故障注入复现了四种入口风险。换址恢复时可能漏关候选 VIP，已移除的地址族仍会更新后端，旧版来源限制注解会被忽略，缺少规则字段的 Incus 响应也可能被误认为已停转发。

## What Changes

- 在旧绑定覆盖新候选且清单不可用时，仍逐址核实已知线索，包括非法声明中可独立解析的范围内地址。仅在确认自有后关闭监听，清单不可用时保留重试。
- **BREAKING** 非空的 `service.beta.kubernetes.io/load-balancer-source-ranges` 与非空的 `spec.loadBalancerSourceRanges` 一样阻止开放监听。升级前须检查存量 Service。
- 实际地址族已移除但声明尚未同步时，前台调谐和后台回收均停止该族转发并暂留归属。撤回该族可确认由本控制器发布的 ingress，保留既有发布记录用于恢复。保留族继续按现有非法请求保护规则工作。
- Incus 单址响应的规则字段允许显式 null 和空数组。缺字段时不得推断已关闭或覆盖规则，清单和单址查询均区分身份与规则证据，身份可独立确认时仍允许按原合同删除。
- 修复后提取分族决策并固定现有发布记录的兼容性，保留单 worker、换址顺序和 Kubernetes 写入冲突保护。

## Capabilities

### New Capabilities

无。

### Modified Capabilities

- `incus-service-load-balancing` 扩展来源限制与地址族退出行为，明确恢复时的关闭依据、规则完整性和发布记录兼容要求。

## Impact

涉及 `internal/controller`、`internal/incus`、相关测试及 Service 和运维文档。无需变更 RBAC、部署参数、存储格式或依赖。保留已有指标口径，不增加 CIDR 过滤、多网络、自动分配或并发调谐。验收使用本地测试替身与 envtest，不包含共享环境部署。
