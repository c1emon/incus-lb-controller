## Why

现有控制器从公开回执、监听顺序和分散的归属检查推断保护责任，切主后可能无法区分首次处理与历史丢失。Incus 写出到记录异常之间也存在失去未决线索的窗口，需在 M3 联验前明确恢复边界。

## What Changes

- 分别推导请求历史、整址责任和端点影响。按动作校验证据，所有入口共用决策。
- 同一次 Status 更新维护公开回执和内部进度。为提前 Release 增加可跨切主核验的初始凭据。
- **BREAKING** 新建 Explicit 申请须携带受准入保护的初始注解，LB 仅能按协议单向消耗它。旧测试协议先由原版本安全清理，再直接切换。新版本不兼容读取、不自动迁移或删除遗留资源。公开回执字段、显式释放和消费者 Finalizer 责任不变。
- 显式请求实例以 Claim UID、requestID 和原始请求代次识别。消费者负责生成新 ID，控制器禁止失效实例复活。
- 增加 Service ValidatingAdmissionPolicy，保护 Binding 和清理 Finalizer，保留业务字段修改和正常删除能力。
- 关键 Incus 写入前由单一责任主体记录操作，同一网络按 VIP 统一阻塞。常规操作与紧急停转争议独立记录和解除。需要紧急停转且存在可能影响转发的未决写时整址停转，按端点判定失效。没有可靠主体的孤儿停止自动破坏性清理。
- 用状态转换、故障序列和切主测试验证不可恢复边界，保留人工核实途径。

## Capabilities

### New Capabilities

- `vip-protection-recovery`：跨 Claim、Service、Incus 的证据判定、操作授权、写前记录与恢复。

### Modified Capabilities

- `vip-reservation-claims`：定义请求实例、显式初始化和主资源写入边界。
- `incus-service-load-balancing`：保护 Service 控制器字段，约束孤儿回收及暂留结束。

## Impact

以 [add-vip-reservation-claims](../2026-12-27-add-vip-reservation-claims/proposal.md) 已实现、尚未归档的契约为前置基线。按前置变更、本变更的顺序同步或归档，禁止直接用旧主规格覆盖前置要求。本提案不改前置材料。

涉及 API 类型、CRD、准入、消费者示例、Binding、控制器和 Incus 写入结果分类。External NAT 须协调创建协议和发布顺序，本仓库不改其实现。保留单 worker、Leader Election、现有队列、空 LB 占址、双栈轮转和无 TTL。无新增服务、CRD 种类或状态机框架。设计校验不代表代码完成或 M3 联验通过。
