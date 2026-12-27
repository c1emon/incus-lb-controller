# incus-service-load-balancing Specification

## Purpose

让 Kubernetes 用户通过 Service 声明指定地址的单栈或双栈入口，使 Incus 网络中的监听、后端和 Kubernetes 公布的地址能随工作负载变化和控制器重启持续收敛。

## Requirements

### Requirement: 部署配置与启动校验

控制器 SHALL 在启动时从指定的 ConfigMap 挂载文件加载目标、范围和节点选择器，从 Secret 挂载文件加载 TLS 材料。配置或凭据文件无效时须在开始调谐前退出，并给出可诊断且不含凭据内容的错误。

#### Scenario: 配置无效

- **WHEN** 任一必要字段缺失、VIP CIDR 无效或客户端证书与密钥不匹配
- **THEN** 进程以失败状态退出，且未发起 Incus 写操作。

### Requirement: 多副本接管

同一 Deployment 的副本 MUST 使用同一 Lease 选主，仅获选副本执行 Service、Claim 调谐和 Incus 写操作。接管须恢复已有归属、保护和未完成清理的线索。恢复前禁止在证据不足的地址新建分配、开放候选转发或回收。

#### Scenario: 主副本在换址中途退出

- **WHEN** 两个副本运行，主副本在 B 已发布但旧地址 A 尚未清理时退出
- **THEN** 备用副本取得 Lease 后重读实际状态，继续维护 B 并清理自有 A，且不会重复创建 B 或删除他人对象。

#### Scenario: 切主后只有空 LB
- **WHEN** Service 已删除，旧 Claim 仍约束该地址，新主先收到竞争者的申请
- **THEN** 须先核实保护，无人使用也不能将受保护的 LB 当作孤儿删除或分配给竞争者。

#### Scenario: 切主时缺少 Claim 访问权限
- **WHEN** 新主可以读取 Service 和 Incus，但 Claim 列表被拒，原 Service 正在退出
- **THEN** 对核实自有且规则完整的入口仍须关闭旧转发。不得新分配、发布、移除保护或完成未核实的解绑。权限恢复后先核清存量再恢复正常调谐。

### Requirement: 接管范围与输入校验

控制器 SHALL 仅接管观察范围内、类型为 LoadBalancer 且 class 为 `incus-lb.clemon.icu/ovn` 的 Service。同域下每个实际 `spec.ipFamilies` 地址族恰好声明一个来源，IPv4 用 `vip4` 或 `vip4-claim`，IPv6 用 `vip6` 或 `vip6-claim`。直接值为单个 IP，引用值为 Claim 名称。须核对地址族、允许的 CIDR、管理归属和使用资格。每个 Service 端口须为 TCP 或 UDP 并具有有效 nodePort。

#### Scenario: 输入有误

- **WHEN** 首次接管的 Service 缺地址、重复地址族、含越界地址或任一端口无效
- **THEN** 地址错误只阻止受影响族，另一合法族继续调谐。端口无效阻止所有族转发。Warning Event 指出对应字段或端口。

#### Scenario: 其他控制器接管

- **WHEN** Service 使用其他 class 或未指定 class，且无本控制器 finalizer
- **THEN** 控制器跳过该 Service，不写其状态或 Incus 对象。

#### Scenario: 直接地址与引用混用
- **WHEN** Service 通过 `incus-lb.clemon.icu/vip4-claim` 引用尚不存在的 Claim，同时直接指定合法 IPv6
- **THEN** 仅 IPv4 等待，引用出现后验证授权再自动处理。相同地址族同时声明两个来源即使地址相同也拒绝。旧域的 `vips` 不提供地址。

#### Scenario: 地址来源与保留限制
- **WHEN** 提前预留指定本 Service 或已分配保护指向本 Service
- **THEN** 仅匹配身份且未进入删除或释放流程的提前预留可被引用。直接声明和引用均不能绕过任何生效保护。授权本身不触发分配。

### Requirement: 首版来源网段限制

对已选择本 class 的 Service，控制器 SHALL 仅在 `spec.loadBalancerSourceRanges` 缺省或为空列表且 `service.beta.kubernetes.io/load-balancer-source-ranges` 缺省或为空字符串时允许普通流程。任一来源限制非空（含无法解析的注解）均须阻止新监听和新发布，报告 Warning Event，原因为 `UnsupportedLoadBalancerSourceRanges`。该检查优先于开放监听和换址保旧，删除或退出管理时仍清理自有转发。解除 Service 归属时独立保护仍须保留。完整合法的 VIP 请求与实际地址族均已移除某族时，继续释放该族，以下保留归属的要求仅适用于尚未确认移除的族。

#### Scenario: 首次声明来源限制

- **WHEN** 首次接管的 Service 指定任意非空来源网段列表
- **THEN** 报告不支持的字段，不创建 LB 或发布 VIP。

#### Scenario: 已运行或正在换址的 Service 新增限制

- **WHEN** 已有入口的 Service 把来源网段从空改为非空
- **THEN** 核实归属后清空该 UID 在各族的所有自有入口（包括旧地址和候选地址）的监听与后端，暂停开放新监听，保留已分配地址的归属。若某个入口停转发失败，报告失败并重试，直至确认全部停止。

#### Scenario: 移除来源限制

- **WHEN** 用户清空或移除两种来源限制
- **THEN** 按最新的 Service、Node 和 EndpointSlice 恢复正常调谐，重新计算可用监听与后端。

#### Scenario: 旧版注解单独生效

- **WHEN** 仅旧版注解含来源限制，或同时配置两种限制后只清除了其中一种
- **THEN** 首次申请不得创建 LB，已有入口须关闭自有转发且保留归属，Warning 指明仍生效的字段。其他 Service 不受影响。

#### Scenario: 限制期间缩减地址族

- **WHEN** 受限的双栈 Service 改为仅 IPv4，注解仍含 IPv6，随后注解同步为合法的 IPv4 请求
- **THEN** 声明未同步时两族均停转发并保留归属。同步后仅解除 Service 的 IPv6 绑定，IPv4 仍保留且关闭；删除失败时重试且不重新开放任何入口。

### Requirement: 原地换址与旧入口保护

控制器 SHALL 按族处理有效的换址请求，先确认新入口按当前配置建成且有合格后端，再发布新地址并清理自有旧入口。仍受保护的地址保留原 LB。在切换前持续维护并公布原地址。非法或缺失的 VIP 声明须报告错误并保留已有绑定。仅对仍属于 spec.ipFamilies 的族维护旧入口。实际已移除的族须停止转发，待合法请求确认移除后再解除 Service 归属，Service 退出清理仍优先。

#### Scenario: 请求更换地址

- **WHEN** 用户把已绑定的 IPv4 地址改为另一个地址
- **THEN** 新地址被占用或配置失败时，旧地址继续调谐并保持在 ingress 中，请求条件为 False。冲突解除后先配置新入口，成功发布其地址后再清理旧入口，另一族不受影响。

#### Scenario: 连续换址且旧入口清理超时

- **WHEN** A→B 已发布、删除 A 超时，此时收到 B→C 并发生重启
- **THEN** 保持 B 为当前入口并继续按最新端点维护 B，持久保留 A 的清理记录；确认 A 已清理或归他人后，再处理最新的同族请求。其他族独立收敛。

#### Scenario: 合法移除次要地址族

- **WHEN** 双栈 Service 改为单栈，实际 ipFamilies 与显式 VIP 同步移除次要族
- **THEN** 清理该族全部自有绑定（含换址目标），重试未完成的清理，移除该族 ingress，主族继续调谐。只修改 annotation 造成的族不匹配仍走无效请求保旧路径。

#### Scenario: 缩减为单栈后仍声明两族 VIP

- **WHEN** 实际 ipFamilies 已移除 IPv6，注解仍含两族 VIP，且 NodePort 发生变化
- **THEN** 关闭已核实自有的 IPv6 当前、候选和退役入口，不把新 NodePort 写入该族，不因声明错误释放地址。撤回可确认由本控制器发布的 IPv6 ingress，保留仍属本 Service 的发布记录，不重新填回该族 ingress，不改第三方条目。暂留的旧族记录不能用于首次确认 `requireAllocated: true`，已确认的保护仍独立存续。无其他限制时按新端口维护 IPv4 当前入口。关闭成功且无其他错误时 IPRequestSatisfied=False、Reconciled=False，后者原因为 InvalidVIPRequest。

#### Scenario: 修复不同步的地址族声明

- **WHEN** 上述 Service 同步删除 IPv6 声明，或恢复 IPv6 族并给出合法的双栈声明
- **THEN** 前者完成自有 IPv6 清理和 ingress 撤回，后者按最新后端和归属重新调谐。仅修改注解而实际地址族未变时仍保护原入口。

#### Scenario: 暂留期间发生发现故障或重启

- **WHEN** 实际已移除 IPv6 但声明未同步，且节点、端点或业务子网发现失败，或控制器在撤回 ingress 后重启
- **THEN** 仍尝试关闭全部可核实的 IPv6 入口，不重新发布该族。关闭或核验失败时保留重试依据并报告相应失败，不得仅报告输入错误。已确认失去归属的地址不再保留发布记录。

#### Scenario: 引用失效或转交
- **WHEN** 原 Service 通过 Claim 换址，引用被删除、请求释放或授权改给其他 Service
- **THEN** 维持最后正式发布的合法入口。核实并清空不再授权的未发布候选转发，保留仍有效的地址保护。发布结果不明时暂停交接。同名新对象须按新身份重新核实。

#### Scenario: 授权变更与候选发布交错
- **WHEN** 最后一次授权校验后发生转交或 Release，Service 的发布请求仍可能提交，随后控制器切主
- **THEN** 重新核实来源及同址保护。仅有新发布记录不足以认定合法存量。先后无法核实时暂停争议候选的转发和交接，不退役原地址、不确认新的分配。已核实的合法存量不受影响。

### Requirement: 按族配置监听和后端

控制器 SHALL 为每个已取得 Service 归属的 VIP 维护一个 Incus LB，将各 Service port 的协议和端口映射至同族节点 InternalIP 和该端口实际 nodePort。Cluster 选入口标签匹配且 Ready 的节点；Local 还要求同 namespace、同 Service、同地址族的 EndpointSlice 中存在对应节点的就绪、未终止端点，且切片端口名称、协议匹配该 ServicePort 并有有效端口。仅含一个未命名端口的 Service 按空端口名匹配。每个节点每族仅可使用一个落在目标 OVN 业务子网的 InternalIP，零个或多个匹配均跳过该节点该族并报告原因。

#### Scenario: 双栈创建

- **WHEN** RequireDualStack Service 声明两族 VIP，两台合格节点均有两族 InternalIP，策略为 Cluster
- **THEN** 创建两个 LB，各自每个监听只指向同族的两个节点，status.loadBalancer.ingress 按 spec.ipFamilies 顺序列出两族地址。

#### Scenario: Local 只有部分监听具备后端

- **WHEN** 节点 A 的本族切片仅包含 http，节点 B 仅包含 metrics，之后 B 的最后一个合格端点消失
- **THEN** http 只转发到 A 的 http NodePort，metrics 先只转发到 B 的 metrics NodePort、随后停止；该族仍保留 http 监听。仅当该族全部监听失去后端时清空整族规则。

#### Scenario: 多网卡节点选址

- **WHEN** 节点同族上报业务和存储地址
- **THEN** 仅使用属于目标网络业务子网的唯一地址。出现歧义时保留其他节点和另一族的合格后端。

#### Scenario: Local 单族端点清空及恢复

- **WHEN** IPv6 最后一个合格本地端点消失，IPv4 端点保持就绪
- **THEN** 保留 IPv6 LB 归属及两族 ingress，清除该族转发规则，发出 IPv6 的 NoEligibleBackends 事件。现场须观察到 IPv6 VIP 的 /128 自动撤告，IPv4 继续转发；端点恢复后原 /128 自动恢复宣告且原 VIP 再次可达。对 IPv4 路由使用 /32。

#### Scenario: 从空 LB 启用转发
- **WHEN** 合法的 Service 首次取得本部署已保留的地址，或随后新增、修改监听
- **THEN** 再次核实当前身份和全部生效约束，原地更新同址 LB，未获授权时不能开通候选或正式监听。失效转发仍须关闭。

#### Scenario: 合法端口变更与发现失败同时发生
- **WHEN** A 的其余端口仍然有效，A 删去 TCP 443、更换协议或更换 NodePort，节点、端点或子网发现失败，B 可能复用原 NodePort
- **THEN** 控制器 MUST 独立撤销已核实失效的监听和后端，覆盖当前和候选入口。完整规则不能安全局部裁剪时关停该 LB 转发，保留合法归属和保护。缺失归属或规则证据时不得盲写或声明清理成功。

### Requirement: 部分失败与可观察状态

控制器 SHALL 独立调谐每族。每项 ingress 的 ipMode SHALL 为 Proxy。ingress 公布已确认归属且已选为当前入口的 VIP。Condition `incus-lb.clemon.icu/IPRequestSatisfied` 仅在每个实际地址族来源有效、目标已解析并成为当前入口，且无多余族声明时为 True，端点数量不影响已满足的地址请求。无法读取 Incus 时保留上次已确认的发布记录并报告失败，不能忽略已知输入错误。确认已公布地址失去归属时移除该地址。事件须指明地址族、原因和受影响的 VIP，重试须能从已有对象恢复。

#### Scenario: IPv6 被占用

- **WHEN** IPv4 创建成功，IPv6 VIP 已属于其他对象
- **THEN** 只公布 IPv4，请求条件为 False，发出 IPv6 的 VIPConflict 事件，保留占用者；冲突解除后可补齐 IPv6，无需重建 IPv4。

#### Scenario: 换址已发布但旧入口清理失败

- **WHEN** 新 VIP 已成为当前入口，Incus 暂时无法删除仍属本 Service 的旧 VIP
- **THEN** 若所有申请地址均已发布，保留 IPRequestSatisfied=True，独立条件 `incus-lb.clemon.icu/Reconciled` 报告 False 和 CleanupPending，消息包含受影响的地址。恢复并完成清理后报告 True。

#### Scenario: 引用失效但仍有合法分配
- **WHEN** 某族的 Claim 已删除且原地址仍归该 Service
- **THEN** 保留该族最后正式发布的合法绑定和 ingress，报告引用失效且 IPRequestSatisfied 为 False。不得将引用自动改为直接声明。

#### Scenario: 双栈仅一族能解析
- **WHEN** IPv4 的引用不存在，IPv6 已正式发布，随后控制器重启
- **THEN** 保持 IPv6 正常，正常写入与恢复均报告 IPRequestSatisfied=False。待两族请求都满足后才可为 True。

### Requirement: 归属校验与清理

控制器 MUST 在为 Service 建立分配前持久化 `incus-lb.clemon.icu/cleanup` 和 `incus-lb.clemon.icu/binding`。更新与删除前核实项目、网络、VIP、族、部署及使用者和保留责任。Service 退出后，全部绑定目标须已不存在、已确认归他人，或已核实清空旧转发并解除原 UID、保留独立保护，方可移除 Service Finalizer。仍有已知可能改变归属或恢复旧转发的在途写入时，不得确认安全解绑。权限、网络或并发状态不确定时保留责任并重试。

#### Scenario: 删除重试时地址已归他人

- **WHEN** 旧 UID 的删除重试发现 IPv4 已不存在、IPv6 地址已由新 UID 接管
- **THEN** 两个地址均无需删除；旧 UID 的 finalizer 可移除，新 UID 的对象与状态保持完整。

#### Scenario: 部署方收窄管理范围

- **WHEN** 管理员计划收窄 VIP CIDR、观察 namespace 或更换项目、网络
- **THEN** 须在原配置下先清理受影响的绑定与保留责任并确认 finalizer 完成，再启用新配置。若先前已误改，恢复原范围和访问权限后完成清理。

#### Scenario: 清理时查询失败

- **WHEN** IPv4 已删除，确认 IPv6 归属时 Incus API 超时
- **THEN** 保留 finalizer，恢复后重新读取 IPv6 对象，再决定是否删除。

#### Scenario: 创建超时后 Service 已退出

- **WHEN** Incus 在 Service 完成清理后才提交先前超时的创建操作
- **THEN** 新出现的 VIP 起初没有监听端口。获选副本按目标网络、部署身份、业务 namespace 和允许的 VIP 范围识别遗留对象，直接向 Kubernetes 核对 Service 身份，并在回收前重新核对 Incus 归属和所有 Claim。其他部署以及缺少可核实部署标记的对象保留。

#### Scenario: 保留期间退出
- **WHEN** 外部网关离线，受保护 Service 被删除
- **THEN** 在同一 LB 清空监听和后端、移除使用者并保留保护。核实后完成 Service 退出，不等待网关或消费者。最后一份 Claim 释放时若仍有合法使用者，不撤销其入口。

#### Scenario: 旧写入迟到或回滚
- **WHEN** 更新超时，已知旧操作仍可能在读到空规则后恢复转发，或删除结果尚未确定
- **THEN** 仅暂停受影响地址的解绑确认和接管，保留清理责任与必要的 Finalizer。不能凭单次回读、重复写入或超时推定完成。核实旧操作结束及实际状态后再继续。

### Requirement: 多 namespace 观察范围

控制器 SHALL 以可选列表 services.watchNamespaces 定义观察范围，省略或空列表表示全部 namespace；非空列表仅观察列出的 namespace。非法名称、空字符串元素及旧字段 watchNamespace 必须使启动失败。各 namespace 共用部署配置的 Incus 项目、网络和 VIP 范围。

#### Scenario: 全集群观察

- **WHEN** 管理员省略列表或提供空列表，随后新建 namespace 并创建符合接管条件的 Service
- **THEN** 控制器无需重启即可调谐该 Service。

#### Scenario: 范围限制和后端隔离

- **WHEN** 两个受管 namespace 存在同名 Service，并在第三个未选中 namespace 中创建同类 Service
- **THEN** 各受管 Service 仅使用自身 namespace 的 EndpointSlice；控制器不会更新第三个 Service 或回收属于该 namespace 的 LB。

### Requirement: 共享网络 VIP 竞争与回收

控制器 SHALL 在本部署内保持同址最多一个 Service 使用。先核实现有归属和生效保护，再判断所有已观察到的合格新申请。互斥的新申请全部等待，不按队列顺序仲裁。清理、孤儿恢复和冲突解除后须重新核实申请，唤醒受影响的 Service 和 Claim。没有使用者时仍须保留受保护的空 LB。

#### Scenario: 同名 Service 使用不同 VIP

- **WHEN** 两个 namespace 中的同名 Service 已分别发布不同 VIP，随后删除其中一个
- **THEN** 只清理该 Service 的 LB，另一方的监听、后端及 ingress 继续有效。

#### Scenario: 两个 namespace 竞争同一 VIP

- **WHEN** 两个均有资格的 Service 同时申请无存量归属的同一个 VIP，控制器已观察到双方
- **THEN** 双方均报告 VIPConflict，不发布该地址。任一方撤回后，剩余一方满足条件时自动取得。

#### Scenario: 无活动 Service 时恢复孤儿

- **WHEN** 控制器重启且只剩允许范围内的旧预留
- **THEN** 核实部署、原使用者和全部保留责任，仅在有可靠清理主体可持久化操作时回收已确认无合法使用者、无保护和无未决写入的自有对象。其他部署、范围外、身份不明或已归新 UID 的对象不得改动。

#### Scenario: 已有使用者或授权
- **WHEN** A 已持有地址或生效保护只允许 A，同时 B 直接声明该地址
- **THEN** A 的合法使用不受影响，B 等待。无效引用、无资格的竞争者与尚未确认的已有分配保护申请不得阻塞合格申请。最后一份显式保护须先确认释放，才能按最新竞争结果接管。

#### Scenario: 原责任主体已经不存在
- **WHEN** 发现自有孤儿 LB，原 Service 已经消失，没有可以合法承载该清理操作的责任主体
- **THEN** 对已核实失效的转发进行紧急安全停转，保留归属和保护线索，报告阻塞并等待核实。不得借用同名新 UID、无关 Claim 或等待者的记录解绑、删除或宣布可接管。

### Requirement: 前台与后台一致暂留已移除族

控制器 MUST 对同一 UID、仍受管理且未删除的 Service，按实际地址族和声明有效性判定暂留。在实际族已移除且声明非法期间，即使绑定、finalizer 和发布记录全部丢失，也须关闭并暂留核实为本部署、本 Service 的该族预留。不得据此恢复发布或扩大旧版归属权限。

#### Scenario: 无检查点且后台先执行

- **WHEN** 声明未同步的单栈 Service 丢失全部检查点，后台先发现带完整身份的原 IPv6 预留
- **THEN** 关闭该对象且不删除、不通知地址已释放。前台先执行或重启后执行也得到相同结果。保留族不因该族暂留而被关闭。

#### Scenario: 暂留结束

- **WHEN** 完整合法声明确认移除，或原 Service 删除、退出管理、消失或被不同 UID 替代
- **THEN** 按既有清理或孤儿回收合同重新核实原归属并解除旧 Service 绑定，保留仍受保护的地址，缺少绑定时先核实并恢复可靠的写前记录主体，无法恢复时只允许紧急安全停转并报告阻塞。不得改动新 UID 的对象。若合法恢复双栈，则按最新请求和实际归属正常调谐。

#### Scenario: 原主体可恢复
- **WHEN** 同 UID Service 和完整 Incus 身份可核实，原绑定丢失，具备恢复绑定和清理保障的条件
- **THEN** 在排除冲突和未决争议后恢复清理依据并继续合法清理，不得把绑定缺失直接解释为可以删除或永久阻塞。

### Requirement: 清单不可用时关闭已知入口

控制器 MUST 在来源限制、无效端口、旧映射失效或实际地址族移除要求停转发时，独立核实绑定、发布记录、共享 ingress、直接指定或可安全解析的引用目标及已发现的范围内地址。即使同族来源冲突，仍对可独立解析的范围内地址去重并核实，线索本身不授予写权限。清单或单址核验失败时仍须尝试关闭其余可核实的目标，保留未决清理证据并报告失败、重试。

#### Scenario: 已开放的候选地址丢失绑定记录

- **WHEN** A 换至 B，B 已开放但状态写入冲突，绑定恢复为仅含 A，当前仍请求 B 且新增来源限制，清单查询超时但单址核验可用
- **THEN** 本轮清空自有 A 和 B 的监听与后端，不发布 B，不释放地址或 finalizer。Reconciled 为 False，重试直至清单恢复并确认关闭。

#### Scenario: 候选地址仅在非法声明中可见

- **WHEN** A 换至 B 后绑定回退到 A，B 尚未发布，来源受限且清单超时，同族同时声明直接地址 B 和失效的引用，单址查询可用
- **THEN** 报告来源冲突，逐址核实并关闭自有 A、B。不能凭冲突声明创建、发布、删除或认领对象。

#### Scenario: 未同步声明是移除族候选的唯一线索

- **WHEN** 无全局限制，实际移除 IPv6 后非法注解仍含 IPv6 候选地址，绑定和状态均已遗漏该地址，清单失败
- **THEN** 仍核实并关闭自有 IPv6 候选，不释放它，不关闭已提交的 IPv4 入口。

#### Scenario: 部分地址线索超限
- **WHEN** 某族直接值超出单地址限制（包含逗号分隔的多个地址）或地址越界，清单也不可读
- **THEN** 不将非法值拆成多个查询目标。仍核实绑定、合法引用和发布记录中的独立线索，报告未完成并重试。

#### Scenario: 地址线索混有他人入口

- **WHEN** 请求或共享 ingress 提供了他人地址，另一自有地址可核实，另有地址归属不明
- **THEN** 仅关闭可核实自有的目标，保留他人入口及其状态，归属未明的地址不得写入或视为已释放。

### Requirement: 关闭监听的完成依据

控制器 SHALL 仅在确认自有 LB 的监听和后端均为空、清空写入得到有效确认、或已可靠确认对象不存在或归他人时，判定相应关闭工作完成。ports 与 backends 均须显式存在才可比较规则。各字段的 null 或空数组表示该字段为空。缺失或类型异常时不得视为空或据此覆盖规则。规则证据与归属证据分别判断。

#### Scenario: 单对象响应缺少规则字段

- **WHEN** 活跃 LB 的查询仅返回正确地址和归属但缺少 ports 或 backends，且无法确认已清空
- **THEN** 调谐报告失败并重试，保留归属和恢复依据，不能报告关闭成功。读取恢复后清空实际规则。

#### Scenario: 已明确关闭

- **WHEN** 有效响应明确表明自有对象的监听和后端均为空
- **THEN** 关闭重试成功且不重复写入。

#### Scenario: 空预留的不同表示

- **WHEN** 首次创建或关闭后读取自有对象，ports 与 backends 各自为 null 或空数组
- **THEN** 可继续配置首次预留，重复关闭不写入。若任一字段为非空有效数组，则不能判定为已关闭。

#### Scenario: 规则残缺时退出清理

- **WHEN** Service 退出，清单或单址响应中规则字段缺失或类型错误，但整体 JSON、响应信封、地址和归属证据完整，且已确认没有其他使用或保护并满足既有清理条件
- **THEN** 清单仍须完整列出归属线索，允许按原合同删除自有对象，确认释放后再移除 finalizer。归属未知时不得删除。未确认释放时即使已关闭也须保留 finalizer 并报告失败。

#### Scenario: 保留期间规则不完整
- **WHEN** 原 Service 正在退出，但须保留的同址 LB 无法核实是否仍有旧转发
- **THEN** 禁止用删除重建绕过核实。保留清理责任和 Service Finalizer，直到原转发可确认已停止且保护独立存续。

### Requirement: 换址发布记录的兼容性

控制器 MUST 在新域名下保留按族记录绑定和 IPRequestSatisfied 发布结果的语义。不能从共享 ingress 或无法识别的消息单独推断候选已提交，也不能以发布记录替代 Incus 归属校验。发布记录与当前授权存在争议时先核实，不能据此自动取得存量资格。旧域名下的类、绑定、发布条件与归属标记不作为管理凭据。

#### Scenario: 提交后重启

- **WHEN** B 的发布记录与 ingress 同次提交，绑定尚未轮转时控制器重启，另一写入者已清空 ingress
- **THEN** 仍能恢复 B 的提交结果，核实归属与使用资格后维护 B 并继续清理 A，不回退到旧入口。

#### Scenario: 缺少有效发布记录

- **WHEN** 没有可用的新域名发布记录，或消息损坏且共享 ingress 恰好包含候选地址
- **THEN** 不凭该条目退役旧入口，重新核实归属并按正常切换条件确认发布。

### Requirement: Service 清理责任字段保护

两套安装 MUST 使用生效的 ValidatingAdmissionPolicy 与拒绝绑定，限制只有受信 LB 身份可设置、改变或移除 `incus-lb.clemon.icu/binding` 注解和 `incus-lb.clemon.icu/cleanup` Finalizer。保护覆盖创建、更新、补丁和整体替换，包括已退出管理或进入删除流程的 Service。

#### Scenario: 业务方覆盖进度
- **WHEN** 未授权写入方预置受保护字段、把 Dispatching 改回 Prepared、删掉 Binding 或移除清理 Finalizer，即使同时更改业务标签或类名
- **THEN** 拒绝请求，不得使切主后的控制器丢失已持久化的未决写入。

#### Scenario: 正常业务操作和退出
- **WHEN** 业务方保留受保护字段，正常修改端口、选择器、VIP 申请、Claim 引用或自己的元数据，或正常删除 Service
- **THEN** 字段保护策略不拦截这些操作，删除后保留清理保障。只有受信 LB 核实所有责任已结束才能移除保障。

#### Scenario: 准入保护失效
- **WHEN** 启动或接管发现策略、拒绝绑定或身份范围缺失，或无法核实其生效
- **THEN** 阻止依赖该保护的常规写入、交接和清理确认，告警并保留紧急安全停转能力。恢复后先核实缺口期间的责任。

### Requirement: 准入缺口恢复

控制器 MUST 在确认 Service 准入失效后以现有选主 Lease 持久化待核实标记。临时读取错误仅暂停重试。

#### Scenario: 策略恢复后切主
- **WHEN** 已观察到准入失效，策略恢复且缺口期间 Binding 可能被改写
- **THEN** 新主须等人工核实并按事件和版本解除后才能重新收集责任并恢复常规操作，期间保留必要停转。

#### Scenario: 待核实期间再次失效
- **WHEN** 准入已恢复但上一次缺口仍在核实，此时再次确认准入失效
- **THEN** 使用新事件使旧解除条件失效。在最新事件解除前阻止协议切换和常规写入，仍须根据可核实的中断证据撤回失效的成功回执。
