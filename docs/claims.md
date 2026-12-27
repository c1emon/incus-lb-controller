# 安装与授权

使用支持 CRD IP CEL 和稳定版 ValidatingAdmissionPolicy 的 Kubernetes，验收基线为 1.37。先安装 config/claims 共用资源，再应用 config/default 或 config/cluster-wide。两者均包含同一份 CRD、主资源准入策略、Deny Binding、LB ClusterRole 和默认部署绑定。多部署时统一维护策略中的 LB 用户名列表和 ClusterRoleBinding 的 subjects。每个部署使用不同 Namespace、互不重叠的业务 Namespace 和 VIP CIDR。不要让另一个部署的默认清单覆盖共享策略。

管理员以具备相应 RBAC 的用户身份申请普通预留。先将 [示例](../config/examples/admin.yaml) 调整到目标范围，再执行 `kubectl create -f config/examples/admin.yaml`，用 `kubectl get vipreservationclaim git-server-v4 -o yaml` 对照 UID、generation、status.observedGeneration、result 和三个地址字段。省略 serviceRef 可封存。普通业务账号无须 Claim 权限。完整字段与状态见[协议](vip-reservation.md)。

## 单独接入消费者

创建 Explicit Reserve 时一次性提供 `incus-lb.clemon.icu/unstarted: v1`，Go 使用 `lbapi.UnstartedAnnotation`。普通申请禁用此键。消费者不得改删或补发，更新前重读对象，避免用创建模板覆盖。每轮生成新 requestID，重试沿用本轮 ID。消费者只按公开回执授权，内部进度供恢复和诊断。

1. 默认策略没有受信消费者。按实际账号调整 [策略补丁](../config/examples/consumer-patch.yaml) 和 [单独授权](../config/examples/consumer-rbac.yaml)，删除不需要的示例账号。前缀不得交叉。示例的 ext-nat- 账号须绑定原 UID 和完整端点，ext-example- 可提前预留。二者均须声明 incus-lb.clemon.icu/ovn。
2. 在部署源的 Kustomize patches 中按 kind ValidatingAdmissionPolicy 和名称 claims.incus-lb.clemon.icu 应用补丁，保持共享策略一致。核实变量顺序、策略编译、Binding 生效和越权 dry-run 确实被拒，再授予消费者权限。授权允许集群级读取，禁止批量删除和状态写入。
3. 消费者在创建前从已知部署配置筛选类名相等、CIDR 包含规范化 VIP、业务 Namespace 在范围内的负责方。仅当恰好匹配一个时创建。无匹配或多匹配都报配置错误，不自动降级。身份、前缀、类名或字段错误先检查 API 拒绝信息。更换 Reserve ID 必须有同代次原请求的 Invalidated 回执，显式释放必须换 ID，之后不可撤销。收到本轮 Released 后才能移除保护标记。

参考 [Go 接入示例](../examples/consumer/preflight.go)。VIP 使用普通 IPv4 或 IPv6 地址。即使 CIDR 包含 `::/0`，也不能使用 IPv4 映射地址（如 `::ffff:192.0.2.1`）或带区域标识的地址（如 `fe80::1%eth0`）。预检失败时不会调用创建函数。删除使用默认或 Background 策略，避免引入其他级联删除标记。

### Go 公共接口

消费者可导入 `github.com/c1emon/incus-lb-controller/api/v1alpha1`，以下使用别名 `lbapi`。通过 `lbapi.AddToScheme` 注册 Claim 和列表类型。动态客户端使用 `lbapi.GroupVersion.WithResource(lbapi.VIPReservationClaimResource)`。

创建 Claim 时将 `Status` 留为零值，JSON 和 Kubernetes 非结构化转换会省略 `status`，已填充的回执仍按原字段序列化。修改缓存对象前对 Claim 或列表调用 `DeepCopy()`，副本中的元数据和 `serviceRef` 可独立修改。空指针调用 `DeepCopy()` 或 `DeepCopyObject()` 返回 `nil`，列表副本保留 `nil` 与空切片的区别。

申请、释放和核对回执时使用 [Claim 常量](../api/v1alpha1/constants.go)。例如，显式保护使用 `lbapi.ReleasePolicyExplicit` 和 `lbapi.IntentReserve`。只有核实对象身份、请求内容、`requestID` 和 `observedGeneration` 后，才能将 `lbapi.ResultReserved` 作为本轮成功回执。遇到未知的 `reason` 时保留原值，不能据此推断成功或释放。

[Service 常量](../api/v1alpha1/service.go) 包含类名、分族注解和条件类型。绑定注解和 Service finalizer 由 LB Controller 维护。显式消费者使用自己的 finalizer。

## 核实 Incus 归属

在目标项目和网络按规范化 VIP 回读，检查 `user.incus-lb.clemon.icu.` 下的 deployment-namespace-uid 和 family。仅使用时 service-namespace、service-name、uid 三项齐全。使用且保留时另有 claims，例如 `[{"uid":"a","generation":1}]`。仅保留时移除三项使用者字段，claims 非空，ports 和 backends 均显式为空数组或 null。description 和其他 user 属性不授予权限。

遇到残缺身份、重复 UID、未知代次或字段缺失时保留现场，核对 Kubernetes UID 和原部署。ETag 冲突后按新快照重新计算。已知 POST、PUT、DELETE 结果不明时，核实服务端原操作、回滚和最终规则，不能凭一次 GET、重试成功或等待固定时长解除争议。其他地址可独立继续。Confirmed 表示须补报失效，Unverified 需要额外证据才能归因。不要手工覆盖清单或删除再建空 LB。

当实际后端端口与 Service 的 NodePort 不一致时，先检查同协议端口是否已由其他 UID 使用。全局观察能确认旧端口未复用时，正常变更可继续调谐。仅观察指定 Namespace 时，若无法排除范围外复用，控制器停止可疑转发并保留 Unverified。管理员应核查集群范围内的端口归属和变更时间，再核对网关流量与映射记录。清单无法读取时仍检查绑定中 pendingOperations 的地址，不能仅查看 Current、Candidate 和 Retiring。

## 换址与退出

同族普通预留可修改 VIP。先看 observedGeneration，再看 currentVIP、candidateVIP、retiringVIP 和 Service 发布条件。Reserved 只证明申请地址上的保护已落实，切换还需要目标有后端并完成发布。WaitingForCurrentService 表示原合法使用者继续运行。跨部署请在目标部署另建申请，迁移完成再删除旧申请。

部署此版本时先更新共享 CRD。普通 Claim 的可选字段 `status.currentVIPGeneration` 记录 currentVIP 的实际生效代次，换址期间可以小于 observedGeneration。旧址标记缺失时按原代次恢复。若状态与 Incus 都无法证明原代次，控制器报告 Unknown / PreviousVIPUnverified 并阻止接管。请核对原始记录，切勿按当前 generation 减一推算。

显式 Reserve 首次落标前会先写入 Pending / CheckingRequest。发生写冲突后，控制器按首次确认条件重新核实。若已确认的保护条目与对应监听同时缺失，无法排除中断时，补回的标记带 Unverified，原请求保持 Unknown。这也适用于已无使用者的空 LB。其他协议可以独立更新。有期望监听被阻止时，Service 的 Reconciled 为 False。

确认 Service 退出时，对照 Incus 监听和后端、使用者三项、每份 Claim 的 UID 与生效代次。清理失败时同址积压只计一次。安全解绑后即使有空 LB，原 Service 的清理积压也应清零。保留对象没有业务监听，不能据此认定缺少合格后端，也不能将该地址分配给无资格的 Service。

## 释放、切主与排障

Service 的 `IPRequestSatisfied` 按族记录发布所用的 Service `resourceVersion`，通过 Claim 发布时还记录 `via Claim UID` 和原 UID，与 ingress 同次提交。绑定的 `currentVersion` 用于区分同一地址的不同发布，仅比较是否相等。绑定丢失或回退后，同名新 Claim 不能证明原授权。若候选发布有争议，检查该 UID、Incus 保留条目和实际 Service 使用者。控制器暂停交接并继续维护仍能单独核实的旧入口。

外部账号按 Claim UID、完整目标、intent、requestID 和当前 generation 核验状态。删除中的 Reserve 停止新增使用。即使删除改变代次，保护标记仍是原生效代次。Release 使用新 ID，确认前不撤销、不换 ID。Pending / ReleaseInProgress 表示已持久化本轮进度。Unknown 可能仍保留该进度。只有匹配的 Released 允许消费者用 UID 和 resourceVersion 前置条件移除自身 Finalizer，再按最新版本删除原 UID。中断后也要扫描已无标记的待删对象。

- Claim API 不可用时先恢复 CRD、权限和 ListWatch。用 Service、绑定和 Incus 单址回读确认已移除的端口不再转发。等待全局读取恢复再确认解绑。不要靠移除 Finalizer 消除告警。
- PreviouslyReserved 按连续保护核实，ReserveUnverified 需要重新核对首次分配，ReserveHistoryUnknown 需要人工查明历史。Invalidated 要求消费者撤销依赖映射，旧 ID 不得复用。Confirmed 待补报，Unverified 不足以断言某协议的端点已失效。遇到不明误投保留记录并核查 Incus、Service 端口及网关日志。
- 首次 Reserve 尚无回执、历史写入痕迹或未决操作时，若单址回读和清单查询连续失败，控制器会保留空状态并重试。消费者须等待本轮有效回执。若已确认的保护遇到 Service 列表读取失败，控制器会尝试单独读取原使用者，保留可核实的合法监听并撤销过时的 NodePort。
- 误删的显式 Reserve 若已明确被拒绝，且没有保留标记、地址记录或未决操作，不会阻塞其他合法申请。消费者仍须完成 Release。已生效或历史不明的保护继续阻止接管。
- 首次确认前可请求 Release。控制器凭受保护的初始注解和持久化检查点接续，切主无需重放监听。凭据已消耗且进度丢失时保留责任并等待核实。
- 删除普通 Claim 时，控制器按 UID 检查 Incus 清单，包括换址后已不在 spec 和 status 中的旧址。若其他部署的 LB 上仍有该 UID，或待清理地址的新归属无法核实，控制器保留 Finalizer，不修改其他部署的 LB。请核实部署归属和原保留记录，待负责方完成清理后由控制器重新核验。
- 同一 UID 出现在另一地址族，或禁止换址的 Claim 出现在其他 VIP 上时，先核对原始申请和 Incus 归属。控制器不会把不符合换址规则的地址当作历史地址自动回收。
- 显式 Release 在确认前还会按 UID 查询整个目标网络的清单。异址残留或清单查询失败会阻止 `Released` 回执。请保留原请求和 Finalizer，核清残留归属后等待重试。
- 若同址 TCP 和 UDP 分别受保护，且控制器能读到各自的 Claim，只撤销 TCP 时不会给仍保留的 UDP 写入失效事件。若连 Claim 都无法读取，仍须按 `Unverified` 核查可能受影响的保留。
- 逐址查看 Service Binding 或 Claim Status 的 pendingOperations，包括地址槽之外的记录。按下文条件核实，禁止批量清空。
- 收窄范围、卸载和回退遵循[运维说明](operations.md)。先在原配置处理全部责任，保留共享 CRD、策略、Binding 和其他部署的权限。不要删除整个安装目录。只有全局清理完成并撤销全部外部写权限后才可单独移除共享准入和 CRD。

## 新协议的证据与动作边界（分阶段实施）

前台、巡检和重启恢复共用同一组判断。监听事件只触发重新读取。未查、不可读、已核实不存在、已核实存在和冲突分别处理。清单须另行确认完整性。Kubernetes resourceVersion 和 Incus ETag 各自只用于对应对象的条件复核。

| 证据 | 能据此决定的事项 | 仍需核实的事项 |
| --- | --- | --- |
| Claim UID、请求 ID、原始代次与内部进度 | 同轮历史、释放检查点、已失效实例 | 当前标记、实际连续性与未决写 |
| 直读原 Service、绑定和发布记录 | 使用者身份、端点是否撤销、地址是否正式发布 | Incus 实际监听、后端及同址竞争 |
| 单址快照与完整位置清单 | 归属、标记代次、待报事件和旧地址 | 原请求是否确认过、迟到操作是否终结 |
| Service 与 Claim 上的未决记录 | 同网络同 VIP 上需要阻塞的动作 | 调用终结及实际后置条件 |

- 首次超时保留未确认。曾确认后超时保留互斥，明确中断则永久失效。A@1、B@2 依次失效后，A@3 必须独立核实首次资格。仅删除推进观察代次时沿用已核实的原轮。提前 Release 已有启动检查点时可接续，已完成时只补回执。
- 只有 OnDelete 且 requireAllocated 为 false 时，才允许同部署范围内同族换址。异主、跨族、代次超前或显式多地址均阻止清理。兄弟保护有事件时可独立移除符合条件的标记，不能抹去事件归属或删除 LB。
- 地址槽和标记丢失时，有效的 `status.protection` 仍阻止其他主体接管和回收。普通 Claim 只有在原 UID、部署、地址、代次与完整清单相符，且能唯一确定原地址时才恢复槽位。提交释放成功或移除清理保障前，再读取同一网络上的 Claim 和 Service 未决记录。
- Service LIST 失败时，若直读和完整规则证明 TCP 443 已撤销、UDP 443 合法，且可安全裁剪、无转发风险未决写，只撤 TCP 和不再使用的后端。确有危险且可能有迟到转发写时整址停转，UDP 连带停止不构成失效。仅有争议不触发停转。未核实归属或规则时禁止盲写。
- Incus 清单读取失败时，仍可按已知 VIP 单独核实危险。其他命名空间不可读、停转失败或准入暂停，都不能抹掉已确认的 LB 消失、归属冲突或端点误投。证据只适用于原请求实例及受影响的端点。

## 旧测试协议切换与回退

普通申请的清理凭据为 `incus-lb.clemon.icu/cleanup-v1-<部署 Namespace UID>`。旧版清理凭据不能授权接管。禁止手工改写前缀。显式请求每次确认前核实标记的唯一位置和原代次。首次处理若遇同址争议，保留 unstarted 等待重试。已失效后续订并立即 Release 时，只允许跳过一轮未建立的续订，原标记必须唯一且可核实。

1. 暂停全部共享方的新申请和重新分配。由旧消费者解除依赖，按旧协议 Release，核实匹配的 Released 后移除各自的 Finalizer。普通申请、受影响的 Service 由旧控制器完成退出。禁止强删、直接移除保障、补注解或清除争议。
2. 核清原责任、历史和操作终态，停止所有旧写入者。只有独立确认不再有迟到执行和回滚风险后，才可用新二进制和对应部署的配置、身份运行一次 `incus-lb-controller --check-cutover --writers-settled`。后一个参数是操作者的明确确认。历史不明或仍有未决操作时不得给出确认。此模式只读，退出后不启动调谐。
3. 对每个部署和网络分别检查。预检要求共享 CRD 的 Claim 清空、部署可见的 Service 无 Binding 或清理保障、整个目标网络无控制器归属或保护键，包括异主残留。清单读取失败、预检非零退出或覆盖不全均停止切换。无关资源保持原样。通过后安装配套 CRD、准入和权限，验证字段回读和拒绝行为，再启动新版和适配后的消费者，以新 UID 重建。禁止混跑。
4. 回退同样先由当前版本完成退出、停止写入并复核，再协调恢复整套配套版本。无法清空时保留当前版本。日常重启不执行清空预检。

## 共享 Service 准入

两套标准安装都通过 `config/claims` 安装 `services.incus-lb.clemon.icu` 策略及同名 Deny 绑定。保留完整的 Service 与 status 匹配范围，禁止按业务标签筛选。业务方更新、替换对象时应原样保留 binding 注解和 cleanup Finalizer。删除使用正常 DELETE。

多部署由同一管理方维护 Service 策略首个变量的 JSON 字符串数组、Claim 策略的 LB 身份列表及两个共享 ClusterRoleBinding 的 subjects。每个身份形如 `system:serviceaccount:<部署命名空间>:incus-lb-controller`。退出前先完成本部署清理，停止写入，仅移除该账号，保留共享策略、绑定和其他账号。复核剩余部署的策略读权限与正常写入。

控制器通过 SelfSubjectReview 核实自身身份，启动和接管后逐轮直读 Service 策略及拒绝绑定。要求类型检查已观察当前代次且无警告。读取失败、匹配范围或表达式改变、身份缺失时仅保留必要的紧急停转。恢复前核查缺口期间可能改动的 Binding、Finalizer、原 UID 和未决操作，排除迟到及回滚风险后恢复准入并重新核对责任清单。策略当前有效不能证明此前无人绕过。确认失效后按[准入缺口解除步骤](operations.md#service-准入缺口的人工解除)核实选主 Lease 上的事件。

## 未决操作人工核实

从日志按 subject、vip、operation 和 phase 定位原 UID，再核对部署 UID、Incus endpoint、项目和网络。Prepared 无发送权，可由控制器按原版本撤销。Settled 等待实际状态复核。Dispatching 缺少终结证据，即使当前规则符合预期也不能重发。不得以等待时长、连续 GET、ETag 变化或重启解阻。

Claim 发起并能核实归属的停转记录在原 Claim 上，即使 Service 尚在。单次紧急停转的调用已明确终结，后置读取或清除检查点失败时，原任期可按同一主体、网络、VIP、批次、修订号和原使用者复查。切主、增加尝试或更换使用者后，原终结证据不能单独解除争议。

1. 隔离旧执行者，核实对应服务端调用、全部迟到执行与回滚已结束。无法核实就保留阻塞。核对当前归属、使用者、规则、标记、其他主体和待报事件。
2. 例如，已证明指定 PUT 成功终结，重新直读原主体，检查 UID、resourceVersion、网络、VIP、operation.id 及 Dispatching 阶段仍与核实时一致。使用受信身份按该 resourceVersion 条件更新，仅将该 operation 的 phase 改为 Settled、outcome 改为 Succeeded。Claim 使用 status 子资源，Service 只改 Binding 内该记录。明确拒绝或已证明未发送时分别使用 Rejected 或 Unsent。冲突后重新核实，交由控制器复查后置条件及清除记录。
3. emergencyStop 另行核对整批尝试，单次成功不能结清前序风险。只有核清整批并复查实际状态后，条件匹配相同主体、VIP、batch、revision 和 resourceVersion 才可移除该聚合。若还有常规 operation 必须原样保留。新增尝试会改变 revision，旧结论立即失效。进程仍持有本地未决记录时，核实并隔离该进程后重新读取持久记录。
