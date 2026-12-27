# vip-reservation-claims Specification

## Purpose

让管理员在业务创建前保留地址，让外部控制器在原 Service 消失后保护旧端点，直到确认公网入口已安全清理。使用者、分配方和申请者可分别结束各自的责任。

## Requirements

### Requirement: 单地址申请与授权

LB SHALL 提供集群级 `incus-lb.clemon.icu/v1alpha1` 的 `VIPReservationClaim`。每份 `spec.vip` 只含一个明确 IP，地址族固定。可同时提供 TCP 或 UDP 的 `protocol` 与 1–65535 的 `servicePort`，同时省略时保护整址。端口取 Service 的 `port`。同址各份独立确认和解除，整址的新使用者必须满足所有生效保护。

#### Scenario: 提前封存或按名授权
- **WHEN** 管理员只指定 VIP，或另指定 `serviceRef.namespace` 和 `name` 而未给 UID
- **THEN** 前者不允许新分配，后者允许相同名称的 Service 或业务 Namespace 重建后重新核实使用资格。均可在没有 Service 时保留。提供 UID 后须同时匹配三项。

#### Scenario: 部分解除
- **WHEN** 同址有管理员按名预留和分别绑定 UID A 的 TCP、UDP 443 保护，A 删除后同名 B 申请
- **THEN** 仅解除 TCP 保护不能使 B 获得任何端口。两份 UID 保护都解除后才按剩余授权和竞争条件判断。

### Requirement: 首次确认与修改范围

`requireAllocated` 默认为 `false`，`releasePolicy` 默认为 `OnDelete`，四种组合均须支持。控制器 MUST 先落实持久互斥，再确认 `Reserved`。只有两个默认值的组合可修改同族同部署内的 VIP 或增删改使用授权。显式申请仅可按协议修改意图及请求 ID。其余字段及可选字段的有无固定。

#### Scenario: 已有分配证明
- **WHEN** `requireAllocated: true` 的申请指向某 Service
- **THEN** 首次建立和写回前须核对 Claim UID、代次、Service 身份与类名、指定端点、正式绑定、发布记录及真实 LB 归属。Service 须未进入删除，仍属本部署管理且 `spec.ipFamilies` 包含目标族。无合格后端仍可确认。仅有 ingress 不足，未发布的候选等待，明确退役、已移除的族或端点拒绝。该申请不能触发分配。

#### Scenario: 显式保留的确认对象
- **WHEN** 外部消费者创建 `Explicit` 申请
- **THEN** 必须提供申请者、对应 Finalizer、`Reserve` 及非空请求 ID。External NAT 还须使用 `requireAllocated: true`、原 UID、实际类名和明确端点。提前预留可在没有实际分配时生效。普通申请禁止携带意图或请求 ID。

### Requirement: 申请隔离与部署归属

集群 MUST 按认证身份和不可变的 `spec.requester` 隔离受信消费者的主资源写入。普通用户无 Claim 写权限。LB 独占状态写权限，对主资源只可维护本部署普通申请的清理标记。管理类、VIP CIDR 及引用的业务 Namespace 必须符合管理范围。普通预留省略类名时按 `incus-lb.clemon.icu/ovn` 处理，显式请求无类名时仅实际默认分配方可处理。同一集群的 LB 部署互信，各自负责核实部署范围和写入归属。

#### Scenario: 越权或冒用
- **WHEN** 消费者使用他人或管理员名称、篡改申请者、操作其他申请、伪造清理标记或提前移除保护用 Finalizer
- **THEN** 写入被拒。外部专属名称前缀在对象删除后仍受保护。仅授予外部消费者其所需操作，禁止写状态和批量删除。

#### Scenario: 原部署失去范围
- **WHEN** 普通申请已由某部署负责，目标被改到另一部署的范围，或原部署 Namespace 同名重建
- **THEN** 保留原责任，新部署不得接管、回写或清理。原部署仍在时对越界修改报错。状态丢失不改变这一结果。

#### Scenario: 无负责方的显式申请
- **WHEN** 受信消费者准备申请的类名、VIP 范围及指定的业务 Namespace 无法同时匹配唯一负责方
- **THEN** 消费者须在创建前停止并报告配置问题。准入拒绝未授权的类名。已生效后范围被误改时保留原清理责任，恢复原负责方后接续。

### Requirement: 与 Service 分离的保护

LB MUST 在 Service 删除、换址、端口或协议变化、退出管理、重启或切主后继续维护独立保护。无人使用但仍有保护的地址保留可识别归属的空 LB。释放一份申请不得中断已有合法分配或其他保留。禁止凭超时自动释放。

#### Scenario: 管理员换址或转交
- **WHEN** 管理员修改普通提前预留的 VIP 或 `serviceRef`
- **THEN** 只更新后续使用资格。新地址保护生效后即可对新代次报告 `Reserved`。通过 `currentVIP`、`candidateVIP`、`retiringVIP` 表示实际进度。已正式使用目标地址的原 UID 可继续使用，等待其退出时说明 `WaitingForCurrentService`。不能以此将绑定转记给新 UID。

#### Scenario: 普通申请删除
- **WHEN** 普通申请进入删除流程
- **THEN** 未生效的申请不再建立。LB 只解除本份在各地址上的责任，核实必要清理后才移除本部署的 Finalizer。没有 Service 且没有其他保护时才回收自有空 LB。

### Requirement: 回执与失效

状态 SHALL 报告 `observedGeneration`、显式请求的 `requestID`、`result`、`reason`、`message` 和 `lastTransitionTime`。处理期间用 `Pending`，首次明确无法建立用 `Rejected`。身份、意图、ID 或代次不匹配的回执不得用于确认。暂时无法核实用 `Unknown`，保留责任并暂停受影响地址的新接管。确认失效后须禁止旧请求重新成功。

#### Scenario: 实际保护中断
- **WHEN** 已确认的 LB 被外部删除、VIP 已被他人占用或受保护端点向未授权 UID 转发
- **THEN** 立即关闭可核实自有的错误转发。受影响的显式保留须先持久化 `Invalidated` 再修复。普通预留可自动恢复。原显式请求不得因重建、旧主迟到或切主重新成功。仅在未删除且未释放时允许用新 ID 重新核实。

#### Scenario: 关闭错误转发后切主
- **WHEN** 自有 LB 的错误转发已被关闭，但受影响的已确认显式请求尚未全部收到失效回执
- **THEN** 控制器 MUST 在关闭时一并保存待报告失效的证据，新主恢复后优先处理。核实对应请求的失效回执已持久化后才清除其证据。不得向新请求或 Release 写入旧失效结果。无法核实时保留责任，不能把空规则视为已恢复。

#### Scenario: 停止转发时无法区分同址端点
- **WHEN** 同址仅 TCP 443 出现误投，关闭时 Claim API 不可读，重启后无法判断哪一份保护对应发生误投的端点
- **THEN** 对可能受影响的条目单独保留待核实标记，区别于已确认失效。证据不足时保持 `Unknown` 并等待核实。不得将 UDP 443 一并判失效或凭清空后的规则恢复成功。

#### Scenario: 暂时失联后切主
- **WHEN** 显式 Reserve 进入 Unknown 后重试或切主
- **THEN** 同轮曾确认用 `PreviouslyReserved`，确定从未成功用 `ReserveUnverified`，历史丢失且无法排除曾失效用 `ReserveHistoryUnknown`。依次按连续性、首次条件和等待核实处理。不得将历史不明的旧请求当成首次申请，或仅凭 Incus 标记补发成功。

#### Scenario: 显式保留更换请求 ID
- **WHEN** 消费者保持 `Reserve` 并更换请求 ID
- **THEN** 准入仅在原对象未进入删除且原 `Invalidated` 匹配原请求 ID 和代次时允许。失效确认后尚未清除的标记按旧请求收尾。提前改为 `Release` 仍须使用新 ID，无须等待失效确认。

#### Scenario: 误删和代次变化
- **WHEN** 显式申请在 `Reserve` 期间进入删除流程
- **THEN** 保留现有保护，停止新增使用。仅因删除改变代次且能核实原请求与保护连续性时，用当前代次延续原确认，不要求原 Service 存在。仅代次变化不刷新变化时间。已失效的保持失效，证据不足时等待，未建立的不再建立。消费者仍须显式释放。

### Requirement: 释放和删除

显式申请 MUST 使用新 ID 从 `Reserve` 切换到 `Release`，同一 UID 随后不能撤销或更换释放 ID。写入释放意图即终止该引用的新使用。仅在对应 `Released` 持久化后，其他合格来源才可接管，无需等待原对象删除。原 Service 消失或类名变化不妨碍按原身份释放。等待期间不得通过其他声明绕过互斥。

#### Scenario: 保留未完成或释放中断
- **WHEN** 释放先于首次确认到达，或在释放中失联、切主、回执丢失
- **THEN** 保持原请求和已核实的释放进度。确认前核实本轮释放已开始、旧请求不会迟到生效、本份保护和必要清理已完成。已知仍可能回滚或迟到的写入未排除时不能确认释放。不得凭地址空闲确认或补回正在释放的标记。完成后只补回执，不影响后继分配。

#### Scenario: 消费者清理
- **WHEN** 消费者确认当前对象、本轮释放 ID 和当前代次的 `Released`
- **THEN** 消费者先移除自己的 Finalizer，再有条件地删除原对象。已在删除中则沿用原删除请求。两步间中断时重新核实并补删原 UID，不以缺少 Finalizer 推定成功。LB 不代删。旧代次回执不能用于移除 Finalizer。

### Requirement: 安装与恢复边界

两套标准安装 SHALL 启用 Claim，默认不向外部消费者授权。重启或切主后，在归属和保护恢复前不得新增有争议的使用关系。不得接管其他部署的空 LB，不能凭缺失状态、对象名称或缓存空列表回收。外部修改仅在归属和全部保护可核实时修复。

#### Scenario: API 不可用
- **WHEN** Claim API 缺失、权限失效、保护证据丢失或迟到操作风险未排除
- **THEN** 禁止将未核实地址作为空闲地址，不放宽直接指定 VIP 的检查。能安全执行的退出和停转发继续进行。仅局部证据不足时其他地址仍可调谐，无法恢复时告警等待核实。

#### Scenario: 卸载
- **WHEN** 管理员准备收窄范围、撤销权限、降级或卸载
- **THEN** 须在原范围内先完成相关分配和保留清理。单部署卸载保留 CRD、共享准入策略、Binding 和其他部署所需的 RBAC。撤销所有外部写授权后才可移除共享准入。只有全局无使用者和遗留责任后才可单独删除 CRD。
