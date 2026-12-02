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

要从双栈缩减为单栈，同步修改 Service 的地址族策略、实际 `ipFamilies` 和 VIP 声明。首版仅支持空的 `loadBalancerSourceRanges`；填写该字段将关闭此 Service 已绑定入口的转发。
