## BoardRay v0.5.0

- 使用 BoardRay 独立身份接入 VPS Panel v0.92.97 Agent API v1，沿用已注册令牌。
- 升级至 Xray-core v26.12.22。保留 BoardLess、VPS Panel 和双控制面模式，支持 VLESS Vision TLS 与 REALITY。
- 持久化累计流量和 BoardLess 待发送报告。升级加入配置预检、统计采样、健康检查与自动回滚。

请从本版本 README 获取带 SHA256 的更新命令。安排维护窗口，重启会中断连接。自定义核心不自动替换。未实现 Realm 和运行时清理，面板下发 purge 时全局状态会显示失败，请查看 Xray 组件回执。旧版历史计费差异不能自动修复。

[迁移说明](https://github.com/matthewlu070111/BoardRay/blob/v0.5.0/docs/MIGRATION.md) · [兼容矩阵](https://github.com/matthewlu070111/BoardRay/blob/v0.5.0/docs/VPS_PANEL_COMPATIBILITY.md)
