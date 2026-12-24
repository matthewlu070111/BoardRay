# VPS Panel 兼容矩阵

采用稳定版 [v0.92.97](https://github.com/renaissance0721/vps-panel/commit/22528a9e47a764737d879ed83cc67d31bb3c062f)，审计时 main 为 `c437486c81329996f105b388a89cdcf29a4cf7ee`。以[发布版 Agent API v1](https://github.com/renaissance0721/vps-panel/blob/v0.92.97/docs/agent-api-v1.md)、`panel/internal/api/agent_dto.go`、`agentcontrol/result.go` 和 `proxy/traffic.go` 为准。

| 范围 | 状态 | 行为 |
| --- | --- | --- |
| 注册及 WebSocket | 支持 | 实现标识 `io.github.matthewlu070111.boardray`，版本来自 BoardRay 构建，API 为整数 1。旧节点沿用 Token，首次认证连接补全身份 |
| VLESS Vision | 支持 | `proxy.vless.tls.acme`、`proxy.vless.reality`。支持 IPv4 和 IPv6 通配监听，保守地按端口排重，BoardLess 优先 |
| 指标和流量 | 支持 | `metrics`、`client_traffic`。仅向 VPS Panel 发送 vp-client 累计值 |
| 组件回执 | 部分支持 | `config.components.v1`。仅在请求时附加 components。未检查防火墙规则时报告 unknown，环境为 unsupported |
| 禁用和清理 | 部分支持 | 明确禁用只移除 VPS 入站。拒绝卸载、共享运行时清理、自动升级及 decommission |
| 其他能力 | 不支持 | Realm、Sing-box、Hysteria2、Shadowsocks、手动 TLS、出口偏好、诊断、探测、防火墙管理 |
| 旧版兼容参数 | 已废弃 | 接受但忽略 `--vps-agent-version` 和旧配置的 announced_version |
| Linux amd64 | 运行未验证 | 交叉编译，已核验官方核心压缩包。Linux 本机集成测试使用 arm64 |

**面板可能显示同步失败。** v0.92.97 没有 Relay 行时会发送 `realm.purge=true`。BoardRay 不执行清理，此时报告 `realm=unsupported` 和全局 failed。请单独查看 `agent_config_components.statuses.xray`，并检查本地监听。没有 Proxy 行时 Xray 清理也会标为 unsupported。涉及受管清理的删除操作可能被面板限制。

缺少 enabled、请求注销或收到无效代理时保留上一份 VPS 配置。收到未知 WebSocket 类型时继续读取。连接中断期间每 30 秒轮询。身份不匹配时检查原服务器记录和令牌，不自动重置或删除。
