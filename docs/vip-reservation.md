# VIP 保留与 Service 地址声明

**v0.4.0 引入本协议，与 v0.3.0 不兼容。** 本文说明 VIP 保留、与 External NAT Controller 的协作方式及验收范围。使用 v0.3.0 时请参考[该版本的 Service 示例](https://github.com/c1emon/incus-lb-controller/blob/v0.3.0/docs/services.md)。新版参见 [Service 使用说明](services.md)、[安装与排障](claims.md) 和 [验证记录](vip-validation.md)。

## 目标和边界

管理员可以在 Service 创建前保留地址。外部控制器可以在 Service 退出后继续保护旧端点。两者共用一套机制。**Service 决定要使用哪个地址，Claim 限制谁能使用它，Incus LB 在共享网络中实际占住地址。**

即使没有自动地址池，等待同一 VIP 的 Service 也可能在原使用者退出后自动接管。若旧公网映射仍指向该地址，就有跨业务转发风险。删除 Service 时必须能及时停止旧转发，不能要求 Service 等待外部网关恢复。

管理类名为 `incus-lb.clemon.icu/ovn`。沿用现有 namespace 和 VIP CIDR 范围，一个部署管理一个 Incus 项目和 OVN 网络。支持双栈及 TCP、UDP。继续整址互斥，不增加多 Service 共享 VIP、自动选址、地址池或网关适配。已完成的 M3 同址交接仅覆盖 IPv4 TCP 静态 DNAT。

## 已确定的资源模型

由 incus-lb-controller 维护集群级 `VIPReservationClaim` 的 API 定义、CRD、协议文档及安装材料。API 版本为 `incus-lb.clemon.icu/v1alpha1`，CRD 全名为 `vipreservationclaims.incus-lb.clemon.icu`。管理员和外部控制器各自创建、维护自己的申请，LB 核实归属、执行互斥并写入 `status`。LB 无需读取 `NATMapping`、访问 OPNsense 或判断公网清理结果。

### 一份申请保留什么

| 字段 | 约定 |
| --- | --- |
| `spec.vip` | 一个明确的 IP，创建后地址族固定。只有普通提前预留允许在同一部署内原地换址（问题 7.5）。双栈用两份 Claim。 |
| `loadBalancerClass` | 普通管理员预留省略时按 `incus-lb.clemon.icu/ovn` 处理。显式申请不套用该默认值，保护已有分配时沿用原 Service 的类名（问题 7.3）。 |
| `requester` | 受信外部控制器填入自身 ServiceAccount 的认证用户名。管理员预留可省略。创建后不可添加、更改或清除。 |
| `protocol`、`servicePort` | 同时省略表示整址，同时提供表示一个端点。协议为 TCP 或 UDP，端口取 `Service.spec.ports[].port`，范围 1–65535。NodePort、targetPort 和公网端口均不参与标识。 |
| `serviceRef` | `requireAllocated: true` 时必填。提前预留时可省略，省略时不允许新的分配。普通提前预留已有使用者时移除该字段，按问题 7.4 等待其退出。 |
| `serviceRef.namespace`、`name` | 提供引用时两者必填。省略 UID 时按名称授权，Service 及其业务 Namespace 同名重建后均可继承。控制器不补写 UID。 |
| `serviceRef.uid` | 提供时必须同时匹配名称和 UID。同名新实例无法继承。 |
| `requireAllocated` | 默认 `false`，允许先保留、后分配。设为 `true` 时只能保护已有分配。外部 NAT 保护必须为真并指定原 UID、原类名和完整端点。 |
| `releasePolicy` | 默认 `OnDelete`，删除申请即请求解除该份保留。`Explicit` 要求显式释放，进入 Terminating 也继续保护。策略创建后不可变。 |
| `intent`、`requestID` | `OnDelete` 禁止填写这两个字段。`Explicit` 两者必填，创建时从 `Reserve` 开始。每轮新请求使用新 ID，重试、重启、切主沿用原 ID。写入 `Release` 后两个字段均固定。 |

### 字段组合与修改范围

四种组合共用一套流程，只需分别判断两个问题。

1. **何时能建立保留？** `requireAllocated` 默认为 `false`，可以提前保留，也可用于已分配的地址。设为 `true` 时，首次确认必须核实已有分配（问题 5.1），不能用该 Claim 触发分配。
2. **何时能解除保留？** `releasePolicy` 默认为 `OnDelete`，删除时由 LB 清理。`Explicit` 由消费者显式请求释放，创建时必须提供 `requester`、`intent`、`requestID` 和自己的 Finalizer（问题 4.4）。

管理员提前预留使用两个默认值。External NAT 固定使用 `true` 和 `Explicit`，绑定原 Service UID、实际类名和完整端点。管理员也可用 `true` 和 `OnDelete` 保护已有分配，其他消费者可用 `false` 和 `Explicit` 提前预留。

**修改范围。** 普通提前预留（`false` 和 `OnDelete`）可以修改 `vip`，也可以添加、修改或移除 `serviceRef`（含 UID）。显式申请只能修改 `intent` 和 `requestID`。其余 `spec` 字段及可选字段的有无均固定。需更换不可修改的目标时另建 Claim，原申请仍按自身策略释放。

**同一 Claim UID 的显式释放不可撤销。** 保持 `Reserve` 并更换 `requestID` 时，准入策略须通过 `oldObject` 核实 Claim 未进入删除流程，且原 `Invalidated` 回执匹配原请求 ID 和原代次（问题 5.4）。切换到 `Release` 时须同时更换 `requestID`，即使首次确认未完成或正在删除，也无需等待失效回执。一旦 Kubernetes API 成功写入 `Release`，只能沿用本轮 ID 继续释放，不能改回 `Reserve` 或更换释放 ID。创建准入校验初始意图，CRD 的 CEL 更新规则限制意图切换和释放后的字段修改。正常状态回写和 Finalizer 清理不受影响。

**同一地址可以有多份独立申请。** 每个消费者只解除自己的责任。新分配和接管须同时满足所有生效约束。普通预留转交时，已有分配按问题 7.4 处理。不同协议、端口分别确认和释放。当前执行整址排他，只要一份保护仍约束原 UID，其他 UID 就不能通过申请其他端口取得整址。

例如管理员为 `git/git-server` 按名称预留地址，NAT 同时保护 UID A 的 TCP 443。A 删除后，同名 UID B 仍须等待。NAT 释放后，B 可凭管理员的名称授权接管。若另有绑定 A 的 UDP 443 申请，B 仍须等待该申请释放。

### Service 如何选择地址

**破坏性变更。** 移除 `incus-lb-controller.io/vips`，不提供兼容解析或自动回写。升级时需同步调整已有 Service 声明、示例及部署源。v0.3.0 使用旧注解。

| Service 注解 | 内容 |
| --- | --- |
| `incus-lb.clemon.icu/vip4` | 一个 IPv4 地址 |
| `incus-lb.clemon.icu/vip6` | 一个 IPv6 地址 |
| `incus-lb.clemon.icu/vip4-claim` | 一份 IPv4 Claim 的名称 |
| `incus-lb.clemon.icu/vip6-claim` | 一份 IPv6 Claim 的名称 |

- 每个实际 `spec.ipFamilies` 地址族有且只有一个来源。允许跨族混用。同族重复声明即使指向相同地址也报错，不设优先级。
- 注解键确定期望地址族。引用按名称解析，实际 VIP 必须与该族匹配。Claim 尚未创建时也能定位失败的地址族。不能根据名称后缀、排列顺序或现有保留反推期望地址。
- 直接指定和引用都要检查范围、使用资格及 Incus 归属。匹配 `serviceRef` 只授予资格，不会自动给 Service 选址。引用者也不能绕过其他保护。
- 两族独立解析、诊断和调谐。单族失败不阻塞另一族。来源限制、端口失效、实际移除地址族、删除和退出管理时，仍按现有安全规则关闭受影响的转发。两条状态写入路径都按全部实际地址族核实 `IPRequestSatisfied`，不得漏掉未解析成功的族。

### 管理员预留 IPv4，业务直接指定 IPv6

以下配置只声明一次 IPv4 地址。即使 Service 一度不存在，管理员仍可保留它。

```yaml
apiVersion: incus-lb.clemon.icu/v1alpha1
kind: VIPReservationClaim
metadata:
  name: git-server-v4
spec:
  vip: 192.0.2.10
  serviceRef:
    namespace: git
    name: git-server
---
apiVersion: v1
kind: Service
metadata:
  namespace: git
  name: git-server
  annotations:
    incus-lb.clemon.icu/vip4-claim: git-server-v4
    incus-lb.clemon.icu/vip6: "2001:db8::10"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb.clemon.icu/ovn
  ipFamilyPolicy: RequireDualStack
  ipFamilies: [IPv4, IPv6]
  selector: {app: git-server}
  ports:
    - {name: https, protocol: TCP, port: 443, targetPort: 8443}
```

## 已确定的生命周期

**异常时维持已有合法关系，不扩大授权，不提前解除保护。** 已有归属、保护或在途操作暂时无法核实时，暂停受影响 VIP 的新分配和接管，恢复后继续核实。无法自动恢复时告警并等待管理员处理。其他 VIP 和其他 Claim 继续独立调谐。正常的 Service 退出、关闭失效转发和安全清理仍须进行。复用既有状态和 Incus 保留清单，错误转发的待报告失效按问题 5.4 处理。

### 地址冲突与自动接管（问题 1）

**先判断申请资格，再判断合格申请之间的冲突。** 同一控制器按目标 VIP 核实已有归属和生效保留，再检查观察范围内已知的新申请。直接指定、按名引用和换址申请适用同一规则。已有保护暂时无法核实时，阻止该地址的新接管，按问题 5.4 处理。

| 针对该 VIP 的新申请 | 是否参与本轮竞争 |
| --- | --- |
| Service 声明合法，地址来源有效，符合已有归属和全部生效保留的授权 | 参与。 |
| 尚未生效且未进入删除流程的提前预留（`requireAllocated: false`），声明合法且与已有分配和保留兼容 | 参与，包括普通提前预留和仍在请求 `Reserve` 的显式提前预留。 |
| 已进入删除流程或已请求 `Release` 的 Claim 及依赖该引用的新分配或换址 | 不参与。已有显式保护按问题 2 和 5.6 继续限制接管。 |
| Service 或新 Claim 与已有分配或生效保留不兼容 | 不参与。报告冲突并等待，不阻塞获准使用该地址的申请。 |
| 引用不存在、身份或地址族不匹配、配置非法或越界 | 不参与。报告具体原因，相关条件变化后重新核实。 |
| 等待首次确认的 `requireAllocated: true` 申请 | 不参与。按问题 5.1 核实已有分配，不能阻止目标 Service 取得地址。确认生效后，后续分配须遵守该保护。 |

1. **存量不抢占。** 已有合法分配和生效的保留继续维持。与其不兼容的新申请等待并报告冲突。等待本身不授予使用权，也不建立保留。换址受阻时，原地址的既有责任继续有效。
2. **增量不仲裁。** 本轮有资格参与竞争的申请互相冲突时，冲突各方全部等待，即使 VIP 已经空闲。Service 和 Claim 之间没有优先级，不按创建时间、名称或调谐顺序选赢家。相互兼容的 Claim 和它们共同允许的 Service 可以一起生效。
3. **冲突解除后自动收敛。** 归属、保留或申请变化后重新核实所有相关申请。仍有冲突就继续等待。冲突消除且其他条件满足后自动分配或确认，无需重新提交。等待不设超时。

例如，已生效的 Claim 只允许 A 使用某个 VIP。A 和 B 同时申请时，只有 A 有资格取得该地址。B 即使直接指定 VIP，也只能等待。若地址空闲且没有生效保留，A 和 B 的申请均合法时，双方都等待。

再如，A 正在使用某个 VIP，Service B 直接申请该地址，管理员又为另一个 Service C 提交同址预留。A 继续运行，B 和为 C 创建的 Claim 都报告冲突。A 退出后，若没有其他保护限制，B 与该 Claim 都取得竞争资格，但彼此仍互斥，地址保持未分配。管理员把该 Claim 改到另一地址后，B 自动接管原地址。

因地址竞争而等待的 Service 报告 `VIPConflict`，尚未取得目标地址的提前预留报告 `Pending` 并说明原因。其他申请的冲突不改变已有保留的确认结果。格式错误或越界声明按配置错误处理。归属不明时先核实，不能按地址空闲处理。这项规则覆盖本控制器已观察到的申请，无法对其他集群或尚未观察到的并发请求统一裁决。

### Claim 引用资格与已有地址（问题 2）

`serviceRef` 指定谁可以使用这个 VIP，Service 注解选择实际使用的 VIP。两者无需双向引用。同一 Service 可以有多个同族预留，每族只选择一个期望地址。

| `requireAllocated` | 建立保留的条件 | 能否用作 `vip4-claim` 或 `vip6-claim` 的地址来源 |
| --- | --- | --- |
| 省略或 `false` | 核实目标 VIP 的范围、归属和冲突。允许 Service 尚未创建、尚未分配地址或已用其他地址。 | 仅限匹配 `serviceRef` 的 Service，且 Claim 未进入删除流程、未请求 `Release`。 |
| `true` | 必须核实指定 Service 已实际获得该 VIP，并核实申请中指定的端点。没有合格后端也可以确认，判定条件见问题 5.1。 | 不允许。此类申请不触发分配或换址，也不能因等待首次确认而阻止目标 Service 正常取得地址。 |

新分配和接管时始终校验身份。指定了 `serviceRef` 就要核对 namespace 和 name，填写了 UID 还要核对 UID。直接指定 VIP 同样受所有生效保留的约束。管理员变更使用资格时，已有分配按问题 7.4 处理。

**删除或释放时停止新增使用。** 一旦 Claim 出现 `deletionTimestamp` 或写入 `spec.intent: Release`，即使状态仍为 `Reserved`，也不能再通过该引用新分配或换入此 VIP。

显式 Claim 误删后，已生效的保护和合法分配继续维持。即使身份匹配，也不能通过直接指定 VIP 或引用其他 Claim 新取得该受保护地址。仅在本轮 `Released` 持久化后才允许其他有效来源接管（问题 5.6），旧引用不会恢复资格。

例如 Service A 已使用 `192.0.2.10`，管理员为 A 预留空闲的 `192.0.2.20`。默认情况下，控制器保留 `.20` 的空 LB，A 继续使用 `.10`。当 A 把 `vip4` 改为指向该 Claim 的 `vip4-claim` 时，才按下文流程换址。若申请 `.20` 时设置了 `requireAllocated: true`，A 持有 `.10` 不能作为确认依据。

### 谁能管理 Claim（问题 3）

采用 **RBAC + ValidatingAdmissionPolicy + 不可变的 `spec.requester`**。申请者管理保留责任，`serviceRef` 指定获准使用 VIP 的业务。业务获得地址使用资格后，仍无权修改或解除保留。

| 主体 | 权限边界 |
| --- | --- |
| 授权管理员 | 管理普通预留。省略 `requester` 的 Claim 由授权管理员提交和管理，LB 可按问题 4.4 维护自己的清理标记。删除请求不能绕过 `Explicit` 释放协议。 |
| 受信外部控制器 | 每个独立消费者使用独立的 ServiceAccount，只能创建、修改、请求释放和删除归属于自己的申请。不给予 `deletecollection` 或状态写权限。 |
| 普通业务用户 | 通过 Service 注解直接申请 VIP 或引用获准使用的 Claim。无需 Claim 写权限，也不能自行预留。 |
| LB Controller | 读取申请、核实分配并执行保护。独占 `vipreservationclaims/status` 写权限。对 Claim 主资源只允许按协议单向消耗显式申请的初始注解，或增删 `OnDelete` 申请中 LB 自己的 Finalizer，不修改 `spec`、其他 Finalizer 或删除 Claim。 |

**API Server 执行写入校验。** RBAC 限定可操作资源和动作。准入策略对所有 Claim 主资源写入生效，按请求的认证身份判断，不依赖可由调用者改写的标签。

**同一集群中的 LB 部署互信。** API Server 强制隔离外部消费者，限制 LB 可改的字段。负责哪个 VIP、能写哪份状态和本部署清理标记，由各 LB 调谐时核实。LB 使用集群级状态写权限，不承诺由 API Server 在受信部署之间逐对象拦截。

- 创建时，外部控制器必须提交非空 `spec.requester`，与 `request.userInfo.username` 完全一致。准入策略还须按问题 4.3 校验名称前缀。禁止冒充其他申请者或省略字段取得管理员预留的归属。
- 更新或补丁时，先以 `oldObject` 核对原归属，再验证新旧 `requester` 的存在性和值均不变。申请者修改 `spec.intent`、`spec.requestID` 或元数据均须通过归属校验。LB 维护普通预留的 Finalizer 时，按问题 4.4 单独校验 LB 身份和允许变更的字段。
- 删除时根据 `oldObject` 核对归属。即使删除者有权限，`Explicit` 申请仍须等到对应的 `Released` 确认后才能移除保护用的 Finalizer。

使用 Kubernetes v1.30 起稳定的 [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/) 和对应的 Binding，采用 `failurePolicy: Fail` 与 `validationActions: [Deny]`。无需为归属校验另建 Webhook。策略和绑定实际生效后才能授予外部写权限，缺少绑定时仅有策略定义不会拦截请求。

**隔离范围。** [RBAC](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#referring-to-resources) 单独无法按动态申请者限制创建。[准入校验不覆盖读取](https://kubernetes.io/docs/reference/access-authn-authz/admission-controllers/)，获得集群级 list/watch 的控制器可以看到其他 Claim。按 [ServiceAccount 用户名](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#service-account-tokens) 判断归属时，同一账号的主备副本共享身份，同名重建账号也会继承该身份。Claim 删除后，旧对象的 `requester` 无法约束同名新建。专属前缀的授权独立于 Claim 存续。

### 使用与保留分别结束

| 当前有 Service 使用 | 有效保留 | Incus 上的处理 |
| --- | --- | --- |
| 有 | 有 | 按当前 Service 维护转发，持续执行全部保留约束。 |
| 有 | 无 | 继续维护当前分配。释放最后一份 Claim 不撤销业务入口。 |
| 无 | 有 | 保留空 LB，清空所有监听和后端，保持可核实的管理归属。 |
| 无 | 无 | 核清归属、未决写入和退出清理后删除自有 LB。涉及显式释放时，须等本轮 `Released` 持久化后再允许等待方接管（问题 5.6）。 |

表中“无”需要可靠证据。读取失败、缓存未同步、状态为空、长时间未更新均不能视为无保留。没有合格后端的 Service 仍可持有地址，不能用端口数量推断归属。

**Service 退出。** 清理自有监听、后端、发布记录及绑定。仍有保留时，在同一个 Incus LB 上原地停转发，核实保留已独立存续后解除 Service Finalizer。不能将旧 NodePort 留给后续流量。删除、换址、移除端口、修改协议、类型或类名、业务 Namespace 删除都不自动解除显式保护。无法核实已安全停转发时保留清理责任并重试。

**合法端口变更。** 即使 Service 仍然合法，删除端口、更换协议或更换 NodePort 后也要立即撤销已知失效的转发。节点、端点或子网发现失败不阻止安全缩减。规则完整但无法安全局部裁剪时，先关闭受影响 LB 的转发并保留地址。不能核实归属或规则时告警重试。

**Claim 引用失效。** 初次解析不到 Claim 时，该族等待并报告原因。引用因删除或释放失效时，停止尚未正式发布的分配或换址，清理相应候选转发并报告原因。保留最后正式发布的合法绑定和 ingress，继续按最新 Service 更新合法监听和后端。重启后仍能恢复。不能借旧绑定给新 UID 分配地址，也不将失效引用改写成直接指定。

**同名 Claim 重建。** Service 持续引用名称，新对象须重新核实身份、资格和地址族。允许同名新对象提供不同的同族地址并触发换址。旧对象的状态、保留确认和释放回执均不可继承。

### 原地换址

只有普通提前预留（`OnDelete` 且 `requireAllocated: false`）允许修改 VIP，新旧地址须同族且由同一部署管理（问题 7.5）。只有按名称引用这份 Claim 且符合最新使用资格的 Service 才能跟随变更。直接指定地址的 Service 保持自己的期望值。

先取得新地址，冲突、越界或建立失败时保留旧地址。新保护生效即可报告 `Reserved`（问题 5.2）。有获授权的引用者时，发布前再次核实资格，等新入口具备合格后端且发布成功后再退役旧入口。纯预留无需等待 Service 发布。只解除本份申请对旧址的责任，保留其他合法使用者和保护。连续修改、转交和删除统一按问题 5.5 处理。

### 共享 Incus 网络的互斥边界（问题 6.1）

**多个 Kubernetes 集群可以共用一个 Incus OVN 网络。** 每个控制器在自己的管理范围内严格执行整址互斥。各集群独立维护 Claim，通过 Incus LB 识别地址占用和部署归属，不承诺跨集群同时申请同一空闲 VIP 时的原子互斥。

| 情形 | 本控制器的处理 |
| --- | --- |
| 其他部署持有同址 LB，包括零监听、零后端的空 LB | 视为已占用，报告冲突并等待。冲突解除后重新核实，不抢占。 |
| 控制器归属标记缺失、损坏或无法核实 | 不接管、不修改、不删除。零端口、同名或可读描述均不能证明归属。仅缺少 Claim 保留标记时按问题 6.3 处理。 |
| 多个集群同时首次申请同址 | 依靠 Incus 的创建冲突检查，沿用[创建后回读归属](../internal/incus/client.go)的流程。只有核实本部署确实取得地址后，才可配置转发或确认保留。 |
| 原集群永久消失，留下 LB | 由管理员核实并清理。其他部署不按超时回收，也不自动接管。 |

保留期间从有转发到空 LB、再到允许的使用者接管，均原地修改同址对象，避免删除再创建产生抢占窗口。空 LB 也会出现在地址分配清单中。用 `description` 提示管理员，用 `user.incus-lb.clemon.icu.*` 记录可核验的控制器归属及保留标记，区分管理者与当前 Service。

**部署建议。** 可用现有的 `allowedVIPCIDRs` 为各集群划分互不重叠的 VIP 范围，允许按需共用地址范围。拥有网络编辑权限的其他主体仍可能修改或删除 LB，独立地址分配器和外部路由也不会自动遵守 Claim。本阶段不引入跨集群 Lease、共享数据库、额外协调服务或分布式锁。

现有[隔离验证](validation.md#2026-12-13-sea-调谐与恢复回归)覆盖清空规则和精确路由撤告，尚未验证多集群并发互斥。

参考 Incus v7.7.0 的 [LB 创建检查](https://github.com/lxc/incus/blob/v7.7.0/internal/server/network/driver_ovn.go#L8486-L8503)、[地址清单](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/network_allocations.go#L399-L437)和[网络级写权限](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/network_load_balancers.go#L25-L38)。版本取自本仓库的 [Go 依赖](../go.mod)，实际部署需核对服务端版本。

### 切主与迟到的 Incus 写入（问题 6.2）

**正常切主时恢复归属后继续调谐。** 对已知仍可能改变归属、恢复旧转发或删除对象的未决写入，暂停该地址的安全解绑确认、Finalizer 移除、成功回执和新接管，仍须尝试安全停转发。旧主停止发起新写入，[选主机制](https://pkg.go.dev/k8s.io/client-go/tools/leaderelection)无法撤回已提交请求。

| 新主核实到的情况 | 处理方式 |
| --- | --- |
| 创建、更新或删除已明确结束，排除其他未决操作 | 核实实际归属、使用者、规则与保留，再按最新请求处理。显式释放仍须满足问题 5.6。 |
| 已知请求仍可能迟到或回滚 | 单次回读看到空规则、对象消失或重试成功均不能证明旧写已结束。保留保护及清理责任，继续核实。 |
| 持续无法排除风险 | 告警并等待管理员核实，不以超时放行。其他 VIP 继续正常调谐。 |

沿用[现有归属核对和回读](../internal/incus/client.go)。Incus v7.7.0 的 [PUT 校验](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/network_load_balancers.go#L766-L806)和[驱动提交](https://github.com/lxc/incus/blob/v7.7.0/internal/server/network/driver_ovn.go#L8764-L8849)分开执行，通知或 BGP 刷新失败时可能回滚。[删除接口](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/network_load_balancers.go#L428-L475)不能附带归属条件。未留下证据的迟到操作无法全部识别。本阶段不引入额外协调服务。

### 外部修改与自动修复（问题 6.3）

**只有在 Incus LB 确属本部署，且能完整核实该地址上的保留关系时，才自动补回 Claim 保留标记。** 沿用现有调谐流程，不新增专门的外部修改监控机制。

| 发现的外部修改 | 本控制器的处理 |
| --- | --- |
| 自有 LB 的监听或后端被改动 | 核实当前使用者和期望配置后，按最新 Service 声明恢复合法转发。 |
| 仅用于保留的自有空 LB 被添加转发规则 | 核实没有合法使用者后，清空监听和后端，保留 LB 及其保留记录。 |
| 修改 LB 的 `description` 或添加与控制器无关的 `user.*` 属性 | 保留这些修改，更新受管字段时不覆盖。 |
| 仅缺少 `user.incus-lb.clemon.icu.claims` 中的部分或全部记录 | 按问题 5.3 补回核实后仍需保护的记录。已请求 `Release` 的 Claim 只继续释放，不补回其标记。其他有效记录仍须保留。 |
| 控制器归属标记被删除、损坏或指向其他部署 | 停止对该对象的写入。归属不明时告警并等待核实，确认属于其他部署时按外部占用处理。 |

核实保留关系时，结合 Claim 的身份、状态、换址和释放进度，以及仍存在的 Service 绑定和发布记录。不能仅凭 `spec.vip` 相同就补写标记。无法核清全部责任时不猜测、不覆盖清单，阻止新的接管。写入使用 ETag，冲突后重新读取并核实。

若已确认受保护端点曾向未获授权的 Service UID 转发，优先按问题 5.4 处理。对仍在错误转发的自有 LB，立即停止错误转发，不等待 Claim 状态写入。重新开放监听或补回保留标记前，先完成受影响显式请求的失效记录。

### 集群重建后的部署归属（问题 6.4）

**沿用[控制器所在 Namespace 的 UID](../cmd/main.go)作为部署身份。** Incus LB 通过 `user.incus-lb.clemon.icu.deployment-namespace-uid` 记录该身份。普通 Claim 的清理 Finalizer 使用同一个 UID（问题 4.4）。核实部署归属后，还须按问题 5.3 核对目标项目、网络、Service 和 Claim 的实际记录。业务 Namespace 的同名继承规则不适用于控制器的部署身份。

| 情形 | 对遗留 LB 的处理 |
| --- | --- |
| Pod 重启、滚动升级、主备切换，或在原 Namespace 内重装控制器 | 部署身份不变，核实归属和保留关系后自动恢复管理。 |
| 控制器 Namespace 删除后同名重建，或重新搭建 Kubernetes 集群 | 视为新部署。即使名称和配置相同，也不自动接管或删除旧部署的 LB。 |
| 从备份恢复，保留原部署 Namespace UID 和相关资源身份 | 管理员先确认原集群已停止写入。控制器核实归属及实际保护关系一致后恢复管理。 |

无法确认归属时保留原对象，报告冲突或归属不明，由管理员核实旧部署和未解除的保留责任，不按超时回收。管理员须避免从同一备份恢复的多个集群同时向同一目标网络写入。本阶段不新增集群 ID 或部署 ID 配置，不提供自动认领、跨集群迁移或克隆检测。

## External NAT 协作

### 需要延续的协议保证

新建 Explicit 时一次性提供 `incus-lb.clemon.icu/unstarted: v1`。后续更新以最新对象为准，保留尚未消耗的键，消耗后不得补发。每轮 Reserve 或 Release 生成新 ID，同轮重试沿用原 ID。切换和回退均须先由在用版本完成清理，见[切换预检](claims.md#旧测试协议切换与回退)。

下例为已经取得 IPv4 的 Service 增加独立保护。业务无需引用这份保护申请。名称沿用 External NAT 对 `192.0.2.10/TCP/443` 的端点摘要，改用专属前缀 `ext-nat-`。示例中的 ServiceAccount、UID 和请求 ID 仅供说明。

```yaml
apiVersion: incus-lb.clemon.icu/v1alpha1
kind: VIPReservationClaim
metadata:
  name: ext-nat-631b71ced4ed8c9c028f48a8467be54f6abaad2f44da2755a7770c6e
  annotations:
    incus-lb.clemon.icu/unstarted: v1
  finalizers:
    - external-nat.clemon.icu/protection
spec:
  requester: "system:serviceaccount:external-nat-system:external-nat-controller"
  vip: 192.0.2.10
  protocol: TCP
  servicePort: 443
  loadBalancerClass: incus-lb.clemon.icu/ovn
  serviceRef:
    namespace: git
    name: git-server
    uid: "11111111-2222-4333-8444-555555555555"
  requireAllocated: true
  releasePolicy: Explicit
  intent: Reserve
  requestID: "reserve-001"
```

- **确认保留。** 核对 Claim UID、Service 身份、原类名、完整端点、实际分配及本轮请求。保护已生效并可在重启、切主后恢复，才可返回 `Reserved`。仅凭 Service 状态中的 IP 不足以确认。NAT 取得匹配的确认后才可建立映射。当前 LB 只负责指定类，未指定类的协作请求由实际默认分配方处理。
- **核实和失效。** 沿用 `Pending / Reserved / Rejected / Unknown / Invalidated / Released`。暂不可核实报告 `Unknown` 并保留原责任。首次明确无法建立用 `Rejected`。已确认的显式保护明确失效用 `Invalidated`，同一请求不得再变为成功。重新确认须用新的 Reserve 请求 ID。具体判定见问题 5.4。无 TTL 自动释放。
- **显式释放。** NAT 汇总跨申请、命名空间、网关和未决操作的责任，确认清理完成后写入 `Release` 和新 ID。LB 按问题 5.6 核实并解除本份保护，不要求原 Service 仍存在。消费者核实本轮 `Released` 后，按问题 4.4 移除自己的 Finalizer 并完成删除。
- **状态与并发。** 回写 `observedGeneration`、`requestID`、`result`、`reason`、`message`、`lastTransitionTime`。核对资源 UID、意图、请求 ID 和代次，按实际状态变化记录时间。写前重读并使用资源版本条件更新。冲突后重新核实，不给旧结果换上新 ID 或代次。接管前须恢复保留，无法排除旧主写入影响时不得开放有争议的地址。

### 迁移前后的协议差异

| 迁移前基线 | 新协议实现 |
| --- | --- |
| LB `main@de31c8c` 只支持旧注解 | [按地址族解析直接地址和 Claim 引用](../internal/controller/desired.go)。[退出清理](../internal/controller/reconcile_cleanup.go)和[孤儿恢复](../internal/controller/reservations.go)核对归属及保护责任，保留仍受保护的空 LB。 |
| External NAT `feat/c4-c5-recovery@2fac573` 使用旧 `VIPReservation` | 联测版本 `8026437` 使用 LB 提供的 `VIPReservationClaim`。按问题 4.4 核实本轮 Released 后，先移除消费者 Finalizer 再删除原对象。恢复时也检查已移除 Finalizer 的待删对象。 |

### 直接切换到新 CRD（问题 4.1）

两侧均处于测试阶段，已决定直接切换到 LB 侧维护的集群级 `VIPReservationClaim`。切换后，External NAT Controller 移除旧 `VIPReservation` 的类型定义、CRD 安装材料和运行时依赖。双方只通过新 Claim 协作，保留上文的确认、失效、显式释放及恢复语义。不做双读、双写、旧协议回退或自动迁移。

切换前先核清旧申请、关联映射和未决操作。如果仍有保护责任，先按原协议完成清理与释放。无法核实时不得放行相关端点。旧对象消失、新 API 查无记录或出现同名新对象，都不能作为释放依据。切换后的申请须取得与新 Claim UID、请求 ID 和代次匹配的确认。

### 统一控制器域名（问题 4.2）

本控制器统一使用 `incus-lb.clemon.icu`。项目、仓库、二进制、镜像和 Deployment 等名称保留 `incus-lb-controller`。External NAT Controller 自有资源仍使用其原 API 组。

| 用途 | 新标识 |
| --- | --- |
| Claim API 组和版本 | `incus-lb.clemon.icu/v1alpha1` |
| Service 管理类名 | `incus-lb.clemon.icu/ovn` |
| Service 地址来源 | 使用上文四个分族注解，移除旧的 `vips` |
| 绑定注解、Service Finalizer | `incus-lb.clemon.icu/binding`、`incus-lb.clemon.icu/cleanup` |
| 普通 Claim Finalizer | `incus-lb.clemon.icu/cleanup-v1-<deployment-namespace-uid>` |
| Service Condition | `incus-lb.clemon.icu/IPRequestSatisfied`、`incus-lb.clemon.icu/Reconciled` |
| 默认入口节点标签 | `incus-lb.clemon.icu/ingress` |
| 内部等待索引 | `incus-lb.clemon.icu/waiting-vip` |
| Incus 归属和保留标记 | 前缀改为 `user.incus-lb.clemon.icu.`，保留现有后缀 `uid`、`family`、`deployment-namespace-uid`、`service-namespace`、`service-name`。新增保留标记沿用该前缀。 |

**直接切换，不兼容旧标识，不自动迁移。** 先按问题 4.1 核清旧保护责任，再由旧版 LB 完成受影响 Service 的退出清理，确认旧绑定、Finalizer 和带有 `user.incus-lb-controller.*` 标记的自有 LB 已妥善清理。归属不明的对象不得接管或删除。

保持 Service 为 `LoadBalancer` 时，[已设置的类名无法原地修改](https://kubernetes.io/docs/concepts/services-networking/service/#specifying-class-of-load-balancer-implementation)。测试环境中，使用旧类名 `incus-lb-controller.io/ovn` 的 Service 按新声明重建。切换时同步更新部署源、示例、节点标签及选择器、External NAT 的类名匹配策略。新 Service 和新 Claim 均须重新核实身份与分配。

### Claim 命名、查找与同名重建（问题 4.3）

管理员可自由命名普通预留，例如 `git-server-v4`，但不得使用为外部控制器保留的 `ext-` 前缀。每个受信外部控制器的 ServiceAccount 分配一个互不重叠的专属前缀。前缀之后的命名规则由消费者自行决定，LB 不解析名称来推断端点或归属。

- **创建隔离。** ValidatingAdmissionPolicy 按认证身份和预先配置的前缀对应关系校验 `metadata.name`。外部控制器只能使用自己的前缀，未分配的 `ext-` 名称也不能使用。即使旧 Claim 已删除，其他消费者仍不能抢占原名称。对已有对象的写入继续按不可变的 `spec.requester` 核对归属。
- **NAT 查找。** External NAT Controller 使用 `ext-nat-<endpoint-digest>`。同一消费者按规范化 VIP、协议和 Service 端口计算名称，跨网关、跨命名空间的同端点责任聚合到一份 Claim。其他消费者可以在各自前缀下独立保护相同端点。
- **同名重建。** 名称只用于定位。消费者须核对申请者、原 Service 身份、类名、完整端点和 Claim UID。遇到不匹配的对象不得接管或释放。重建后的新 UID 须重新申请确认，不继承旧确认或释放回执。普通预留仍按上文的同名引用规则处理。

### 按释放策略分工维护 Finalizer（问题 4.4）

每份 Claim 只需一个用于保留清理的 Finalizer，由释放策略决定谁来维护。Service 上的 `incus-lb.clemon.icu/cleanup` 独立处理监听和后端退出，不等待外部网关恢复。

| 释放策略 | 维护者及 Claim 上的 Finalizer | 何时移除 |
| --- | --- | --- |
| `OnDelete` | 负责的 LB 部署维护 `incus-lb.clemon.icu/cleanup-v1-<deployment-namespace-uid>` | 收到删除请求后，解除该份保留并完成必要的 Incus 清理。 |
| `Explicit` | 外部消费者维护自己的 Finalizer。External NAT 使用 `external-nat.clemon.icu/protection`。 | 消费者核实 LB 已对本次 `Release` 返回匹配的 `Released` 后移除。LB 只写状态。 |

**普通预留。** Finalizer 后缀取控制器部署所在 Namespace 的 UID。首次接管时，按问题 7.3 核对管理范围，按 Claim UID 和资源版本条件添加本部署的 Finalizer。发生冲突时重读后重新判断。确认标记已持久化且归属唯一后，才能建立保留或修改 Incus 对象。该标记只标识负责清理的部署，不能单独证明保留已生效。

若申请已进入删除且尚未建立保留，则不再启动保留。[Kubernetes 在删除开始后不允许新增 Finalizer](https://kubernetes.io/docs/concepts/overview/working-with-objects/finalizers/)。清理时保留已有合法 Service 的转发及其他 Claim 的保护，仅在两者都不存在时删除自有空 LB。无法核实或清理未完成时，保留 Finalizer 并重试。

**显式保护。** 消费者创建 Claim 时一并写入自己的 Finalizer。删除请求不能替代 `Release`，即使首次 `Reserve` 未完成也须取得释放确认。正常收尾只需三步。

1. **核实回执。** 消费者重读自己的 Claim，核对 UID、原保留目标、`Release` 意图和本轮请求 ID。只有 `status.result: Released`、`status.requestID` 匹配且 `status.observedGeneration` 等于当前 `metadata.generation` 才能继续。
2. **移除自己的 Finalizer。** 按 UID 和资源版本条件更新，冲突后重读并重新核实。已进入删除流程的对象沿用原删除请求。
3. **删除原对象。** 若尚未进入删除流程，使用原 UID 和移除 Finalizer 后的最新 `resourceVersion` 请求删除。发生冲突、响应丢失或中途重启时回读核实。原对象已消失即结束，不删除同名新对象。

**提前误删。** 仍为 `Reserve` 时按问题 5.1 维持已有保护。消费者核清外部责任后在原对象上发起或继续 `Release`。若删除导致代次变化，仍须等 LB 核实并回写当前代次的确认。所有路径使用同一回执判据，无需专用确认注解。

**中断恢复。** 即使原 Service 或业务申请已消失，消费者也须继续清理自己的 Claim。已移除 Finalizer 但尚未删除时，重新核实归属和匹配的 `Released` 后只补删原对象。缺少 Finalizer 本身不能证明已释放。证据不足时等待核实，消费者永久退出时由管理员核实处理。LB 不代删，不设置 TTL。

已确认释放的 Claim 只占用对象名称，不再阻止其他合格 Service 接管。复用名称前须等旧对象消失，新 UID 重新申请确认。

**写权限。** 准入策略将 LB 对主资源的修改限制为在 `OnDelete` 申请上增删一枚清理标记，禁止叠加、替换或由申请者伪造、改动。受信 LB 核实部署身份后只维护自己的标记。`Explicit` 创建时校验消费者 Finalizer，移除时校验申请者身份及原对象上匹配的当前回执。

### Claim CRD 的安装与依赖边界（问题 4.5）

**LB 默认安装并始终启用 Claim。** `VIPReservationClaim` CRD 随 incus-lb-controller 的标准部署清单安装，不提供关闭保留功能的开关。即使没有 External NAT Controller，管理员也能使用普通预留。直接指定 VIP 的 Service 同样受 Claim 约束，业务无需为此创建或引用 Claim。

| 部署方式 | 对 Claim API 的依赖 |
| --- | --- |
| incus-lb-controller 单独部署或与 NAT 协作 | 标准清单安装 Claim CRD，LB 始终监听 Claim。LB 自身不依赖 NAT 的 CRD。 |
| External NAT 纯独立部署 | 未启用任何协作策略且无遗留协作责任时，NAT 无需安装、监听或查询 Claim，也无需相关 RBAC 权限。管理员负责保证端点互斥。 |
| External NAT 启用协作，或仍有协作责任 | NAT 需要访问 LB 提供的 Claim API。即使只有部分管理类启用协作，也须保留相应权限和监听。 |

**依赖异常与退出。** 启动或切主后先同步 Claim 并恢复保护才能分配。CRD 缺失、权限不足或 API 不可用时不能推断没有保留。Claim 不可读仍须允许已核实自有的旧转发安全关闭，不能据此完成解绑、回收或释放。NAT 不得自动降级或在缺少有效确认时新建、重建协作映射。已有协作责任须按显式释放流程处理完毕，才能停用协作并撤销权限。

纯独立 NAT 在无遗留责任时，须同时去除 `internal/controller/runtime.go` 监听、`reserve.go` 读取、`loop.go` 调用 `exit.go` 收尾和 `retire.go` 退出核对时的保留资源查询。不能仅凭 API 探测失败判定部署为纯独立模式。

## 分配核实与保留状态

### 已有分配的首次确认（问题 5.1）

**`Reserved` 表示互斥保护已生效，不承诺业务可达。** 对于 `requireAllocated: true` 的首次申请，即使没有合格后端或监听暂时关闭，只要以下条件全部满足，LB 就可以确认保留。

1. 核对 Claim UID 和当前请求代次。显式申请还须匹配 `Reserve` 意图和本轮 `requestID`。
2. 首次建立和写回前，直接读取 Service，核实身份、管理类名、未进入删除、仍是本部署负责的 LoadBalancer，且 `spec.ipFamilies` 仍含目标族。端点申请须匹配 Service 仍声明的协议和 `spec.ports[].port`。NAT 申请必须匹配原 Service UID。
3. 该地址族的正式绑定和 LB 发布记录均指向申请的 VIP。仅有 `status.loadBalancer.ingress`、地址注解或候选记录不足以证明分配。
4. 核实目标项目和网络中的 Incus LB 确实存在，归属与本部署及该 Service 一致。保护已持久化，重启或切主后仍可按 `serviceRef` 阻止未获授权的 Service 接管。指定 UID 时阻止任何其他 UID 接管。省略 UID 时，同名新实例仍须重新核实并取得分配。

| 首次申请时的情形 | 处理 |
| --- | --- |
| 当前 VIP 已正式分配，Service 仍声明该端点 | 其余条件满足即可返回 `Reserved`，无需等待后端就绪或重新开启监听。 |
| 换址中的 `Candidate` 尚未发布 | 返回 `Pending`，等待正式分配。即使新监听已打开，也不能据此提前确认。 |
| VIP 已进入 `Retiring`，Service 已进入删除、退出管理、移除该地址族或所申请的端点 | 返回 `Rejected`。双栈缩为单栈后暂留的旧族绑定、发布记录和空 LB 不能用于首次确认。 |
| 无法核实 Incus 归属，或绑定与发布记录暂时无法核对 | 返回 `Unknown`，恢复核实后再判断。 |

沿用[现有发布规则](../internal/controller/family_transition.go)。首次分配允许空 LB。已有地址换址时，仍须等新入口具备可用监听并成功发布，才能切换。若发布已提交但绑定尚未更新，先恢复绑定再核实当前地址。

**已有保护继续独立存续。** 上述条件用于首次确认。已确认后，Service 失去后端、停止监听、移除端口、换址或删除，均不构成保护失效或释放。LB 仍须及时关闭失效转发。保护暂时无法核实时保留原责任。确认互斥失效后，显式保护报告 `Invalidated`，普通预留按问题 5.4 自动恢复。

**显式 Claim 在 `Reserve` 期间被误删。** 进入 Terminating 后按问题 2 停止新增使用。LB 重读 Claim，核实 UID、完整 `spec`（含 `intent` 和 `requestID`）未变，确认代次变化仅由删除引起，再结合既有回执和 Incus 实际记录判断原保护是否持续有效。延续已确认的保护无需原 Service 仍然存在或仍持有该地址。

| 核实结果 | LB 处理 |
| --- | --- |
| 原请求已确认，互斥保护持续有效 | 保持 `Reserved` 和原 `requestID`，按当前代次更新 `status.observedGeneration`。仅代次变化时不刷新 `lastTransitionTime`。 |
| 暂时无法核实原确认或保护连续性 | 报告 `Unknown`，按问题 5.4 保留同轮请求的确认历史，阻止接管并重试。 |
| 原请求已明确失效 | 按当前代次报告或保持 `Invalidated`。同址 LB 已修复也不能恢复原请求的成功确认。 |
| 确认首次 `Reserve` 从未建立保护 | 不再建立新保护，不返回 `Reserved`，等待消费者显式请求 `Release`。 |

例如，Incus 已写入保留标记，LB 在写回首次确认时失联。恢复后先回读 Claim。若只能核实标记，无法核实原请求是否已确认，按 `Unknown` 保留保护并重试，不能当作从未建立，也不能仅凭标记补发成功确认。

回写时仍按资源版本核对最新请求。若消费者已改为 `Release`，转入问题 5.6，不能补写旧的 `Reserve` 回执。External NAT 只采纳匹配当前代次的确认，已接纳的映射按原授权和清理规则处理，不基于删除中的 Claim 接纳新映射。

### 普通 Claim 的换址状态（问题 5.2）

**`status.result` 只回答当前 `spec.vip` 是否已受保护。** 新保护生效并持久化后即可返回 `Reserved`，无需等待 Service 切换或旧址清理。须核对 `status.observedGeneration` 与 `metadata.generation`。以下地址字段用于展示进度和辅助恢复，不能单独决定 Service 是否已切换。

| 字段 | 含义 |
| --- | --- |
| `spec.vip` | 管理员期望保留的地址。无需在状态中重复声明。 |
| `status.currentVIP` | 该 Claim 当前生效的地址。换址受阻或等待 Service 切换时仍显示原地址。 |
| `status.candidateVIP` | 该 Claim 已取得并保护、正在等待切换的新地址。仅提交换址申请时不填。 |
| `status.retiringVIP` | 切换后，该 Claim 仍有清理责任的旧地址。完成该份清理后清除此字段，其他 Claim 可继续保护旧地址。 |
| `status.reason`、`status.message` | 说明当前进度或阻塞原因，包括地址冲突、等待切换、旧地址清理失败等。 |

例如，管理员把一份正在被 Service 引用的普通 Claim 从 `192.0.2.10` 改为 `192.0.2.20`。下表省略共同的 `192.0.2` 前缀，空栏用“—”表示。

| 阶段 | `spec.vip` | `currentVIP` | `candidateVIP` | `retiringVIP` | `result` |
| --- | --- | --- | --- | --- | --- |
| 初始保留 | .10 | .10 | — | — | `Reserved` |
| 新地址冲突，报告 `VIPConflict` | .20 | .10 | — | — | `Pending` |
| 新地址已保留，等待 Service 切换 | .20 | .10 | .20 | — | `Reserved` |
| 已切换，旧地址待清理 | .20 | .20 | — | .10 | `Reserved` |
| 清理完成 | .20 | .20 | — | — | `Reserved` |

等待切换期间，新旧地址均受保护。没有获授权的引用者时，普通预留无需等待 Service 发布。换址中途转交资格按问题 5.5 处理。若 NAT 此时对尚未发布的新地址提交 `requireAllocated: true` 的申请，仍按问题 5.1 等待正式分配，不能借用普通 Claim 的 `Reserved` 确认。

### 保留关系的持久化与恢复（问题 5.3）

**每个 Incus LB 单独记录该地址上每份生效 Claim 的 UID 和生效代次。** 保护独立于 Service 存续。复用 Kubernetes 对象和 Incus LB，当前方案不新增数据库、ConfigMap 或内部 CRD。

| 记录位置 | 保存的内容 |
| --- | --- |
| Claim 的 `metadata` 和 `spec` | 申请身份、当前代次、期望地址、使用资格和释放策略。普通申请通过 Finalizer 记录负责部署，显式申请记录意图与请求 ID。 |
| Claim 的 `status` | 已核实的保留结果、实际地址、换址进度、显式释放进度及本轮请求回执。 |
| Service 的 `incus-lb.clemon.icu/binding` 注解 | Service 存续期间各地址族的实际绑定及切换进度，结合发布记录核实。 |
| Incus LB 的 `user.incus-lb.clemon.icu.*` | 部署归属、地址族、当前使用者（如有）和该 VIP 上的生效保留清单。 |

例如，管理员和 NAT 分别保护同一 VIP 时，该 Incus LB 的 `user.incus-lb.clemon.icu.claims` 属性保存如下 JSON 字符串，UID 仅作示意。

```json
[
  {"uid": "claim-uid-a", "generation": 1},
  {"uid": "claim-uid-b", "generation": 3, "invalidationPending": "Confirmed"}
]
```

- **待报告失效。** `invalidationPending` 属于本条 UID 与生效代次，平时省略。示例中的 `Confirmed` 表示确认这一份保护失效，`Unverified` 仅表示可能受影响。其他更新不得抹去或降级已有标记，处理顺序见问题 5.4。
- **建立与换址。** `uid` 取 Claim 的 `metadata.uid`，`generation` 取该份保护在此地址上实际生效时的代次。核实标记已持久化且互斥已落实后才能返回 `Reserved`。换址期间同一个 UID 可同时出现在新旧两个 LB 上。旧地址保留原生效代次，不能因 `spec.vip` 变化就将旧记录改成新代次。问题 5.1 中仅因删除更新回执代次时，Incus 上原保护的生效代次保持不变。
- **独立释放。** 更新清单时保留其他 Claim 的记录。释放只移除已核实属于本次清理的那份记录。显式释放请求的代次可以晚于保留生效代次，须分别核对原保护和最新释放请求。迟到操作不得移除后继保护，同名新 Claim 不能继承旧 UID 的记录。
- **重启与接管。** 在分配和孤儿回收前，按部署、项目和网络核对 Claim 与 Incus LB 清单，结合仍存在的 Service 绑定及发布记录恢复进度。即使没有当前使用者，也要发现并保留带有生效记录的空 LB。Service 删除或 Claim 状态丢失均不能单独作为回收依据。
- **证据不足。** 标记缺失、无法解析或两侧记录不一致时，重新核实受影响的地址。归属或保留责任尚未查清前，阻止其他 Service 接管，不自动删除相关对象。仅凭 UID 和生效代次不能证明某次显式释放已经完成，也不能把旧请求的结果用于新请求。

### 保护失效与自动恢复（问题 5.4）

**确认保护失效后，立即阻止其他 Service 接管。** 按每份 Claim 的当前意图处理。已请求 `Release` 的只走问题 5.6，不再重建该份保护。其余申请中，若有已确认的显式保护失效，先持久化失效结果，再自动修复。仅有普通预留时直接尝试恢复。即使同址重建立即成功，也无法证明原保护始终连续。

| 已确认保留后的观察结果 | LB 的处理 |
| --- | --- |
| Incus API 超时、失联，或归属标记损坏而无法核实 | 报告 `Unknown`，保留责任并重试，阻止新接管。曾确认的同一显式 Reserve 保留 `reason: PreviouslyReserved`，确定从未成功用 `ReserveUnverified`。重试延续原区别，不能跨请求继承或覆盖明确失效。 |
| Kubernetes API 暂时不可用 | 暂停确认，恢复后重读最新请求并核实。不能用缓存中的旧结果覆盖新请求或失效结果。 |
| Claim 状态丢失 | 可完整核实原请求、保护连续且未失效时才恢复 `Reserved`。显式 Reserve 无法排除曾失效时用 `Unknown / ReserveHistoryUnknown`，重试或切主后仍等待核实，不能降为首次未确认。 |
| Service 删除、换址、移除端口或失去后端，互斥仍有效 | 维持 `Reserved`，按 Service 生命周期关闭失效转发。 |
| 已核实目标项目和网络，确认保留对象被外部删除、VIP 被其他主体占用，或受保护端点正在向未获授权的 Service UID 转发 | 判定原保护明确失效，按下述规则分别恢复。 |

**处理顺序**

1. **停止错误转发。** 对可确认自有的错误转发立即停用，在同一次 Incus 更新中给受影响的保留条目标记待报告，不等待 Kubernetes 状态写入。原有合法使用者按问题 7.4 维护。结果不明按问题 6.2 处理。
2. **记录显式保护失效。** 清空后切主也须先处理待报告标记。逐份核对 UID、生效代次、原请求及影响范围。仅对受影响、已确认且仍匹配的显式 Reserve 条件写入 `Invalidated`，回读确认后才清除对应标记。若此时已换 ID，先核对旧回执并清除旧标记，再处理新 Reserve。响应丢失时重读，已进入 Release 只继续释放。
3. **恢复互斥。** 无应报告的显式失效，或对应结果已全部持久化后，才可尝试修复。无需等待 NAT 消费回执。只在核实可安全占址后重建自有 LB，无使用者时保持空 LB，不恢复旧 NodePort。外部占用或归属不明时不接管、不覆盖、不删除。

若停转发时无法查到 Claim，不能确定同址多份保护中哪份受影响，在同一次更新中给可能受影响的条目写 `Unverified`。后续如有证据，再逐份核实失效或排除影响。不能归因时保留标记，报告 `Unknown` 并告警等待人工核实。不能把 TCP 443 的误投算到 UDP 443 上，也不能凭规则已空恢复成功。

若 Incus LB 被误删且 Kubernetes API 无法写入，等待失效记录期间其他集群可能取得该地址，消费者也可能仍读到旧的 `Reserved`。本控制器持续阻止新的接管，共享网络的互斥边界见问题 6.1。

**恢复后的状态**

- **普通管理员预留（`OnDelete`）。** 对仍有效的申请自动重建保护。核实互斥和持久记录恢复后自动返回 `Reserved`，无需管理员修改或重新提交 Claim。
- **显式保护（`Explicit`）。** 对受影响的已确认请求报告 `Invalidated`，无论同址重建是否成功。重试、重启、切主和迟到的旧确认均不得让该请求恢复为 `Reserved`。仍需保护且 Claim 尚未进入删除或释放流程时，由消费者以新的 `requestID` 发起 `Reserve`，LB 重新核实后才能确认。已无需求或 Claim 已进入删除流程时，核清原责任后走显式释放流程。`Unknown` 和 `Invalidated` 都不能替代 `Released`。

同一地址上两类 Claim 并存时，普通预留的自动恢复不能清除显式申请的失效结果。External NAT 收到 `Unknown` 时暂停相关新建和重建，保留已有清理责任。收到 `Invalidated` 时主动撤销依赖该保留的映射。

### 普通 Claim 换址、转交与删除（问题 5.5）

沿用[按地址族切换的现有流程](../internal/controller/family_transition.go) `Current / Candidate / Retiring`。Service 和 Claim 共用同一个发布判断。管理员连续修改地址、变更授权或删除 Claim 时，统一遵循四条规则。

1. **保留已发布的合法分配。** 原 Service UID 继续使用最后正式发布的地址。发布成功后即使旧址尚未退役，也不因 Claim 再次变化而回滚。
2. **清理不再需要的候选转发。** 未发布且不再符合最新声明时，先关闭并核实候选监听和后端，再撤销候选绑定。该地址仍有保留时原地保留 LB。
3. **按最新声明重新核实。** 重新检查授权、其他保留和冲突，跳过已被替换的中间目标。当前地址之外最多保留一个候选或待退役地址，先完成必要清理再取得第三个地址。删除时解除本份 Claim 在新旧地址上的责任，完成清理后移除其 Finalizer。
4. **发布结果或授权先后不明时暂停。** 发布前直接核实授权，提交后、响应丢失或切主时再次核实。Service 状态与 Claim 不能原子提交。最后一次读取后若发生转交、删除或释放，不得仅凭刚提交的发布记录将争议候选视作合法存量。无法确认时暂停该候选转发及交接，不退役旧地址、不据此新增确认。已核实的合法分配照常维护。

例如 A 从 `.10` 换到 `.20` 时，管理员将 `.20` 转给 B。若 `.20` 尚未发布给 A，核实候选转发已清空后即可按新授权处理 B，A 继续使用 `.10`。若 `.20` 已发布给 A，B 须按问题 7.4 等待 A 退出 `.20`。

### 显式释放与回执恢复（问题 5.6）

**写入 `Release` 后停止接受基于该 Claim 的新增使用关系。只有匹配本轮请求的 `Released` 已持久化后，才允许新的 Service 通过其他有效来源接管该 VIP。** 等待确认期间，直接指定 VIP 或引用其他 Claim 均不能提前接管。确认后无需等待消费者读取回执、移除 Finalizer 或删除 Claim。其他生效保留、已有合法分配及冲突规则仍然适用。此顺序约束本控制器的分配路径，其他集群对共享网络的操作边界见问题 6.1。

两种 `Explicit` 申请共用以下流程。按原声明核对 `serviceRef`、类名、VIP 和端点字段，包括可选字段是否存在。整址预留核对 VIP，端点预留还须核对协议和 Service 端口。提前预留未指定 Service 或从未分配给 Service 时，也可以显式释放。

1. **记录请求。** 重读 Claim，核对 UID、原保留目标、`Release` 意图、请求 ID 和代次。已有匹配的 `Released` 即结束。仅对尚未开始的释放，通过 `status` 持久化 `result: Pending`、`reason: ReleaseInProgress`、本次 `requestID` 和 `observedGeneration`。未确认进度写入成功时不执行清理。
2. **解除本份保护。** 排除旧 `Reserve` 和在途操作迟到生效的可能，按原保留身份移除对应的 Incus 记录，完成必要清理。保留其他 Claim 的记录及合法 Service 的转发。若从未建立保留，也须核实旧请求不会再执行。
3. **确认后再接管。** 核实本次释放完成，重读最新请求，按资源版本条件写入 `Released`。写入冲突时重新核实，响应丢失时回读确认。确认前，即使最后一个空 LB 已删除，正常分配、冲突接管和重启恢复路径也须阻止新 Service 取得该 VIP。确认后唤醒等待方，重新检查全部分配条件。

**释放完成的判据。** 首次写入或补写 `Released` 前，须同时核实以下三项。满足条件即可确认，无需追溯上一次删除操作由谁执行。

- **本轮请求有效。** Claim UID、原保留目标、`Release` 意图、请求 ID 和代次均匹配，已确认本轮释放进度持久化。
- **旧操作不会迟到生效。** 旧 `Reserve` 不会再建立保护，已排除可能影响该地址的未决写入。结果不明的创建、更新或删除按问题 6.2 处理。从未建立过保留时也须核实这一项。
- **本份释放目标已达成。** 已核实该 Claim 的保留责任已消除，必要清理已完成，其他保留及合法分配未受影响。若同址 LB 仍由其他 Claim 保留或有合法 Service 使用，无需删除该 LB 即可确认释放。

重试、重启和切主沿用原释放请求。若写入 `Release` 的响应丢失，先回读核实本轮请求，不因超时或新需求取消释放。按最新请求及实际归属判断恢复动作。

| 核实结果 | 恢复动作 |
| --- | --- |
| 确认尚未开始释放 | 先持久化本轮释放进度，再开始处理。 |
| 本轮释放已开始，原保护仍在 | 继续清理该份保护，不重复处理已完成的部分。 |
| 已满足上述三项判据，`Released` 尚未写入 | 只补写本轮确认，不再执行 Incus 删除或修改。 |
| `Released` 已写入，响应丢失 | 回读匹配的确认即完成，不重复释放。 |
| 释放过程中或确认后进入删除流程，代次发生变化 | 沿用同一释放请求，重新核实后按当前代次回写。已完成的释放只补回执，不重置进度、不重复清理。 |
| 已有后继分配或同名新 Claim | 不修改后继对象。仅在原 Claim 和请求仍匹配且释放可证实时补写原回执。 |
| 证据不足或无法排除迟到操作 | 报告 `Unknown`，保留已持久化的本轮释放进度，阻止新接管。恢复后继续核实，不重新发起释放。 |

已记录本轮释放进度后，即使 `result` 变为 `Unknown`，也保留 `reason: ReleaseInProgress`、请求 ID 和已核实的代次，在 `message` 中说明异常。尚未核实进度时不能补造该标记。`ReleaseInProgress` 只证明处理已经开始。不能仅凭该记录、地址空闲、Incus LB 不存在或原标记缺失推断释放成功。

### Claim 状态丢失时的恢复边界（问题 5.7）

重启、切主、写入中断或响应丢失后，重读最新请求，按问题 5.3 至 5.6 核实持久记录和实际归属。LB 不增加专属注解或其他存储。

若整个 `status` 丢失，只自动恢复能够核实的结果。无法判断原请求是否已失效，或无法证实本轮释放已完成时，报告 `Unknown`，阻止受影响 VIP 的新接管，告警并等待人工核实。不能仅凭重建后的同址 LB 恢复旧请求的 `Reserved`，也不能凭地址空闲补写 `Released`。

## 部署与运维

### 标准安装与外部消费者授权（问题 7.1）

**两种部署方式均默认安装 Claim 基础能力，外部消费者由管理员按需单独授权。** 沿用 Kustomize，本阶段不另行维护 Helm Chart。

| 安装入口 | Service 管理范围 | 两种方式共用的安装内容 |
| --- | --- | --- |
| [config/default](../config/default/kustomization.yaml) | 指定业务 Namespace | Claim CRD、LB 的 Claim RBAC、`ValidatingAdmissionPolicy` 及对应的 `ValidatingAdmissionPolicyBinding` |
| [config/cluster-wide](../config/cluster-wide/kustomization.yaml) | 全集群 | 同上 |

Claim 为集群级资源，两种方式均通过共用的 ClusterRole 和 ClusterRoleBinding 授予 LB 下列权限。Service 和 EndpointSlice 沿用原有授权范围。指定 Namespace 部署无需扩大对其他业务 Namespace 的访问。

| API 组 `incus-lb.clemon.icu` 下的资源 | LB 权限 | 用途 |
| --- | --- | --- |
| `vipreservationclaims` | `get`、`list`、`watch`、`patch` | 读取及监听 Claim。准入限制补丁字段，受信 LB 核实归属后只增删负责的普通申请上自己的清理标记。 |
| `vipreservationclaims/status` | `update`、`patch` | 由 LB 独占写入保留、换址和释放状态。 |

**外部消费者按需接入。** 标准安装不向 External NAT Controller 或其他外部控制器授予 Claim 权限，也不预先信任示例中的 ServiceAccount。仓库提供独立的接入示例。管理员为每个消费者指定 ServiceAccount、专属名称前缀及对应的 Finalizer，按问题 3、4.3 和 4.4 配置准入规则。确认策略与绑定生效后，再授予该消费者所需的 Claim 权限，不授予状态写权限或批量删除权限。

接入时配置允许申请的类名。消费者创建显式申请前，按已有部署配置核对类名、VIP 范围和指定的业务 Namespace 能否同时匹配唯一负责方。无匹配或不确定时停止创建并报告原因。没有默认分配方时不得省略类名。配置漂移导致原对象无人接续时应恢复原负责方，不得绕过 Finalizer。

### 收窄管理范围、卸载与降级（问题 7.2）

**先在原配置和权限下完成受影响的清理，再变更范围、版本或授权。** 沿用[现有退出管理流程](operations.md#变更范围与故障恢复)，由管理员安排操作顺序。清理期间保留 LB 和相关消费者所需的权限，让各自的 Finalizer 正常完成。

| 操作 | 变更前须完成的工作 |
| --- | --- |
| 收窄业务 Namespace 范围 | 处理退出范围的 Service 及其关联保留责任，包括 Service 已删除但仍待释放的显式保护。 |
| 收窄 VIP CIDR | 清理将要超出范围的分配和保留，核对当前、候选及待退役地址，包括没有 Service 的纯预留。 |
| 更换 Incus 项目或网络 | 在原目标完成本部署的监听、后端及保留清理，核实没有待处理的自有 LB。 |
| 卸载控制器 | 完成本部署所有受管 Service 的退出和 Claim 清理，确认没有未决写入、保留或待处理的 Finalizer。 |
| 降级到不支持 Claim 的版本 | 解除全部受管保留，完成相关清理，调整仍引用 Claim 的 Service 声明。 |
| 撤销 External NAT 或其他消费者的授权 | 由该消费者完成自己的显式释放，收到匹配的 `Released` 并完成 Claim 删除后，再撤销授权。 |

**单部署卸载保留共享权限与准入。** 只移除该部署专属的资源，保留共享准入策略、Binding 和其他部署依赖的 RBAC。所有依赖方退出后，先撤销全部外部写授权，再移除共享准入，避免仍有写权限的消费者失去身份约束。

**卸载默认保留 CRD。** 标准安装包含 Claim CRD，常规卸载清单须排除该 CRD。不能直接对包含 CRD 的完整安装目录执行 [`kubectl delete -k`](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_delete/)。[删除 CRD 会删除该类型的所有对象](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#delete-a-customresourcedefinition)。只有彻底清理时，管理员确认整个集群已无遗留 Claim、其他部署和消费者也不再依赖该 API，才单独删除 CRD。

**误改后的处理。** 控制器发现已有保留脱离管理范围时，报告异常，保留原对象及清理责任，不因范围变化自动释放或允许接管。管理员恢复原配置、身份及权限后继续清理。本阶段不新增卸载拦截器、迁移工具或自动清理程序。

### 普通预留的管理归属（问题 7.3）

**管理员只填写 `spec.vip` 即可申请纯地址预留。** 首次接管按类名和 VIP 范围确定负责部署，使用该部署[已有配置](../internal/config/config.go)中的 `incus.project` 和 `incus.network`。Claim 无需重复指定控制器、项目、网络或地址池。

| 判断依据 | 普通预留的处理 |
| --- | --- |
| `spec.loadBalancerClass` | 省略时按 `incus-lb.clemon.icu/ovn` 处理。指定其他类时，本控制器不接管。 |
| `spec.vip` | 地址须落在负责部署的 `services.allowedVIPCIDRs` 内。 |
| 提供 `spec.serviceRef` | `serviceRef.namespace` 须在该部署的 `services.watchNamespaces` 管理范围内。默认允许先预留、后创建 Service。 |
| 省略 `spec.serviceRef` | 不依赖任何业务 Namespace。无使用者时以空 LB 封存地址。若从已有分配的 Claim 移除引用，按问题 7.4 处理。 |

**接管后的归属。** 后续调谐先按问题 4.4 的 Finalizer 识别负责部署，再核对最新声明和实际归属。即使 Service 已删除且 Claim 的 `status` 丢失，其他部署也不能按当前 `spec.vip` 重新认领、回写状态或清理。原部署核实 Incus 记录后按问题 5.3 和 5.7 恢复。已有管理痕迹但部署标记缺失、损坏或互相冲突时，保留原有责任，等待核实。

**同一 Kubernetes 集群内管理同一类的不同部署须满足以下配置约束。**

| 配置 | 约束及原因 |
| --- | --- |
| 控制器所在 Namespace | 各部署使用不同的 Namespace，以区分部署 UID 和选主 Lease。 |
| `services.allowedVIPCIDRs` | 各部署的 VIP 范围不得重叠，确保无 `serviceRef` 的纯预留也有唯一负责方。 |
| `services.watchNamespaces` | 各部署观察的业务 Namespace 不得重叠。[Service 管理条件](../internal/controller/desired.go)按业务 Namespace、类型和类名判断，单独划分 VIP 范围无法避免重复调谐。省略或空列表表示观察全部业务 Namespace，因此同类的全集群部署不能与另一独立部署并存。 |

这些约束由管理员在部署时落实，本阶段不自动发现其他部署或检测配置重叠。主备副本属于同一部署。不同 Kubernetes 集群共用 Incus 网络时仍按问题 6.1 处理。

类名默认值仅适用于普通管理员预留，不改变 Service 的管理条件。显式提前预留按申请指定的类名选择负责方。External NAT 等保护已有分配的显式申请必须按原 Service 的实际类名核实。未指定类名的显式申请只由实际负责默认 Service 的分配方处理。已生效的保留脱离管理范围时按问题 7.2 处理。

### 普通 Claim 的使用资格转交（问题 7.4）

管理员可增删或修改普通提前预留的 `serviceRef`（含 UID）。新授权只决定后续分配，不强制原 Service 退出。转交沿用问题 5.5 的发布判断，同址 LB 原地保留。

- **目标地址未被使用。** 新使用者须主动选址并符合最新授权。移除 `serviceRef` 后以空 LB 封存。
- **目标地址已正式分配给 A。** 仅经核实的 A 原 UID 可继续使用。B 或同名新实例须等待 A 换址、删除或退出管理。核实旧转发已关闭后，按最新授权和其他生效保留重新判断，不能把 A 的绑定直接改记给 B。若已移除授权且无人使用，保留空 LB。

等待 A 退出时，核实新代次保护生效并持久化后，更新 `observedGeneration`，报告 `Reserved` 和 `WaitingForCurrentService`，在 `message` 中指出当前使用者。无法核实时报告 `Unknown`。A 退出后清除该等待原因。若其他 Claim 仍阻止 B 接管，B 继续报告冲突，已生效的普通预留仍为 `Reserved`。

### 普通 Claim 的换址范围（问题 7.5）

**不支持跨部署原地换址。** 同一部署的 `services.allowedVIPCIDRs` 可以包含多个网段，普通提前预留允许在这些网段之间进行同族换址。主备切换不改变部署归属。

若目标 VIP 越出原部署的管理范围，由 Finalizer 标识的原部署报告配置错误，维持原有保留、合法转发及清理责任。即使目标 VIP 属于同一集群内另一部署的范围，该部署也不得接管这份 Claim、写入换址确认或移除原部署的 Finalizer。

跨部署迁移时，管理员在目标范围另建 Claim，确认新地址已保留并完成业务迁移后，再删除原普通 Claim。原地址上的其他保留仍按各自的释放策略处理。

## 验收范围与复验重点

已完成[本地验证](vip-validation.md)、[单节点 Incus OVN 验证](vip-validation.md#隔离-incus-验收记录)和[两轮 M3 同址交接](vip-validation.md#m3-联验记录)。跨部署竞争、真实 BGP 路由撤告与多节点故障切主未由本轮覆盖。以下保留原交接中的 L1–L15 及复验方法。同类输入用参数化测试覆盖，涉及错误转发、提前接管或误删后继资源的故障单独注入。

### 1. 地址申请与冲突（L5、L15）

- 组合验证分族注解、直接指定与引用混用、缺失引用、同族重复、跨族和越界。单族错误不能影响另一族，预留本身不触发 Service 换址。单族引用缺失时正常调谐和切主恢复均不能报告全部满足。
- 变更同址申请的调谐顺序，验证已有合法分配不被抢占，合格但互斥的新申请全部等待。无效申请和等待首次确认的 `requireAllocated: true` 申请不阻塞合法分配。冲突解除或最后一份保护确认释放后，等待方重新核实，满足条件时自动接管。

### 2. 保留、授权与身份（L1、L2、L4、L7）

- 按首次核实条件和释放策略组合测试默认值、四种组合及可修改字段。覆盖无 Service 封存、按名称授权、绑定 UID、同名重建。缺少必填字段、端点不完整或试图修改固定字段时拒绝。
- 对照正式分配、仅有 ingress、未发布候选和退役地址。正式分配可以没有后端。核实期间 Service 进入删除、退出管理或移除地址族时不能首次确认，已有保护不解除。错误 UID、类名、VIP、协议或 Service 端口不能得到确认。NAT 必须绑定原 UID 和完整端点。
- 同址叠加管理员和多个端点的保留，分别释放不同端口、协议和消费者的申请。剩余任一保护仍限制新 UID 时，同名重建、直接指定或引用其他 Claim 均不能绕过。

### 3. Service 生命周期及换址（L3、L6）

- 删除 Service 或业务 Namespace、退出管理、换址、移除端口或修改协议时，关闭失效监听和旧 NodePort 转发。保留独立存续，Service 清理不等网关恢复。删除普通 Claim 则只解除本份责任，保留已有合法分配。叠加合法端口变更、后端发现失败和旧 NodePort 被其他 Service 复用，验证不继续转发。
- 以正式发布前后为分界，组合测试换址受阻、连续改址、转交或移除授权、删除 Claim 和切主。核对三个地址字段、确认代次及 `WaitingForCurrentService`。不能凭 `Reserved` 认定 Service 已切换。
- 模拟发布成功但响应丢失，分别覆盖授权稳定和最后复核后授权变更再切主。前者不回滚合法入口，后者在核实前不开放争议候选、不交接、不取得第三个地址。

### 4. 显式释放与故障恢复（L8–L14）

- **误删。** 显式 Claim 进入删除或已写入 `Release` 时，即使原授权匹配也不能新分配或换入受保护地址。已发布的合法分配可继续使用或正常退出。若仍为 `Reserve` 且仅因删除发生代次变化，按问题 5.1 核实原保护，保留 Incus 生效代次。NAT 不采纳旧代次回执，也不基于删除中的 Claim 接纳新映射。
- **保护失效。** 对照已确认、从未成功和失效后状态丢失的 Reserve 转 `Unknown` 再切主。模拟停转发后、失效回执前切主及多份回执部分成功。区分已确认失效与无法归因的误投，后者证据不足时等待核实。逐份核对标记和 `Invalidated`，确认后才修复。原请求不得重新成功。
- **释放中断。** 覆盖未完成即释放、进度写入前后、Incus 清理后、响应丢失和迟到操作。验证释放不可撤销，`Unknown` 保留进度，不补回正在释放的标记。注入 PUT 已过校验但迟到、空规则回读后回滚和迟到删除，验证不凭暂时空闲确认解绑或释放。
- **释放后删除。** 确认前禁止接管，确认后无需等待删除。在移除消费者 Finalizer 后、请求删除前切主，验证只补删原 UID 的已释放对象，不影响后继分配或同名新对象。提前误删时仅匹配当前代次的回执允许移除 Finalizer。

### 5. 权限及部署归属

- 渲染两套 Kustomize 清单，验证新域名、旧协议退出、受限部署权限及卸载保留 CRD。冷启动或切主时拒绝 Claim 列表，验证安全停转发仍可进行。纯独立 NAT 在无 Claim API 和权限下覆盖启动、运行、收尾与退出。
- 用两个外部账号验证 API 强制隔离名称、申请者、Finalizer、状态写入，禁止越权，验证无法匹配负责方时不创建显式申请。失效回执前拒绝更换 Reserve ID，回执匹配且未删除时允许。卸载一个 LB 部署后，另一部署的正常写入仍可用，外部账号越权请求仍被拒绝。
- 由两个范围互不重叠的受信 LB 调谐并核对实际写入，验证不越界改状态、清理标记或 Incus 对象。覆盖跨网段换址、跨部署拒绝、误收窄范围、状态丢失和部署 Namespace 重建。

### 6. 隔离 Incus 验证与 M3 联验

- **隔离 Incus。** 验证空 LB 占址、保留标记、监听与后端清空、路由撤告和恢复、重启后的孤儿回收。模拟外部修改，只修复归属和责任均可核实的记录。共享网络中不抢占其他部署的空 LB，不修改归属不明的对象。单独记录并发首次申请的实际结果。
- **M3。** 先用 IPv4 TCP 验证 A 获得 VIP、确认保留并建立公网映射。网关失联后删除 A，核实 A 可退出、旧 NodePort 停止转发、B 无法接管。网关恢复并核清旧映射后，最后一份保护确认释放且无其他限制时 B 自动接管。核对控制面、Incus 转发及真实连接，确认 B 未收到原属于 A 的流量。

本地模拟、真实 Incus 互斥和 M3 结果分别记录。联验仅使用另行安排的隔离环境。
