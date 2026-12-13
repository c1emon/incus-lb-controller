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

同一 Deployment 的副本 MUST 使用同一 Lease 选主，仅获选副本执行 Service 调谐和 Incus 写操作。接管须保留已有归属及未完成清理的线索。

#### Scenario: 主副本在换址中途退出

- **WHEN** 两个副本运行，主副本在 B 已发布但旧地址 A 尚未清理时退出
- **THEN** 备用副本取得 Lease 后重读实际状态，继续维护 B 并清理自有 A，且不会重复创建 B 或删除他人对象。

### Requirement: 接管范围与输入校验

控制器 SHALL 仅接管观察范围内、类型为 LoadBalancer 且 class 为 `incus-lb-controller.io/ovn` 的 Service。annotation `incus-lb-controller.io/vips` 接受逗号分隔的 IP 字面量，忽略两端空格，每个实际 spec.ipFamilies 地址族恰好一个，且属于部署方允许的 CIDR。每个 Service 端口须为 TCP 或 UDP 并具有有效 nodePort。

#### Scenario: 输入有误

- **WHEN** 首次接管的 Service 缺地址、重复地址族、含越界地址或任一端口无效
- **THEN** 整体拒绝配置，不创建 LB，Warning Event 指出对应字段或端口。

#### Scenario: 其他控制器接管

- **WHEN** Service 使用其他 class 或未指定 class，且无本控制器 finalizer
- **THEN** 控制器跳过该 Service，不写其状态或 Incus 对象。

### Requirement: 首版来源网段限制

对已选择本 class 的 Service，控制器 SHALL 仅在 `spec.loadBalancerSourceRanges` 缺省或为空列表且 `service.beta.kubernetes.io/load-balancer-source-ranges` 缺省或为空字符串时允许普通流程。任一来源限制非空（含无法解析的注解）均须阻止新监听和新发布，报告 Warning Event，原因为 `UnsupportedLoadBalancerSourceRanges`。该检查优先于开放监听和换址保旧，删除或退出管理时仍清理自有对象。完整合法的 VIP 请求与实际地址族均已移除某族时，继续释放该族，以下保留归属的要求仅适用于尚未确认移除的族。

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
- **THEN** 声明未同步时两族均停转发并保留归属。同步后仅释放 IPv6，IPv4 仍保留且关闭；删除失败时重试且不重新开放任何入口。

### Requirement: 原地换址与旧入口保护

控制器 SHALL 按族处理有效的换址请求，先确认新入口按当前配置建成且有合格后端，再发布新地址并清理自有旧入口。在切换前持续维护并公布原地址。非法或缺失的 VIP 声明须报告错误并保留已有绑定。仅对仍属于 spec.ipFamilies 的族维护旧入口。实际已移除的族须停止转发，待合法请求确认移除后再释放，Service 退出清理仍优先。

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
- **THEN** 关闭已核实自有的 IPv6 当前、候选和退役入口，不把新 NodePort 写入该族，不因声明错误释放地址。撤回可确认由本控制器发布的 IPv6 ingress，保留仍属本 Service 的发布记录，不重新填回该族 ingress，不改第三方条目。无其他限制时按新端口维护 IPv4 当前入口。关闭成功且无其他错误时 IPRequestSatisfied=False、Reconciled=False，后者原因为 InvalidVIPRequest。

#### Scenario: 修复不同步的地址族声明

- **WHEN** 上述 Service 同步删除 IPv6 声明，或恢复 IPv6 族并给出合法的双栈声明
- **THEN** 前者完成自有 IPv6 清理和 ingress 撤回，后者按最新后端和归属重新调谐。仅修改注解而实际地址族未变时仍保护原入口。

#### Scenario: 暂留期间发生发现故障或重启

- **WHEN** 实际已移除 IPv6 但声明未同步，且节点、端点或业务子网发现失败，或控制器在撤回 ingress 后重启
- **THEN** 仍尝试关闭全部可核实的 IPv6 入口，不重新发布该族。关闭或核验失败时保留重试依据并报告相应失败，不得仅报告输入错误。已确认失去归属的地址不再保留发布记录。

### Requirement: 按族配置监听和后端

控制器 SHALL 为每个已取得归属的 VIP 配置一个 Incus LB，将各 Service port 的协议和端口映射至同族节点 InternalIP 和该端口实际 nodePort。Cluster 选入口标签匹配且 Ready 的节点；Local 还要求同 namespace、同 Service、同地址族的 EndpointSlice 中存在对应节点的就绪、未终止端点，且切片端口名称、协议匹配该 ServicePort 并有有效端口。仅含一个未命名端口的 Service 按空端口名匹配。每个节点每族仅可使用一个落在目标 OVN 业务子网的 InternalIP，零个或多个匹配均跳过该节点该族并报告原因。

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

### Requirement: 部分失败与可观察状态

控制器 SHALL 独立调谐每族。每项 ingress 的 ipMode SHALL 为 Proxy。ingress 公布已确认归属且已选为当前入口的 VIP。Condition `incus-lb-controller.io/IPRequestSatisfied` 仅在所有请求地址均已成为当前入口时为 True，端点数量不影响已满足的地址请求。无法读取 Incus 时保留上次确认状态并报告失败。确认已公布地址失去归属时移除该地址。事件须指明地址族、原因和受影响的 VIP，重试须能从已有对象恢复。

#### Scenario: IPv6 被占用

- **WHEN** IPv4 创建成功，IPv6 VIP 已属于其他对象
- **THEN** 只公布 IPv4，请求条件为 False，发出 IPv6 的 VIPConflict 事件，保留占用者；冲突解除后可补齐 IPv6，无需重建 IPv4。

#### Scenario: 换址已发布但旧入口清理失败

- **WHEN** 新 VIP 已成为当前入口，Incus 暂时无法删除仍属本 Service 的旧 VIP
- **THEN** 若所有申请地址均已发布，保留 IPRequestSatisfied=True，独立条件 `incus-lb-controller.io/Reconciled` 报告 False 和 CleanupPending，消息包含受影响的地址。恢复并完成清理后报告 True。

### Requirement: 归属校验与清理

控制器 MUST 在创建前持久化 finalizer 和绑定目标；更新与删除前核实目标项目、网络、VIP、Service UID 和族。删除 Service 或退出受管类型时清理自有对象。仅在确认全部绑定目标（含换址期间的新旧目标）已不存在或归他人后移除自有 finalizer；权限、网络或并发状态不确定时保留 finalizer 并重试。

#### Scenario: 删除重试时地址已归他人

- **WHEN** 旧 UID 的删除重试发现 IPv4 已不存在、IPv6 地址已由新 UID 接管
- **THEN** 两个地址均无需删除；旧 UID 的 finalizer 可移除，新 UID 的对象与状态保持完整。

#### Scenario: 部署方收窄管理范围

- **WHEN** 管理员计划收窄 VIP CIDR、观察 namespace 或更换项目、网络
- **THEN** 须在原配置下先清理受影响的绑定并确认 finalizer 完成，再启用新配置。若先前已误改，恢复原范围和访问权限后完成清理。

#### Scenario: 清理时查询失败

- **WHEN** IPv4 已删除，确认 IPv6 归属时 Incus API 超时
- **THEN** 保留 finalizer，恢复后重新读取 IPv6 对象，再决定是否删除。

#### Scenario: 创建超时后 Service 已退出

- **WHEN** Incus 在 Service 完成清理后才提交先前超时的创建操作
- **THEN** 新出现的 VIP 起初没有监听端口。获选副本按目标网络、部署身份、业务 namespace 和允许的 VIP 范围识别遗留对象，直接向 Kubernetes 核对 Service 身份，并在回收前重新核对 Incus 归属。其他部署以及缺少可核实部署标记的对象保留。

### Requirement: 多 namespace 观察范围

控制器 SHALL 以可选列表 services.watchNamespaces 定义观察范围，省略或空列表表示全部 namespace；非空列表仅观察列出的 namespace。非法名称、空字符串元素及旧字段 watchNamespace 必须使启动失败。各 namespace 共用部署配置的 Incus 项目、网络和 VIP 范围。

#### Scenario: 全集群观察

- **WHEN** 管理员省略列表或提供空列表，随后新建 namespace 并创建符合接管条件的 Service
- **THEN** 控制器无需重启即可调谐该 Service。

#### Scenario: 范围限制和后端隔离

- **WHEN** 两个受管 namespace 存在同名 Service，并在第三个未选中 namespace 中创建同类 Service
- **THEN** 各受管 Service 仅使用自身 namespace 的 EndpointSlice；控制器不会更新第三个 Service 或回收属于该 namespace 的 LB。

### Requirement: 共享网络 VIP 竞争与回收

控制器 SHALL 在同一目标网络内保持每个 VIP 唯一归属，删除及孤儿恢复须核实部署、namespace、名称和 Service UID。释放 VIP 后须触发观察范围内等待该地址的 Service 重新调谐。

#### Scenario: 同名 Service 使用不同 VIP

- **WHEN** 两个 namespace 中的同名 Service 已分别发布不同 VIP，随后删除其中一个
- **THEN** 只清理该 Service 的 LB，另一方的监听、后端及 ingress 继续有效。

#### Scenario: 两个 namespace 竞争同一 VIP

- **WHEN** 两个 Service 同时申请同一个 VIP
- **THEN** 至多一个 Service 占有并发布该 VIP，等待方报告 VIPConflict。删除等待方保留持有方 LB；若持有方先删除，等待方无需用户修改即可接手。

#### Scenario: 无活动 Service 时恢复孤儿

- **WHEN** 控制器重启且只剩允许范围内的旧预留
- **THEN** 核实 Service 实际身份和 Incus 归属后回收旧预留，保留其他部署、范围外、身份不完整或已归新 UID 的对象。

### Requirement: 前台与后台一致暂留已移除族

控制器 MUST 对同一 UID、仍受管理且未删除的 Service，按实际地址族和声明有效性判定暂留。在实际族已移除且声明非法期间，即使绑定、finalizer 和发布记录全部丢失，也须关闭并暂留核实为本部署、本 Service 的该族预留。不得据此恢复发布或扩大旧版归属权限。

#### Scenario: 无检查点且后台先执行

- **WHEN** 声明未同步的单栈 Service 丢失全部检查点，后台先发现带完整身份的原 IPv6 预留
- **THEN** 关闭该对象且不删除、不通知地址已释放。前台先执行或重启后执行也得到相同结果。保留族不因该族暂留而被关闭。

#### Scenario: 暂留结束

- **WHEN** 完整合法声明确认移除，或原 Service 删除、退出管理、消失或被不同 UID 替代
- **THEN** 按既有清理或孤儿回收合同重新核实原归属并释放旧对象，即使无绑定也能完成。不得改动新 UID 的对象。若合法恢复双栈，则按最新请求和实际归属正常调谐。

### Requirement: 清单不可用时关闭已知入口

控制器 MUST 在来源限制、无效端口或实际地址族移除要求停转发时，独立核实绑定、发布记录、共享 ingress、请求及已发现的范围内地址。声明整体非法时，仍须有界提取可独立解析、在允许范围内的地址，仅作为受影响族的关闭线索。地址线索本身不授予写权限。清单或单址核验失败时仍须尝试关闭其余可核实的目标，保留未决清理证据并报告失败、重试。

#### Scenario: 已开放的候选地址丢失绑定记录

- **WHEN** A 换至 B，B 已开放但状态写入冲突，绑定恢复为仅含 A，当前仍请求 B 且新增来源限制，清单查询超时但单址核验可用
- **THEN** 本轮清空自有 A 和 B 的监听与后端，不发布 B，不释放地址或 finalizer。Reconciled 为 False，重试直至清单恢复并确认关闭。

#### Scenario: 候选地址仅在非法声明中可见

- **WHEN** A 换至 B 后绑定回退到 A，B 尚未发布，来源受限且清单超时，请求为 B 与一个非法值，单址查询可用
- **THEN** 无论非法值在前或在后，本轮均核实并关闭自有 A、B。不能凭部分请求创建、发布、删除或认领对象。

#### Scenario: 未同步声明是移除族候选的唯一线索

- **WHEN** 无全局限制，实际移除 IPv6 后非法注解仍含 IPv6 候选地址，绑定和状态均已遗漏该地址，清单失败
- **THEN** 仍核实并关闭自有 IPv6 候选，不释放它，不关闭已提交的 IPv4 入口。

#### Scenario: 部分地址线索超限

- **WHEN** 非法声明含大量重复、越界或不同的有效地址且无法取得完整清单
- **THEN** 对额外线索的单址查询设定上限，去重并排除越界地址。照常处理绑定和已发布等独立线索，报告未完成且重试；清单恢复后核实全部相关自有预留。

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

- **WHEN** Service 退出，清单或单址响应中规则字段缺失或类型错误，但整体 JSON、响应信封、地址和归属证据完整，且已满足既有清理条件
- **THEN** 清单仍须完整列出归属线索，允许按原合同删除自有对象，确认释放后再移除 finalizer。归属未知时不得删除。未确认释放时即使已关闭也须保留 finalizer 并报告失败。

### Requirement: 换址发布记录的兼容性

控制器 MUST 兼容既有绑定和 IPRequestSatisfied 条件中按族记录的发布结果。不能从共享 ingress 或无法识别的消息单独推断候选已提交，也不能以发布记录替代 Incus 归属校验。

#### Scenario: 提交后重启

- **WHEN** B 的发布记录与 ingress 同次提交，绑定尚未轮转时控制器重启，另一写入者已清空 ingress
- **THEN** 仍能恢复 B 的提交结果，核实归属后维护 B 并继续清理 A，不回退到旧入口。

#### Scenario: 缺少有效发布记录

- **WHEN** 旧版本没有按族发布记录，或消息损坏且共享 ingress 恰好包含候选地址
- **THEN** 不凭该条目退役旧入口，重新核实归属并按正常切换条件确认发布。
