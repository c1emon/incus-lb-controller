# Proposal

## Why

运维人员需要知道控制器何时无法应用变更、哪个地址族有监听器失去后端，以及仍有多少 VIP 等待清理。目前指标服务关闭，同族其他端口仍可用时，现有事件也无法定位失去后端的端口。

## What Changes

- 提供 Prometheus 抓取入口，区分 Service 调谐失败与 Incus 请求错误。
- 按地址族汇总无合格后端的监听器，通过受影响 Service 的事件定位协议和端口。
- 按 VIP 汇总尚未完成的清理，包含后台确认应回收的遗留对象，覆盖重试和选主接管。

## Capabilities

### New Capabilities

- `controller-metrics` 定义采集方式、指标语义及相关诊断事件。

### Modified Capabilities

## Impact

涉及 manager 入口、Service 调谐、Incus 客户端、后台回收及运维文档。使用现有 controller-runtime 指标注册表。发布流水线和端到端流量探测另按路线图推进。
