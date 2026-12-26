# 安装与授权

使用支持 CRD IP CEL 和稳定版 ValidatingAdmissionPolicy 的 Kubernetes，验收基线为 1.37。先安装 config/claims 共用资源，再应用 config/default 或 config/cluster-wide。两者均包含同一份 CRD、主资源准入策略、Deny Binding、LB ClusterRole 和默认部署绑定。多部署时统一维护策略中的 LB 用户名列表和 ClusterRoleBinding 的 subjects。每个部署使用不同 Namespace、互不重叠的业务 Namespace 和 VIP CIDR。不要让另一个部署的默认清单覆盖共享策略。

管理员以具备相应 RBAC 的用户身份申请普通预留。先将 [示例](../config/examples/admin.yaml) 调整到目标范围，再执行 `kubectl create -f config/examples/admin.yaml`，用 `kubectl get vipreservationclaim git-server-v4 -o yaml` 对照 UID、generation、status.observedGeneration、result 和三个地址字段。省略 serviceRef 可封存。普通业务账号无须 Claim 权限。完整字段与状态见[协议](vip-reservation.md)。

## 单独接入消费者

1. 默认策略没有受信消费者。按实际账号调整 [策略补丁](../config/examples/consumer-patch.yaml) 和 [单独授权](../config/examples/consumer-rbac.yaml)，删除不需要的示例账号。前缀不得交叉。示例的 ext-nat- 账号须绑定原 UID 和完整端点，ext-example- 可提前预留。二者均须声明 incus-lb.clemon.icu/ovn。
2. 在部署源的 Kustomize patches 中按 kind ValidatingAdmissionPolicy 和名称 claims.incus-lb.clemon.icu 应用补丁，保持共享策略一致。核实变量顺序、策略编译、Binding 生效和越权 dry-run 确实被拒，再授予消费者权限。授权允许集群级读取，禁止批量删除和状态写入。
3. 消费者在创建前从已知部署配置筛选类名相等、CIDR 包含规范化 VIP、业务 Namespace 在范围内的负责方。仅当恰好匹配一个时创建。无匹配或多匹配都报配置错误，不自动降级。身份、前缀、类名或字段错误先检查 API 拒绝信息。更换 Reserve ID 必须有同代次原请求的 Invalidated 回执，显式释放必须换 ID，之后不可撤销。收到本轮 Released 后才能移除保护标记。

参考 [Go 接入示例](../config/examples/preflight.go)。删除使用默认或 Background 策略，避免引入其他级联删除标记。
