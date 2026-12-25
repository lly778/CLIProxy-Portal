# Windows 到门户网关的网络诊断

[部署与地址](deployment.md) · [用量、日志和耗时](relay.md#用量日志和耗时) · [诊断脚本](Test-PortalNetwork.ps1)

当客户端长时间等待首字节、上传大请求很慢或偶发超时时，可以在同一台电脑上对比小请求、连接复用和大请求。工具需要 Windows PowerShell 5.1 和 `curl.exe` 7.75 以上版本。要区分本机发送时间和发送后的等待时间，请使用 curl 8.10 或更高版本。

## 先确认目标地址

将 [Run-PortalNetwork.cmd](Run-PortalNetwork.cmd) 和 [Test-PortalNetwork.ps1](Test-PortalNetwork.ps1) 放在同一目录，在该目录打开 PowerShell。每次都显式指定 `-BaseUrl`，把示例地址换成自己的 HTTPS 模型网关。脚本自带预设地址，直接双击可能连到其他服务。地址省略 `/v1` 时脚本自动补齐。

**先检查当前进程是否设置了 `PORTAL_DIAG_API_KEY`。** 即使指定 `-SkipUpload` 或 `-NoPrompt`，脚本仍会把已有环境变量中的 Key 用于 GET。以下命令在检测到该变量时会跳过本次检查，不输出 Key。

```powershell
$api = 'https://api.example.com/v1'
if ($env:PORTAL_DIAG_API_KEY) {
    Write-Warning '当前会话已设置诊断 Key，请先确认目标和凭据。'
} else {
    .\Run-PortalNetwork.cmd -BaseUrl $api -Label check -SkipUpload -NoPrompt
}
```

未带 Key 收到 HTTP 401，说明请求已抵达需要鉴权的入口。遇到 404 或重定向，先核对域名、端口和反向代理路径。

## 对比原网络与手机热点

确认目标可信、网关会拒绝未知模型后再做上传测试。用同一台电脑、同一个门户用户的 API Key 和相同的客户端设置。没有预设环境变量时，按提示隐藏输入 Key。请勿输入管理密钥。

1. 在原网络执行第一条命令。
2. 切换到手机热点，等待网络稳定后执行第二条命令。

```powershell
.\Run-PortalNetwork.cmd -BaseUrl $api -Label original
.\Run-PortalNetwork.cmd -BaseUrl $api -Label hotspot
```

如需比较 DNS 解析结果与指定地址，把 `192.0.2.10` 换成已核实的网关 IP。`-CompareIp` 会增加一组固定 IP 请求，保留原 Host 和 HTTPS SNI。

```powershell
.\Run-PortalNetwork.cmd -BaseUrl $api -Label compare -CompareIp 192.0.2.10
```

curl 会忽略配置文件并禁用显式代理。系统 VPN、TUN 仍可能接管连接。报告列出的进程只能作为线索，请同时检查实际连接 IP、接口和 DNS 结果。

## 每轮会产生什么请求

- 脚本检查 DNS、TCP 握手与 ICMP，然后请求 `/v1/models`，并在同一个 curl 进程中连续执行三次 GET 观察连接复用。
- 只有提供 Key、允许上传且当前路径至少一次模型列表请求成功返回 200 时，才向 `/v1/chat/completions` 发送诊断 JSON。默认大小为 1,024、65,536 和 241,877 字节，每种大小发送两次。
- 上传使用带有本轮 ID 的 `__portal_network_diagnostic_` 开头的模型名。网关或上游可能记录失败。若存在未知模型兜底路由，请使用 `-SkipUpload` 避免真实推理和费用。
- 只有 curl 正常退出、上传字节数符合预期、HTTP 400 且响应正文包含本轮模型名时，`diagnostic_body_confirmed` 才为真。其他返回值要结合网关策略判断，通用的 400 或 404 无法证明已读完诊断正文。

每个 HTTP 请求默认超时 60 秒，不自动重试或跟随重定向。`-Repeat` 调整单次 GET 和各尺寸上传的重复次数，`-TimeoutSeconds` 调整超时。指定自定义大小时，在允许执行脚本的 PowerShell 会话中直接向 `.ps1` 传递数组，例如 `-UploadBytes 1024,65536`。

## 从报告定位慢在哪一步

默认在工作目录新建 `portal-network-<运行 ID>`。CMD 启动器将工作目录设为脚本所在目录。`-OutputDirectory` 必须指定尚不存在的目录。

| 文件 | 先看什么 |
| --- | --- |
| `summary.txt` | 按路径、类型和大小查看成功数及耗时中位数 |
| `timings.csv` | 按请求对比状态码、耗时、实际 IP、端口和可选的 CPA trace ID |
| `report.json` | 结合运行环境、接口、DNS 与探测信息核对逐笔数据 |
| `traceroute.txt` | 仅指定 `-TraceRoute` 时采集，缺失跳点无法单独证明 TCP 丢包 |

| 字段 | 含义 |
| --- | --- |
| `dns_ms` | 本次 curl DNS 耗时，可能命中系统缓存 |
| `tcp_ms` | DNS 完成到 TCP 建连的时间，复用连接通常为 0 |
| `tls_ms` | HTTPS 握手时间，明文 HTTP 为 0 |
| `request_ready_ms` | 从请求开始到准备传输的累计时间 |
| `local_send_complete_ms` | 从请求开始到 libcurl 发送最后一个字节的累计时间 |
| `local_send_phase_ms` | 准备传输到 libcurl 发送最后一个字节的时间 |
| `after_local_send_to_first_byte_ms` | 上述最后字节发送时刻到收到首字节的时间 |
| `first_byte_ms` | 从请求开始到收到第一个响应字节的累计时间 |
| `response_receive_ms` | 首字节到 curl 接收结束的时间 |
| `total_ms` | 整次 HTTP 请求的累计耗时 |

发送完成表示 libcurl 已经交出最后一个字节，数据仍可能在本机发送队列或网络中。该值不能用作 TCP 确认或网关收齐请求的时间。发送后的等待还包括网络传输、代理转发、服务端处理和回程。字段定义见 [curl 时间指标](https://curl.se/docs/manpage.html#-w)。

| 现象 | 下一步 |
| --- | --- |
| 首次 GET 慢，复用连接快 | 对比 DNS、TCP 和 TLS。长时间 SSE 还需单独观察 |
| 固定 IP 后明显改善 | 检查解析结果、不同入口的路由和代理 fake-IP |
| 小 GET 很快，大请求很慢且收到预期 400 | 对照发送阶段与首字节等待，核对服务端读完请求的时间 |
| 原网络慢，热点稳定 | 检查原网络的路由器、代理、链路和带宽 |
| 两轮都快，只有真实推理慢 | 核对客户端实际路径、协议、请求体大小、上游队列与生成耗时 |

关联日志时使用 `run_id`、带时区的时间和来源端口。有 `cpa_trace_id` 时可进一步核对 CPA 记录。诊断失败可能没有用量记录。脚本通过标准输入把 Key 交给 curl，结束时清理临时请求与响应。对外分享前请检查报告中的地址、接口、进程信息和路径。
