# 本地验证与现场验收

普通 Go 测试使用生成的证书、模拟的 Kubernetes 对象和本地 Incus HTTP 替身。以下命令运行包含双 manager 接管用例的全仓竞态测试。可通过 `KUBEBUILDER_ASSETS` 指定 envtest 目录，或在 PATH 中提供 `setup-envtest`。脚本会先检查 kube-apiserver 和 etcd 两个可执行文件。

```sh
./hack/test-envtest.sh
```

集成测试启动本地 API server 和 etcd，使用共享 Lease 和可注入清理失败的 Incus 替身。多 namespace 用例分别加载受限和全集群 RBAC，验证同名 Service 的 EndpointSlice 隔离、Node 地址变化、跨 namespace 的 VIP 交接，以及启动后新建 namespace 的 Service 接管。

2026-12-02 在 sea 使用单副本 controller、双栈 Local Service 和真实 LAN 客户端，验证了按族更新 OVN 转发、保留客户端源地址、IPv6 精确路由撤告与恢复。2026-12-03 使用双副本验证了换址中途的 leader 接管和两个 Service 之间的同址交接。观测时间与清理结果见 [现场验收记录](../openspec/changes/archive/2026-12-03-add-incus-service-load-balancer/tasks.md)。

本次首版本地验证使用 Go 1.27.4 和 Kubernetes 1.37.0 envtest。双 manager 测试使用示例 RBAC 对应的 ServiceAccount 身份，通过 API server 验证启动同步、端点迁移、Lease 接管和未完成的旧地址清理。已通过完整 Go 测试、内部包竞态检查、构建、go vet 及 Kustomize 渲染。linux/arm64 镜像已在本地构建，并在隔离网络下验证了帮助入口和缺少配置时的失败退出。
