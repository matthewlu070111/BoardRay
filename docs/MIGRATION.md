# v0.4.2 → v0.5.0

按 README 校验安装器后执行 `sudo bash /tmp/boardray-install.sh --update --unattended`。自定义安装目录和服务名需保持一致。先备份配置、证书、ACME 目录和状态，限制备份访问权限。勿重新提交一次性注册令牌。

- 独占锁位于 /run/boardray-upgrade.lock。候选版本通过配置测试后暂停 Agent，保存最后一次可用的统计。安装目录下的 .upgrade 保存旧程序、地理数据库与运行配置。多个文件逐个原子替换，无法保证整体瞬时切换。
- 本地健康检查失败会尝试回滚。强制中断后重新运行同一命令，若发现 active 标记先恢复并退出，请确认服务恢复后再重试。若备份损坏，保留现场并手工修复。运行期配置另用 config.json.rollback 恢复，失败的同一配置在当前进程内不会反复激活。
- 沿用节点令牌、Agent Token、Agent ID、Server ID、UUID 和凭据。升级不替换 ACME、证书和 Nginx 设置。重启会中断连接。远端故障本身不触发程序回滚。

## 统计边界

BoardLess 使用增量及持久化 reportId。VPS Panel 以首次收到的累计值建立基线，计数下降时该次增量为零。迁移时以零建立新基线，确认并写盘后再上传新累计值。保留旧 Xray 原始计数作为计算起点，不重复计入旧版已采样流量。旧版误报的历史差额无法从节点还原。

每次采样前后比对 systemd InvocationID。进程变化仅重置原始计数，不回退累计值或待发送队列。已移除客户端最后一批数据单独上报，若面板已删除记录，可能无法入账。最后采样与重启之间、异常断电、旧版程序回滚后再次写入旧格式以及响应丢失都存在统计误差风险。不保证恰好一次交付。恢复时不要用旧快照覆盖在线状态。

## 验证记录

在 macOS arm64 上以 Go 1.27.1 和已验证的官方 Xray 执行以下检查。测试二进制和 geoip.dat、geosite.dat 位于同一目录。

```bash
export BOARDRAY_TEST_XRAY=/private/tmp/boardray-xray.Qkbkzq/xray
go test ./...
go test -race ./...
go vet ./...
for script in scripts/*.sh; do bash -n "$script" || exit 1; done
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=v0.5.0" -o "boardray-linux-$arch" ./cmd/boardray
done
sha256sum boardray-linux-amd64 boardray-linux-arm64 > SHA256SUMS
sha256sum -c SHA256SUMS
```

在临时 Debian 13 arm64 虚拟机中运行真实 systemd、Nginx、VPS Panel v0.92.97、BoardRay v0.4.2 和候选程序。BoardLess 使用本地 HTTP 测试服务，安装器下载由已校验的本地归档和候选包提供。使用临时自签证书和本地信任根。没有申请公网证书。

- `BOARDRAY_TEST_XRAY=/tmp/testx/xray ./test-agent -test.run 'TestLive|TestGeneratedConfig|TestIdentified' -test.v` 通过。三种模式分别验证监听与统计。完成旧身份迁移及新注册。
- 用 `bash install.sh --update --unattended` 测试校验拒绝、注入一次 systemctl restart 失败、恢复 active 标记、成功升级和重复执行。原配置、证书、私钥、Nginx 文件摘要一致。再次更新时 Xray PID 不变。
- 使用独立 Xray 客户端和本地 HTTP 服务验证 TLS 与 REALITY Vision。Nginx 测试将上游替换为本地固定应答，HTTP/1.1 和 HTTP/2 均返回 200。跨回滚再次传输后 Panel 记录的 810 字节与本地 231 字节上行和 579 字节下行一致。
- 使用 BoardLess 的 src/worker/backends.ts 导入器及模拟 GitHub 响应验证本地清单和脚本摘要。未使用生产面板或节点。
