# Proposal

## Why

v0.3.0 把 VIP 的存续绑在 Service UID 上。网关失联时，删除 A 会让等待者 B 有机会接管仍有旧公网映射的地址，管理员也无法在 Service 创建前占住 VIP。

## What Changes

- 由 LB 定义集群级 `VIPReservationClaim`，共用一份 API 支持提前预留和已分配端点保护。Service 选择地址，Claim 限制使用资格，Incus 实际占址。
- **BREAKING** 类名改为 `incus-lb.clemon.icu/ovn`，同域下的 `vip4`、`vip6`、`vip4-claim`、`vip6-claim` 取代 `vips`。各族独立解析，同族只能选一个来源。同步切换绑定、Finalizer、Condition、节点标签、索引与 Incus 归属标记。
- 保留整址互斥。已知的合格新申请互斥时全部等待。原 Service 退出时清空旧转发，仍有保护则原地留下空 LB。按 Claim UID 独立确认、恢复与释放。撤销失效转发不依赖发现新后端。关闭错误转发时在原 Incus 保留条目中区分已确认失效和待核实情况。
- **BREAKING** 协作切换到 LB 提供的新 API，不兼容旧 `VIPReservation`。外部消费者核清风险后发出不可撤销的释放请求，确认后自行移除 Finalizer 并删除原对象。
- 两套标准 Kustomize 安装均包含 Claim CRD、RBAC 和准入策略。外部消费者按需授权并由 API Server 强制隔离。受信 LB 部署在调谐时核实各自归属。独立 LB 不依赖 NAT 或网关。

## Capabilities

### New Capabilities

- `vip-reservation-claims` 管理预留身份、权限、持久化、显式确认与释放、故障恢复及部署边界。

### Modified Capabilities

- `incus-service-load-balancing` 修改分族输入、竞争、发布、换址和清理合同，覆盖保留与 Service 的独立存续。
- `controller-metrics` 明确 Service 已解除绑定但保留空 LB 时，何时结束该 Service 的清理积压。

## Impact

范围为本仓库 API、`cmd`、`internal/controller`、`internal/incus`、安装材料、测试和使用文档。依据见[需求讨论稿](../../../../docs/vip-reservation.md)。External NAT 的协议切换需要另一仓库同步，M3 须使用隔离环境。旧版清理和新建须分开进行。无自动迁移、共享 VIP、地址池、额外存储或跨集群锁。
