# v0.4.0 发布说明

> [!WARNING]
> **破坏性更新 / BREAKING CHANGE — 禁止直接替换旧镜像或混跑新旧协议。**
> 从 v0.3.0 等旧版升级时，Service 类名、注解、条件、Finalizer、节点标签和 Incus 归属标记均不兼容。没有自动迁移。需重建受影响的 Service，请预留停机窗口。

升级前请阅读 [v0.4.0 英文迁移手册](migration-v0.4.0.md)，其中包含清理检查、配置示例和回退步骤。

1. 先按[升级前检查](operations.md#升级前检查)保存声明、核清外部映射和未决写入。使用旧测试协议的环境还需执行[切换与回退步骤](claims.md#旧测试协议切换与回退)。
2. 保留旧控制器及其权限，待旧 Service 退出并确认 Finalizer、绑定和 Incus 归属标记已清理后再停旧部署。无法核实时暂停升级。
3. 使用 `ghcr.io/c1emon/incus-lb-controller:v0.4.0` 和[同版本清单](../config)，按新协议重建 Service。核对新 UID、绑定和实际流量。外部消费者取得本轮确认后才能新建映射。

## 使用者需要调整的配置

- Service 使用 `incus-lb.clemon.icu/ovn` 类。IPv4、IPv6 各自选择直接地址或 Claim 引用，见 [Service 配置](services.md)。同步更新节点标签、选择器和声明源。重建 Service 后按新 UID 核实绑定。
- 安装与镜像匹配的 CRD、RBAC 和准入策略。外部消费者接入前核实[授权范围](claims.md#单独接入消费者)。共享 CRD 和准入资源须由所有部署协调管理。
- 使用集群级 `VIPReservationClaim` 预留地址。显式保护的消费者须检查当前请求和代次的回执。遇到 Unknown 时暂停新建和重建，遇到 Invalidated 时先撤销依赖映射，再以新 ID 申请。清理完成后显式释放，详见[消费者接入要求](vip-validation.md#external-nat-仓库接入要求)。

## 运行行为

Service 退出后，仍有保护的 VIP 保留空 LB。多份保护独立释放，最后一份不兼容责任解除前禁止接管。控制器在发布和紧急停转前复核最新证据。无法证明写入已终结时，同址操作可能持续阻塞，按[未决操作人工核实](claims.md#未决操作人工核实)处理。

## 验收状态

本地全仓竞态测试、Kubernetes 1.37.0 envtest 和两种安装范围的清单渲染检查已通过。Buildx 生成的 OCI 索引包含 `linux/amd64` 和 `linux/arm64`，两种镜像均已在本地核对二进制架构并运行 `/manager --help`。

[单节点 Incus OVN](vip-validation.md#隔离-incus-验收记录)和 [M3 同址交接](vip-validation.md#m3-联验记录)使用 `38d0f24` 镜像及修正后的准入清单，覆盖 IPv4 静态 TCP。撤销映射后仍可能有存量连接数据到达原后端。
