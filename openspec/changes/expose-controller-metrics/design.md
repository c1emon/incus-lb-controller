# Design

## Context

manager 已使用 controller-runtime v0.25.3，当前关闭 metrics server。DesiredRules 按 Service 端口计算转发规则；ensure 在整族规则为空时发出事件。前台调谐处理持久绑定与退役地址，后台定期扫描预留并验证孤儿归属。

## Goals / Non-Goals

指标回答失败频率和当前影响范围，事件保留对象级细节。本次范围限于控制器可观察的状态；端到端可达性沿用工作负载监控。

## Decisions

| 指标 | 类型与标签 | 采样边界 |
| --- | --- | --- |
| controller_runtime_reconcile_errors_total | 框架 Counter，controller | Reconcile 返回错误时由框架计一次。业务拒绝即使正常返回，仍由既有 Condition 或 Warning 解释。 |
| incus_lb_controller_incus_api_errors_total | Counter，无标签 | 在实际 SDK 请求的错误处理处计一次，含前台和后台调用；排除按操作语义正常处理的缺失、进程退出取消及本地归属冲突。 |
| incus_lb_controller_listeners_without_backends | Gauge，family 为 IPv4 或 IPv6 | Service 有效端口与同一轮 DesiredRules 的可用端口按协议及端口号求差；换址期间新旧 VIP 共用同一监听器观察结果。 |
| incus_lb_controller_pending_cleanup_vips | Gauge，无标签 | 取前台已知待退役或删除目标与后台确认应回收对象的地址并集，输出基数。 |

**上游参考。** controller-runtime 已把调谐错误、结果和耗时注册到 manager 的注册表。本项目直接使用这些序列。MetalLB 分配器按地址池维护 IP 集合和族级汇总，运维文档通过关联到 Service 的事件诊断具体对象。这里借用集合去重和事件定位的做法；清理完成条件取自本项目的 Incus 归属规则。[controller-runtime 指标源码](https://github.com/kubernetes-sigs/controller-runtime/blob/v0.25.3/pkg/internal/controller/metrics/metrics.go) · [MetalLB 分配器](https://github.com/metallb/metallb/blob/main/internal/allocator/allocator.go) · [MetalLB 运维文档](https://metallb.io/troubleshooting/)

**采集入口。** 将 manager 的监听地址接到命令行参数 --metrics-bind-address，默认 127.0.0.1:8080，使用 0 关闭。使用 Pod 端口转发即可验收；需要集群采集时由部署方选择监听接口、限制该端口的网络访问并逐 Pod 抓取。抓取只读内存，沿用框架注册表和现有健康检查端口。

**状态更新。** 在调谐时按 Service UID 替换已确认的监听器集合，端口移除、删除及同名重建时清除旧贡献。对新缺失或持续缺失使用稳定原因的 NoEligibleBackends 事件，保留已有整族诊断。清理目标按归属身份跟踪与撤销，再按地址取并集，避免过期回调移除新持有者的记录。采集失败保留最后确认值，调谐和 API 错误计数提示观察可能滞后。

**选主。** 每个进程暴露自身的 Counter。获选后从已有缓存同步、受管 Service 的首次调谐及已有预留扫描建立对应 Gauge 的基线。空范围也能完成初始化；对初始对象跟踪已观察或已退出，积压基线还须完成首次归属核查。失去领导权时停止输出两个 Gauge。采用内存快照，无需新增 CRD、持久字段或抓取时的 API 请求。

## Risks / Trade-offs

事件有保留期限；运维文档提供按原因跨受管 namespace 查询事件的命令，持续故障可在后续调谐刷新事件。接管或初始读取失败会造成短暂的状态序列缺失，查询示例应保留这个未知状态。循环内重复计数会夸大故障，因此 API 错误在单个 SDK 请求的结果边界记录，外层重包装不再累加。
