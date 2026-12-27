# VIP 保留验收与跨仓交接

本地验收日期为 2026-12-26 至 2026-12-27。使用本仓实现、隔离的 Kubernetes 1.37 API Server 和 etcd。Incus HTTP 及内存替身不提供真实 OVN 转发。单节点 OVN 与 M3 隔离联测结果见下文，和本地替身测试分开记录。

## 本地结果与证据

| 范围 | 已检查的现象 | 主要入口 |
| --- | --- | --- |
| L5、L15 竞争与输入 | 多个互斥申请等待，合格申请自动接管。单族引用失效时健康族仍发布，整体条件为 False | TestNewClaimsAndServicesCompete、TestOneFamilyAndStaleMapping、TestIndependentClaimWatch |
| L1、L2、L4、L7 预留与身份 | 四种组合、名称隔离、原 UID、申请者权限、端点和正式发布。无后端仍可确认 | TestClaimAdmission、TestFirstVerification、TestLocalProtectionFlow |
| L3、L6 生命周期 | 清除旧 NodePort、保留空 LB、授权转交、连续换址、撤销未授权候选、清理积压 | TestClaimProtectsAfterExit、TestClaimSwitchAndTransfer、TestRestoreBeforeThirdAddress、TestLatePublicationCannotPromoteTransferredCandidate |
| L8–L14 故障与释放 | 区分三种历史，核实停转发事件、相同端口不同协议、误删、迟到操作、部分释放、响应丢失、切主补报和原 UID 补删 | TestProtectionHistoryOnFailover、TestStopEvidenceSurvivesFailover、TestReleaseCheckpointsAndLostResponses、TestUnknownOperationBlocksHandoff、TestReleaseCannotConfirmLateDelete、TestClaimAdmission |
| 权限与部署 | List 被拒时仍可停转发，受限观察、多部署撤权、Namespace 重建和共享准入 | TestIndependentClaimWatch、TestManagerNamespaceWatch、TestClaimAdmission |
| 集成 | 管理员预留后 A 引用，模拟 NAT 分别保护 TCP 和 UDP 443。删除 A 后三份保护仍在，同名 B 等待。释放 TCP 后切主，新 Manager 经 Lease 当选并重新调谐 B，保留管理员与 UDP 两个 UID。最后释放 UDP 后 B 接管，无需等待消费者删对象 | TestLocalProtectionFlow |

运行 `go test ./...`、`go vet ./...`、`go build ./...`。将本地 setup-envtest 所在目录加入 PATH，使用 `setup-envtest use -i -p path 1.37.x` 的输出设置 KUBEBUILDER_ASSETS，运行 `./hack/test-envtest.sh`。脚本带 race 和 count=1。另运行 `kubectl kustomize config/default`、`kubectl kustomize config/cluster-wide`、`openspec validate add-vip-reservation-claims --strict`。不要将现有集群配置传给测试。TestManagersTransferPublishedVIP 使用真实 Lease 和两个 manager，Claim 写入中断则以重建调谐器、共享 API 和替身状态验证。HTTP 测试模拟丢响应和回滚后的状态，未模拟真实 OVN 事务或网络时序。

复审后的重点回归包括只改保留标记的条件写入、完整替换旧配置、异常归属逐址核实、争议候选复核、仅保留对象停转发、未决写入与回执丢失。测试中区分聚合事件的时钟采样，防止同一 Service 下不同警告因同名碰撞影响聚合断言。详细边界见[排障说明](claims.md)。

### 故障组合回归

`TestManagersTransferPublishedVIP` 在新主接管后，先确认同一 Service 当前代次的 `Reconciled=True`，并等待 `resourceVersion` 连续两个测试调谐周期保持不变。外部替身在下一次单址读取时清空规则，避免在读取与条件提交之间额外制造写冲突。测试要求漂移注入确实触发、恢复原规则、没有重复创建 LB，且写前检查点确实推进了 Service 版本。收尾后 Binding 及其他注解恢复原值，Spec、Status 和 Finalizer 不变。

| 故障顺序 | 断言及本地用例 |
| --- | --- |
| 同址 TCP 换 NodePort，读取 Service 列表失败 | 列表不可读时连续两次核查，只有 TCP 带有待核实事件，UDP 监听保持有效。重启调谐器并恢复列表读取后，UDP 回执仍为 `Reserved`。TestPartialStopDuringServiceListFailure |
| 显式 Release 期间切主，另一地址族残留相同 UID | 不改动异址对象，残留清除前不确认 Released。TestExplicitReleaseRequiresNoOtherMarkedAddress |
| 首次 Reserve 单址和清单连续读取失败，或已确认后 Service 列表不可读 | 首次请求恢复后重新核实。已确认的请求按原使用者单独核实监听，保留合法规则并停止错误 NodePort。TestFirstReserveRetriesAfterPointAndInventoryFailure、TestServiceListFailureAfterClaimView |
| 异族残留标记、误删被拒绝的首次请求、同族来源错误 | 不恢复或回收异族记录。无生效证据的已拒绝申请不参与竞争。错误信息指向对应注解。TestCrossFamilyMarkBlocksRecoveryAndDeletion、TestDeletingRejectedReserveDoesNotCompete、TestSourceErrorNamesActualAnnotation |
| 首次确认前 Release，清单超时或监听落后于直接读取 | 新主根据初始凭据和持久进度恢复。仅有历史不明回执不能确认释放。TestObservedCancellationBeforeFirstReconcile、TestCancellationWatchBehindDirectRead、TestLostReleaseHistoryRemainsUnknown |
| 普通 Claim 换址后丢失状态，旧址仍有原 UID 或新归属无法核实 | HTTP 替身验证异属清单冲突。调谐测试验证保留 Finalizer，原 UID 清理且归属可核实后继续删除。TestClaimInventoryDetectsForeignMark、TestOrdinaryCleanupRetainsFinalizerForForeignMarkAfterStatusLoss、TestCleanupRequiresVerifiedForeignSnapshot、TestOrdinaryCleanupAfterForeignSuccession |
| 同一 Claim 往返换址、恢复旧绑定再转交 | 仅为核实过的候选记录 Claim UID 与代次。恢复 Current 不推断原授权，早于本轮保留的发布记录不能授权新候选。TestRepeatedMoveCannotReusePreviousClaimPublication、TestTransferWhileSwitchAwaitingCheckpoint、TestRestoringCurrentDoesNotInventClaimSource |
| 换回待退役地址、解绑失败和换址中转交 | 原地保留最新目标，清理未完成前不取得第三址，争议期间维持已核实的旧入口。TestReturnToRetiringAddressReusesObject、TestTransferUnpublishedCandidate、TestTransferWhileSwitchAwaitingCheckpoint |
| 旧址有后继、同址 network forward 已占用 | 普通删除和退役只补收尾，创建前已核实的 forward 冲突解除后可重试。TestOrdinaryCleanupAfterForeignSuccession、TestAPIConfirmForwardAfterCreate500 |
| 全网扫描耗时、无使用者的空 LB 丢标后出现误投 | 撤回回执独立计时，丢失停转发证据时不能恢复原请求成功。TestWithdrawSuccessAfterSlowScan、TestOwnerlessStopDuringClaimOutage |
| 同址授权落标后立即换址、旧绑定回滚后候选撤权 | 恢复已核实的中间代次，拒绝给未发布的旧地址重新开放转发。TestMoveAfterInterruptedAuthorizationUpdate、TestRolledBackCurrentCannotReopenTransferredCandidate |
| 首轮成功回执冲突、释放后另一部署先接管 | 切主后重核首次条件，后继归属和标记均可核实时只补释放回执。TestFirstReserveStatusConflictAfterCommit、TestReleaseReceiptAfterForeignSuccession、TestForeignSuccessorEvidence |
| Claim 列表失败、单查超时、丢标或误投 | 分别验证 Service、Claim 先出队时的停转发、归因、回执和同步条件。TestStopWithoutMarkerAndClaimList、TestServiceFirstWithClaimListUnavailable、TestClaimTimeoutDoesNotCancelShutdown、TestClaimDetectsMisrouteWithoutWaitingForResync、TestPendingEndpointDoesNotReportSuccess |
| 绑定残缺、未决 POST 后回执失败并立即释放 | 保留跨主争议，不能提前接管或报告 Released。TestIncompleteBindingStillBlocksLateDelete、TestReleaseCannotEraseUnreportedPost |
| 普通修复前对象消失、Claim 列表不可用或部署标识缺失 | 先撤回失效确认，拒绝跨部署收养。TestOrdinaryRepairChecksActualCreateSnapshot、TestClaimListFailureWithdrawsReadableSuccess、TestMissingClaimDeploymentCannotBeReadopted |
| 绑定回退、旧址再次发布、候选转发丢失或转交 | 复核实际规则，保留合法发布并清理未发布的旧使用者。TestRollbackRetiringIsPublishedAgain、TestCandidateRulesLostBeforePublication、TestTransferUnpublishedCandidate、TestCandidateDuringServiceOutage |
| 写冲突、端点待核实与 API 故障 | 保留可证实的 Current 和其他协议的更新，移除已删除端口的指标。TestCurrentConditionalWriteConflictPreservesPublication、TestScopedRemovedListenerMayHaveBeenReused、TestOutagePrunesRemovedListenerMetrics |
| 误删显式保护、普通换址期间丢标和状态丢失 | 恢复原生效代次并核实 CRD 存储。TestMisdeletedProtectionRebuildsOriginalHold、TestClaimSwitchAndTransfer、TestLocalProtectionFlow |
| 丢失状态、切主、Service 先出队 | 有历史线索或重建标记时不能抢先取得地址。TestServiceBeforeHistoryRecovery |
| 首次确认遇到误投，或停转发遇到 412、误删与缺标 | 不确认错误端点，原请求不能因覆盖规则恢复成功。TestMisdirectionAtConfirmationAndRepair、TestStopEvidenceAfterETagConflict |
| 未决写入期间多端口撤销其中一项 | 无法局部裁剪时清空转发。TestPartialShutdownDuringUncertainWrite |
| 槽位外 DELETE 超时，或释放时未决回执首次写入失败，随后切主 | 保留清理责任和未决操作，不能按暂时缺失确认释放。TestExitDisputeOutsideSlots、TestRetryDisputeReceiptBeforeFailover |
| 保护标记来自不可能的未来代次 | 显式释放和普通删除均停止清理。TestCleanupRejectsFutureMarker |
| Incus 清单与单址均不可读 | Kubernetes 仍可写时撤回旧成功。TestInventoryFailureWithdrawsSuccess、TestOfflineInventoryAndPointRead |
| 未发布候选转交 | 直填地址和引用均保留旧 Current，解除候选使用者并允许新授权方取得地址。TestTransferUnpublishedCandidate |
| 无使用者的自有 LB 丢失全部保留标记 | 拒绝接管和删除，凭原保护证据原地补标。TestUnmarkedReservationRequiresEvidence、TestUnmarkedEmptyReservationRepair |
| 失效后换请求、原使用者丢失、同址多份释放 | 先保留原互斥，再核实新申请。各份释放互不吞掉失效证据。TestRenewalKeepsExclusionUntilRelease、TestOwnerLossWithMarkerBlocksTransfer、TestMismatchedOwnerInvalidatesEvenWhenIdle、TestReleasePendingSiblings |
| 普通 Claim 换址或槽位外删除时补写失败 | 按最初的地址与操作补写。TestClaimCheckpointSurvivesAddressChange、TestExtraClaimDeleteRetriesCheckpoint |
| 缺标与 Service 列表故障叠加、单栈复用双栈旧端口 | 不丢失停转发证据，按族归因。TestStopWithoutMarkerAndServiceList、TestNodePortReuseRequiresSameFamily |
| 候选发布与再次改址、同名 Claim 重建或 API 中断交错 | 在发布记录中保存原 Claim UID，绑定回退后核实原授权与同址责任。检查周期回收、首次确认与绑定全部丢失时的保护。TestNewRequestAfterDirectPublication、TestRecreatedClaimCannotAcknowledgeOldPublication、TestCandidateDuringClaimOutage |
| 发布后连续改址或丢失归属 | 已确认的中间地址可继续切换，外部占用不再发布。TestRepeatedClaimMoveAfterPublication、TestLostCandidateWithSnapshotRecovery |
| 重建占址请求超时、解绑前丢失使用者 | 保留失效回执与未决写入，先核实停转发再结束清理。TestRenewalRestoreDisputeSurvivesFailover、TestOwnerlessExitMustStopBeforeFinalizing |
| Claim API 中断时退出 | 已核实归属的清理责任计入指标，解绑后清零。TestExitCountDuringClaimOutage |
| 只剩最后一份保护时使用者身份丢失、受限部署移除端口 | 删除前查验实际使用证据，无法排除范围外复用时仅对涉及的端点保留待核实记录。TestLastClaimCannotDeleteVIPWithMissingOwner、TestScopedRemovedListenerMayHaveBeenReused |

这些用例分别在控制器替身与 Incus HTTP 替身上验证状态机和请求行为。切主替身重新构造调谐器与客户端，只继承部署配置与服务端数据。进程内未决写入、故障开关、回调和指标不继承，持续故障需在新副本显式注入。TestRestartOnlySharesServerState 检查该边界。未执行真实网关切换。

复审补充了状态写入失败后清单仍不可用、Service 绑定补写与迟到回滚、未决写入叠加缺标、同址其他协议遇到 412、正常换端口、换址后保留原未决记录及缺标与已有正式发布矛盾的用例。补写测试要求旧主在交接前至少获得一次可成功写入的机会。没有任何持久证据就失去旧主时，仍受[设计中的迟到操作边界](vip-reservation.md#切主与迟到的-incus-写入问题-62)限制。

### 状态模型重构验收

以下按三份差异规格的需求顺序列出 14 条需求、48 个场景的本地证据。场景号在每份规格内从 1 开始。每行列代表性用例，同一用例可覆盖多个场景。

| 规格与场景 | 需求与检查点 | 测试入口 |
| --- | --- | --- |
| vip-reservation-claims 1–3 | 显式请求身份，非相邻重复 ID、删除代次、跳过续订 | TestReleaseSkipsUnobservedRenewal、TestDeletionCannotAdvanceMarker、TestReusedRequestIDNeedsFreshQualification、TestMisdeletedReserveUsesOriginalGeneration、TestRenewalPreservesOriginalUntilQualified、TestRequest |
| 4–8 | 首次资格、显式确认对象、初始凭据、提前释放与丢失进度 | TestEarlyReleaseAfterDispute、TestInitialReserveAfterDispute、TestFirstVerification、TestClaimProtectsAfterExit、TestClaimAdmission、TestCancellationWatchBehindDirectRead、TestLostReleaseHistoryRemainsUnknown |
| 9–14 | 申请隔离、部署重建、唯一负责方、单向消费和普通协议身份 | TestLegacyOrdinaryClaimBlocked、TestForeignProgressDuringOutage、TestClaimAdmission、TestMissingClaimDeploymentCannotBeReadopted、TestForeignProgressCannotBeAdopted、TestConsumerPreflight、TestReleaseProofInterruption、TestIntentChangeWithInitialCheckpoint |
| incus-service-load-balancing 1–3 | Service 专属字段、正常退出、策略失效 | TestServiceAdmission、TestAdmissionOutageAllowsOnlyStop |
| 4–5 | 准入缺口持久化、跨主阻塞、再次失效和切换检查 | TestServiceAdmission、TestRepeatedAdmissionGapRequiresNewReview、TestStandbyPersistsGapAcrossRenewal、TestStandbyPersistsGapWhenLeaseAppears、TestStandbyRetryPreservesReviewAfterLostResponse、TestCutoverLeaseRequiresNoGap、TestAdmissionFailureWithdrawsMisroutedReceipt、TestAdmissionTimeoutPreservesConfirmationHistory |
| 6–10 | 同名异址、跨命名空间竞争、孤儿恢复、既有授权、缺失原主体 | TestSameNameServicesKeepIndependentListeners、TestCrossNamespaceSimultaneousRequestsWait、TestOrphanReservationRecoveredAfterRestart、TestNewClaimsAndServicesCompete、TestServiceArrivesBeforeClaimDispatch、TestConcurrentApplicantBeforeDispatch、TestLocalProtectionFlow |
| 11–13 | 移除族前后台顺序、暂留结束、同 UID 恢复 | TestUnboundShrinkOrdering、TestPendingShrink、TestDelayedReservationRecoveredAfterRestart |
| vip-protection-recovery 1–3 | 临时故障、换轮与历史损坏 | TestProtectionHistoryOnFailover、TestFirstReserveRetriesAfterPointAndInventoryFailure、TestStopEvidenceSurvivesFailover、TestInterruptionSurvivesAdmissionOutage、TestMisrouteSurvivesFailedStop、TestProgressUpdate、TestEarlyReleaseAndStatusLoss |
| 4–5 | 切换条件和未知版本隔离 | TestCutover、TestBindingVersion |
| 6–8 | 仅释放指定成员、异主留标、部分端点核实 | TestStructuredDutySurvivesLostSlot、TestExplicitContinuationRejectsSecondMark、TestStopCannotDuplicateMovedMark、TestReleasePendingSiblings、TestOrdinaryCleanupRetainsFinalizerForForeignMarkAfterStatusLoss、TestPartialStopDuringServiceListFailure |
| 9–11 | 单主体写前记录、槽外阻塞、旧写期间释放 | TestWriteAheadMethods、TestOperationInventory、TestPreviousVIPRiskOnClaimListFailure、TestReleaseRechecksOtherSubjectsAfterWrite、TestExitDisputeOutsideSlots、TestReleaseCannotEraseUnreportedPost |
| 12–14 | 发送授权、迟到写、调用终结后恢复 | TestDispatchChecksEntireMarkTransition、TestOrdinaryDispatchRejectsNewForeignFamily、TestRetryTerminalCheckpoint、TestRetryLostDispatchCancellation、TestCheckpointTakeoverBarriers、TestCheckpointCAS、TestMutationOutcome、TestResumeCheckpoint、TestCompletedReleaseOnlyRefreshesObservation |
| 15–18 | 紧急缩减、缺失规则、整址停转与无危险时保留 | TestPartialInventoryPreservesProvenMisroute、TestDirectStopWhenIncusInventoryFails、TestServiceStopWhenAdmissionAndIncusInventoryFail、TestUnsentPlanPreservesUDP、TestPreparedAllowsPartialStop、TestClaimHintCarriesDispatchRisk、TestTakeoverBeforeServiceList、TestRetryEmergencyCheckpoint、TestRuleEvidence、TestWholeStopDoesNotInvalidateLegalSibling、TestServiceListFailureAfterClaimView |
| 19–21 | 双重超时、多轮停转和无使用者停转 | TestOwnerlessReleaseStopTimeout、TestOwnerlessStopKeepsInitiatingClaim、TestClaimStopDoesNotDependOnServiceGET、TestVerifiedStopRetriesPostRead、TestClaimStopProofRequiresOriginalOwner、TestRetryVerifiedStopCheckpoint、TestIndependentTimeoutsOnTakeover、TestIndependentEmergencyBatch |

常规 Go 测试未设置 KUBEBUILDER_ASSETS 时跳过本地控制平面用例。另用 Kubernetes 1.37.0 资产执行 `./hack/test-envtest.sh`。TestClaimAdmission 写入并重新 GET 含两类争议的完整 Status。TestServiceAdmission 由真实 API Server 执行 CEL，envtest 没有 controller-manager，策略的 observedGeneration 及 typeChecking 状态由测试提供。两套安装用 kubectl kustomize 渲染，未部署。

故障组合用 `-race -count=3` 重复。通道分别在发送授权 CAS 前、发送前、替身已写但尚未返回、回读前、终结 CAS 前和清除前暂停旧执行者。新调谐器共享持久对象，核对写入次数及同址阻塞。双超时用例由测试分别提供两个调用的终结证据，核实两种结清顺序。真实进程崩溃、Incus 迟到与回滚仍需现场核实。

`TestReleaseRechecksOtherSubjectsAfterWrite` 在旧主移标已落地、响应未返回时，让新主为同址失效端口执行一次结果不明的紧急停转，验证旧主无法确认释放。备用副本的续租冲突、延迟建 Lease 和写入丢响应使用本地 Kubernetes 客户端替身验证。

### 跨入口回归

以 `d6e442e` 为基线复现的九组故障和对应对照均用原测试重复三轮。仓库内保留了以下回归测试，可在仓库根目录独立运行。测试使用 Kubernetes 客户端和 Incus 存储替身，在读写边界同步切换执行者或注入故障。

| 测试文件 | 注入位置与预期 |
| --- | --- |
| [emergency_checkpoint_test.go](../internal/controller/emergency_checkpoint_test.go) | 清单持续失败时通过原 UID 补记。普通申请改到范围外仍保留旧址争议。并发追加后旧响应不能解除新修订。追加已落盘但响应和回读均丢失时，仅同一任期可凭确切终结证据恢复。 |
| [progress_gate_test.go](../internal/controller/progress_gate_test.go) | 写入标记、打开候选或延续确认期间，另一主体新增争议或准入不可核实，阻止成功回执和交接。延续确认对照组应为 Reserved，争议组应为 Unknown，两组历史均为 Confirmed。 |
| [publication_gate_test.go](../internal/controller/publication_gate_test.go) | 发布前后 Service 点读超时和下轮点读失败时，保留能够核实的已开监听。恢复核实后、Binding 写入前转移 Claim 授权，保留旧入口并关闭失去授权的候选。 |
| [stop_dispatch_test.go](../internal/controller/stop_dispatch_test.go) | 原使用者点读失败但清单能证明误投时仍停转。普通发送被拒后，保留刚发现的同址转发风险，在已证实危险时整址停转。 |
| [observation_scope_test.go](../internal/controller/observation_scope_test.go) | 交换出队顺序、恢复旧快照、回退标记代次、交换命名空间读取顺序。核对整址失效、TCP 误投和合法 UDP 的各自结果。旧执行者在释放与接管后恢复时，后继监听必须保持。 |

```sh
go test -race -count=3 ./internal/controller -run 'Test(StopAppend|StopRetryFollows|ConcurrentStopAppend|ContinuationDoesNotConfirm|FirstReceiptRechecks|PublishedCandidateOnDegraded|PromotionRechecks|CandidatePointRead|BindingPromotionRechecks|PublicationRechecks|AddressLoss|StaleHoldCannot|StaleMarkDoesNotHide|KnownLegalSibling|StopUsesListed|RefusedDispatchRetains)'
```

保留候选监听要求能核实实际使用者和当前授权。未完成交接且 Claim 清单不可读时仍会暂停无法核实的候选。旧主彻底失去持久化机会时，内存中的未决证据不能跨进程恢复。上述模拟不覆盖真实 Incus 或 M3 联验。

### 首次确认、补发与迟到检查点回归

在 `b1be24e` 上用临时 Go overlay 复现了 13 个失败用例。以下仓内测试合并了触发条件相同的用例，另加了紧急检查点期间撤回端口变更、补发前规则丢失和不同代次事件的对照。使用本地替身执行，未模拟真实流量。

| 测试文件 | 断言 |
| --- | --- |
| [publication_boundary_test.go](../internal/controller/publication_boundary_test.go) | 最后一次清单已观察到端口变化或删除时不首次确认。补发 Current 的发布记录或 ingress 前检查归属、规则和同址争议。旧调谐不得因版本变化关闭已晋升的监听。 |
| [stop_revalidation_test.go](../internal/controller/stop_revalidation_test.go) | 在普通发送授权或紧急检查点期间恢复原端口时不误停。撤销目标从 TCP 换到 UDP 时保留 TCP，去掉已转给其他 Service 的 UDP NodePort。 |
| [late_checkpoint_test.go](../internal/controller/late_checkpoint_test.go) | Dispatching 或紧急停转记录在清单读取后才落地，原任期仍能用匹配的未发送或终结证明恢复。 |
| [claim_history_test.go](../internal/controller/claim_history_test.go) | 缺标后不能凭剩余 UDP 证明整址连续。新请求只可核销已失效旧轮的匹配事件，不能清除当前或未知代次事件。公开失效回执与内部历史矛盾时，同轮不得恢复成功。 |

```sh
go test -race -count=3 ./internal/controller -run '^Test(WholeAddressMissingMark|RenewalClearsPrevious|InvalidatedReceiptConflicts|FirstEligibilityAtReceipt|RestoreCurrentDuringStop|MetadataChangePreserves|StaleWorkerPreserves|DoNotRestoreCurrent|LateCheckpointKeeps|AbortStaleStop|SwappedRevocation)'
```

## External NAT 仓库接入要求

- External NAT 按[创建示例](vip-reservation.md)只在新建时提供 unstarted 注解，更新禁止补发。逐轮生成新请求 ID。切换和回退均先完成[在用版本清理](claims.md#旧测试协议切换与回退)。
- 替换旧 VIPReservation 的类型、清单、监听、读取、创建和状态判据。配置负责方范围、允许的类、账号、前缀和消费者 Finalizer，使用[预检](../examples/consumer/preflight.go)。按规范化 VIP、协议、十进制端口组成的 `VIP/协议/端口` 计算 SHA-256，取前 28 字节小写十六进制，加 `ext-nat-`。同端点跨网关、命名空间和申请聚合责任。
- 按原 Service UID、类名、完整端点、Claim UID、Reserve 请求 ID、当前代次核对 Reserved，进入删除后不再新增映射。Unknown 暂停新建与重建。Invalidated 撤销依赖映射，核实后用新 ID。不得把同名后继对象当成原确认。
- 网关故障期间保留责任，核清全部网关、旧映射、状态和未决操作后，使用新 ID 请求不可撤销的 Release。重试沿用本轮 ID。匹配 Released 才先移除 Finalizer，再按 UID 及最新资源版本删除。恢复扫描包括已去掉 Finalizer 的待删对象。去掉旧删除确认注解、上一代回执特例。
- 无协作策略且无遗留责任时，另仓须在没有 Claim CRD 和权限的环境验证启动、运行、收尾、退休，分别覆盖 runtime.go、reserve.go、loop.go 到 exit.go、retire.go。协作查询失败不能降级为独立模式。

## 隔离 Incus 验收记录

**2026-12-27 单节点 IPv4 通过。** LB 镜像 `38d0f24`、K3s v1.37.4+k3s1、Incus 6.0.4 OVN，独立客户端通过静态路由访问。普通 Claim 纯保留时无使用者、监听或后端。授权 A 后第二代生效，A 删除后 B 仍被阻止，删除 Claim 后 B 自动接管。两个直接申请同时可见时双方均等待，撤掉一方后另一方获址。

Local 最后一个就绪端点退出后转发清空，恢复后重新开放。监听、NodePort 变更及滚动重启符合预期。自有规则被改动后修复，归属不明时保持阻塞。回放旧 LB 时，原 Service 已消失则停止转发并保留线索，原 UID 仍在且已转为 ClusterIP 则自动回收。

以下保留完整复验步骤。跨部署竞争、真实 BGP 精确路由撤告与多节点故障切主未由本轮覆盖。

1. 核实与生产不连通，预先验证目标选择、空闲地址、权限和回收责任。用新镜像安装。创建普通纯保留，核对无使用者、空 ports 和 backends、Claim UID 和生效代次。由另一隔离部署申请同址，确认其无法修改原对象。并发首次申请另记实际结果。
2. 授权 A，核对 VIP 到真实 NodePort 的连接、精确 /32 或 /128 路由。撤掉最后合格后端后观察路由撤告，恢复后观察重新宣告。演练端口变化和故障切主。仅在隔离目标验证外部篡改修复及身份不明时拒绝接管。
3. 删除 A，核对原地停转发、无旧后端、无旧 UID，保留对象仍排他。验证空 LB 没有异常宣告。释放后清理测试 Service 和 Claim，复核网络无测试 LB、无残留路由。遇到未决写、身份不明、错误转发或撤告异常立即停止，保留保护和现场，禁止强拆。

## M3 联验记录

**2026-12-27 IPv4 TCP 静态 DNAT 同址交接通过两轮。** 使用上述 LB 镜像、修正渲染的准入清单、External NAT `8026437` 和 OPNsense 26.7 插件 0.6.7。移除 NAT 测试控制面的网关 CA 后删除 A 的 Service。LB 清空监听及后端，保留 Claim，B 报 VIPConflict。恢复信任后，原 Claim 第二代 Released 先于 B 首次发布。两轮资源版本分别为 1302 → 1324、1677 → 1699。

B 只收到合法直连标记。第二轮 B 获址约 5.6 秒后，A 仍收到一个旧 TCP 标记。防火墙负责存量连接，本轮未改变释放条件或强制断连。以下为复验方法。

用 IPv4 TCP 及返回不同业务标识的 A、B。确认 A 的 VIP、Reserved 和公网连通后，隔离网关管理通道，保持数据面可观测。删除 A，核对 A 能退出、旧 NodePort 已撤、B 的直接申请和同名重建均被阻止。独立观察新连接、已有连接和旧映射的去向。恢复网关，核实旧规则、相关状态和未决操作清理，再逐份释放。最后一份 Released 后验证 B 接管，旧公网入口仍不能到 B。

若 B 收到任何旧公网流量、提前接管或证据不全，立即停止流量并隔离旧入口，保留 Claim 和记录。清理按网关映射与状态、显式释放及补删、Service 退出、普通预留、测试资源顺序执行。最后复核无网关、Incus、路由和 Finalizer 残留。
