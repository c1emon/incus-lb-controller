# 声明 Service 入口

在控制器观察的 namespace 创建 Service。先预留 VIP，并确认每个地址均在部署配置的 `services.allowedVIPCIDRs` 中。以下示例使用文档地址。可省略 `nodePort`，由 Kubernetes 分配；控制器读取实际分配值。

## IPv4 Cluster

```yaml
apiVersion: v1
kind: Service
metadata:
  name: web-v4
  annotations:
    incus-lb-controller.io/vips: "192.0.2.40"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb-controller.io/ovn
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
    incus-lb-controller.io/vips: "192.0.2.41, 2001:db8::41"
spec:
  type: LoadBalancer
  loadBalancerClass: incus-lb-controller.io/ovn
  ipFamilyPolicy: RequireDualStack
  ipFamilies: [IPv4, IPv6]
  externalTrafficPolicy: Local
  selector: {app: web}
  ports:
    - {name: http, protocol: TCP, port: 80, targetPort: 8080}
```

每个实际地址族须声明一个 VIP。IPv6 优先时可将 `ipFamilies` 设为 `[IPv6, IPv4]`。地址按族匹配，端口支持 TCP 和 UDP。Cluster 使用标签匹配且 Ready 的节点。Local 还要求节点具有同族、同 Service、同端口名和协议的就绪端点。转发到节点在该族 OVN 业务子网内唯一的 InternalIP 及对应 NodePort。

## 更换 VIP

先预留新地址，再更新同一 Service 的 `incus-lb-controller.io/vips`，保留仍然使用的其他族。新入口就绪并成功写入 `status.loadBalancer.ingress` 后，控制器才清理同族旧地址。查看 `incus-lb-controller.io/IPRequestSatisfied` 条件及 Service 事件，确认各族是否完成切换。该条件反映地址分配；转发还取决于合格后端。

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
    C->>I: Remove owned old VIP
```

**状态写入失败时，新旧 VIP 可能同时可达。** 控制器先配置新监听，再写入 Service 状态。即使 `EXTERNAL-IP` 仍只显示旧地址，也要检查两个地址的监听和实际连通性。确认旧 LB 已释放后再复用旧地址。

两个 Service 交接同一个 VIP 时，等待方可能暂时看到 `VIPConflict`。控制器清理旧入口成功后，会唤醒同一观察范围内请求该地址的 Service。等待方重新查询 Incus 归属后才创建监听。管理员从 Incus 直接释放地址时，等待方通过正常重试发现变化。

## 从双栈缩减为单栈

要从双栈缩减为单栈，同步修改 Service 的地址族策略、实际 `ipFamilies` 和 VIP 声明。若实际地址族已缩减但 VIP 注解尚未同步，控制器会关闭已移除族的转发，撤回可确认由自己发布的该族 ingress，并暂留预留及发布记录。此时 `IPRequestSatisfied=False`。修正 VIP 注解后释放已移除族，或恢复双栈后按最新后端配置。仅改错注解时，仍属于实际地址族的原入口继续维护。

## 来源限制

控制器不执行来源 CIDR 过滤。非空的 `spec.loadBalancerSourceRanges` 或旧注解 `service.beta.kubernetes.io/load-balancer-source-ranges` 均会阻止新申请并关闭已有转发。即使注解无法解析，也会产生 `UnsupportedLoadBalancerSourceRanges` 告警。清空两处限制后才恢复转发。受限期间仍可通过同步移除地址族释放该族地址。

## 查看最近一次调谐

`incus-lb-controller.io/Reconciled` 记录调谐结果。换址时，新 VIP 已发布但旧 VIP 删除失败，两项条件会同时显示 `IPRequestSatisfied=True` 和 `Reconciled=False`。查看后者的 reason 和 message 可定位阻塞原因。

| Reason | 含义 |
| --- | --- |
| `VIPConflict` | 请求的 VIP 已被占用。 |
| `InvalidVIPRequest` | 检查 VIP 格式、允许网段、实际地址族和每族地址数量。 |
| `UnsupportedLoadBalancerSourceRanges` | 检查 spec 和旧注解。任一非空都会阻止转发，详见[来源限制](#来源限制)。 |
| `OwnershipUnknown` | 绑定、权限或归属查询仍需核实。 |
| `CleanupPending` | 自有旧入口尚待清理，控制器会继续重试。 |
| `Succeeded` | 已按当前 Service 配置完成调谐。Local 模式下某族无合格端点时，停止该族转发也属于预期结果。 |
