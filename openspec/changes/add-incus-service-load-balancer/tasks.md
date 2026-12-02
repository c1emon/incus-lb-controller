# 首版实施任务

## 1. 接管与声明

- [x] 1.1 按设计目录建立单 Go 模块、cmd/main.go 和 controller 入口，接入部署配置及 TLS 校验；用 go build ./... 和非默认配置、缺少必填字段、非法 CIDR、证书密钥不匹配的启动用例验证。
- [x] 1.2 实现 class、观察范围、VIP 和端口校验；用设计中的两份 Service 示例和越界、错族、缺少 NodePort 用例验证，并在使用说明记录声明和换址方式。

- [x] 1.3 在期望监听生成前处理 `loadBalancerSourceRanges`；验证缺省和空列表正常、非空首次声明不创建、运行中新增限制后所有自有监听关闭（覆盖换址中的候选地址与失败重试），以及清空限制后按最新状态恢复。

## 2. 监听与外部对象

- [x] 2.1 实现按族选择 Cluster/Local 节点与生成各端口后端；以两节点双栈用例验证单族端点清空、节点失去 Ready 和逐端口切片不对称、单个未命名端口及多网卡零个/一个/多个地址匹配。
- [x] 2.2 接入 Incus 客户端、归属检查和带 ETag 的更新；用 API 替身验证同址冲突、版本冲突、空后端时保留地址并清除转发规则、端点恢复后重配。

## 3. 生命周期与运行

- [x] 3.1 实现首次绑定、finalizer、事件、地址请求 Condition 和按族更新 status；以双栈部分成功、换址冲突保旧、切换前后重启、A→B→C 清理超时跨重启、双栈降单栈、地址归他人和清理超时用例验证，并断言每项 ingress 的 ipMode=Proxy。
- [x] 3.2 接入三类资源事件、启动同步、定期重查和 leader election；用本地控制器集成测试验证启动前已有 Service 与端点迁移都能触发重新调谐。以两个 manager 共用一个 Lease 和 Incus 替身，验证仅主副本写入，以及换址发布后退出时备用副本接管清理。
- [x] 3.3 记录收窄范围前清理及误改后恢复原配置的流程，用收窄 CIDR 后恢复配置并删除的用例验证 finalizer 可完成。提供最小运行配置、所需 RBAC 及专用 Incus 身份的配置说明；核对 ConfigMap、Secret、--config、Downward API 与 Lease RBAC 的路径及 namespace 一致，运行 go test ./... 和 go build ./...，记录本地验证范围。

## 4. 现场验收（窗口待定）

- [ ] 4.1 在另行确认的 sea 窗口使用无 selector 的 Service 和两份独立 EndpointSlice，只清空并恢复 IPv6 端点，按设计中的 Local 场景核对精确前缀撤告与恢复、VIP 归属、Service 状态及两族 LAN 流量。以现场观测判定，保留结果和收敛时间。
