# Xray-core 升级

从 v26.3.27 升至 [v26.12.22](https://github.com/XTLS/Xray-core/commit/cb0b20ee851d7fd68a903756b0c6ae3cd6486349)。安装器是版本和归档摘要的唯一构建来源。CI 读取相同值。

| 架构 | 官方文件 | SHA256 |
| --- | --- | --- |
| Linux amd64 | Xray-linux-64.zip | `70d9c5eaee8950b117c1a00ee118ae1e65d3bfd4217c7447a4b37b0cb9d7d34e` |
| Linux arm64 | Xray-linux-arm64-v8a.zip | `8285bb6947cd549abdee391ec022860bdf1230a410b4fc57bd2ecbedbe9c4bd6` |

先校验压缩包，再通过 unzip -p 只读取 xray、geoip.dat 和 geosite.dat 到固定路径。使用候选核心执行 `version`、`run -test -config`。服务启动后检查监听、systemd 和 `api statsquery`。新核心省略零计数的 value 字段。TLS 继续使用 TCP 与双 ALPN 回落，REALITY 使用 RAW 与 target，保留 Vision、UUID、密钥与 Short ID。新核心的 VLESS 客户端出站采用扁平 settings，旧式 settings.vnext 已移除。BoardRay 不写客户端文件。

脚本只自动升级服务与配置路径匹配的受管安装。已有自定义核心需由管理员独立维护。安装时临时目录需允许执行。升级不会修改系统内核或第三方 Xray。
