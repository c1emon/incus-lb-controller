## ADDED Requirements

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
