# 声明 Service 入口

在控制器观察的 namespace 创建 Service。先预留 VIP，并确认每个地址均在部署配置的 `services.allowedVIPCIDRs` 中。以下示例使用文档地址。可省略 `nodePort`，由 Kubernetes 分配；控制器读取实际分配值。

## IPv4 Cluster

```yaml
apiVersion: v1
kind: Service
metadata:
  name: web-v4
  annotations:
    incus-lb.clemon.icu/vip4: "192.0.2.40"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb.clemon.icu/ovn
  ipFamilyPolicy: SingleStack
  ipFamilies: [IPv4]
  externalTrafficPolicy: Cluster
  selector: {app: web}
  ports:
    - {name: http, protocol: TCP, port: 80, targetPort: 8080}
```

## 双栈 Local

```yaml
apiVersion: v1
kind: Service
metadata:
  name: web-dual
  annotations:
    incus-lb.clemon.icu/vip4: "192.0.2.41"
    incus-lb.clemon.icu/vip6: "2001:db8::41"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb.clemon.icu/ovn
  ipFamilyPolicy: RequireDualStack
  ipFamilies: [IPv4, IPv6]
  externalTrafficPolicy: Local
  selector: {app: web}
  ports:
    - {name: http, protocol: TCP, port: 80, targetPort: 8080}
```

每个实际地址族须声明一个 VIP。IPv6 优先时可将 `ipFamilies` 设为 `[IPv6, IPv4]`。地址按族匹配，端口支持 TCP 和 UDP。Cluster 使用标签匹配且 Ready 的节点。Local 还要求节点具有同族、同 Service、同端口名和协议的就绪端点。转发到节点在该族 OVN 业务子网内唯一的 InternalIP 及对应 NodePort。

## 混用引用和直接地址

上面的双栈示例也可以由管理员提前保留 IPv4。若业务部署在 `lb-test`，管理员先创建以下集群级对象，核对当前代次的 `Reserved` 回执。业务用户无需 Claim 写权限。

```yaml
apiVersion: incus-lb.clemon.icu/v1alpha1
kind: VIPReservationClaim
metadata: {name: web-dual-v4}
spec:
  vip: 192.0.2.41
  serviceRef: {namespace: lb-test, name: web-dual}
```

创建 Service 时指定 `metadata.namespace: lb-test`，将其整个注解块换成以下内容。

```yaml
annotations:
  incus-lb.clemon.icu/vip4-claim: web-dual-v4
  incus-lb.clemon.icu/vip6: "2001:db8::41"
```

IPv4 从 `vip4` 和 `vip4-claim` 二选一，IPv6 从 `vip6` 和 `vip6-claim` 二选一。同族两者并存即报错。直接值只能是一个地址，逗号列表无效。引用必须按名称指向允许当前 Service 使用的提前预留。指定 UID 时还须核对 UID。省略 UID 则同名重建后可以重新核实资格。未指定使用者的封存、`requireAllocated: true`、正在删除或已请求 Release 的 Claim 均不能作为新分配的引用来源。所有来源都要满足同址的每一份生效保护。

引用缺失或失效只影响对应族，已正式分配的合法入口继续维护。所有实际族均已解析并发布目标地址且没有额外族声明时，`incus-lb.clemon.icu/IPRequestSatisfied` 才为 True。管理员修改普通预留的 VIP 时，引用者可跟随同族、同部署内的换址。直接声明的地址不会自动改变。详见[保留协议](vip-reservation.md)。

## 更改端口

端点由 VIP、协议和 Service `port` 标识。删除端口、切换协议或更换 NodePort 后，即使节点、EndpointSlice 或子网发现失败，控制器仍会撤销已核实失效的监听和后端，避免后续占用旧 NodePort 的业务收到流量。无法安全裁剪完整规则时先清空受影响 LB 的转发。规则或归属缺失时，检查告警并恢复读取权限，核实实际停转发前勿复用旧端口。端口变化不会解除独立保护。

## 更换 VIP

先预留新地址，再更新同一 Service 的 `incus-lb.clemon.icu/vip4`，保留仍然使用的其他族。新入口就绪并成功写入 `status.loadBalancer.ingress` 后，控制器才清理同族旧地址。查看 `incus-lb.clemon.icu/IPRequestSatisfied` 条件及 Service 事件，确认各族是否完成切换。该条件反映地址分配；转发还取决于合格后端。

```mermaid
sequenceDiagram
    participant K as Kubernetes
    participant C as Controller
    participant I as Incus OVN
    K->>C: Service requests new VIP
    C->>I: Reserve and configure new VIP
    I-->>C: Configuration confirmed
    C->>K: Publish new VIP in Service status
    K-->>C: Status write confirmed
    C->>I: Detach old Service, keep protected VIP
```

**状态写入失败时，新旧 VIP 可能同时可达。** 控制器先配置新监听，再写入 Service 状态。即使 `EXTERNAL-IP` 仍只显示旧地址，也要检查两个地址的监听和实际连通性。确认旧 LB 已释放后再复用旧地址。

同址已有合法使用者时，新申请等待。空址上有多个互斥且合格的新申请时，各方都等待。冲突解除后控制器重新核实资格，队列顺序不决定归属。Service 退出时，若仍有保护，控制器原地清空监听和后端、解除使用者并保留空 LB。即使旧地址已没有监听，显式保护仍须等本轮 `Released` 落盘后，其他合格来源才可接管。

## 从双栈缩减为单栈

要从双栈缩减为单栈，同步修改 Service 的地址族策略、实际 `ipFamilies` 和 VIP 声明。若实际地址族已缩减但 VIP 注解尚未同步，控制器会关闭已移除族的转发，撤回可确认由自己发布的该族 ingress，并暂留预留及发布记录。此时 `IPRequestSatisfied=False`。修正 VIP 注解后解除已移除族的 Service 绑定，或恢复双栈后按最新后端配置。仅改错注解时，仍属于实际地址族的原入口继续维护。

## 来源限制

控制器不执行来源 CIDR 过滤。非空的 `spec.loadBalancerSourceRanges` 或旧注解 `service.beta.kubernetes.io/load-balancer-source-ranges` 均会阻止新申请并关闭已有转发。即使注解无法解析，也会产生 `UnsupportedLoadBalancerSourceRanges` 告警。清空两处限制后才恢复转发。受限期间仍可通过同步移除地址族解除该族绑定。

## 查看最近一次调谐

`incus-lb.clemon.icu/Reconciled` 记录调谐结果。换址时，新 VIP 已发布但旧 VIP 解绑失败，两项条件会同时显示 `IPRequestSatisfied=True` 和 `Reconciled=False`。查看后者的 reason 和 message 可定位阻塞原因。

| Reason | 含义 |
| --- | --- |
| `VIPConflict` | 地址已有使用者、存在互斥的新申请或保留授权不匹配。 |
| `InvalidVIPRequest` | 根据消息里的注解键检查地址格式、允许网段、实际地址族和引用资格。同族同时指定或同时缺少两种来源时，消息列出两个键。 |
| `InvalidPorts` | 检查 `spec.ports` 是否非空，每项的 `port` 和 `nodePort` 都须在 1–65535 范围内，协议须为 TCP 或 UDP。 |
| `AwaitingPublication` | 请求的 VIP 尚未全部发布。按地址族核对 ingress 和后端就绪情况。 |
| `UnsupportedLoadBalancerSourceRanges` | 检查 spec 和旧注解。任一非空都会阻止转发，详见[来源限制](#来源限制)。 |
| `OwnershipUnknown` | 绑定、权限或归属查询仍需核实。 |
| `CleanupPending` | 自有旧入口尚待清理，控制器会继续重试。 |
| `ReconcileFailed` | 其他调谐错误。查看条件的 message、Service 事件和控制器日志定位失败步骤。 |
| `Succeeded` | 已按当前 Service 配置完成调谐。Local 模式下某族无合格端点时，停止该族转发也属于预期结果。 |
