# 通过 Antigravity CLI 接入 AGY

[部署门户](../deployment.md) · [DSH 配置](dsh.md) · [Codex 客户端同步](../../internal/clientsync/README.md) · [资源保护](../resources/README.md)

AGY 在门户内独立处理 Responses 请求。切换 CPA / CPAMP 和 CPR 不会切换 AGY 账号。用户沿用门户分配的 Key，管理员在服务器上维护 CLI、账号授权和可用模型。

## 1. 准备 CLI 和持久化目录

先按部署指南准备门户和网关。取得支持 `agy acp` 的 Linux CLI，并核对运行平台。运行镜像不包含 CLI。门户和 ACP 桥接在同一个 Go 进程中运行，内部 HTTP 和 MCP 端口只监听回环地址，无需对外映射。

| 宿主机路径 | 容器内路径 | 用途 |
| --- | --- | --- |
| `/opt/cliproxy-agy/bin/agy` | 相同路径，只读 | Antigravity CLI |
| `/var/lib/cliproxy-agy` | 相同路径，可写 | 账号凭据、原生会话和门户恢复索引 |
| `secrets/portal_agy_secret` | `/run/secrets/portal_agy_secret`，只读 | 门户内部服务凭据 |

在项目根目录执行以下命令，将 `/path/to/agy` 换成已核实的二进制文件。已有服务升级前先安排维护窗口。

```bash
sudo install -d -m 755 /opt/cliproxy-agy/bin
sudo install -m 755 /path/to/agy /opt/cliproxy-agy/bin/agy
sudo install -d -m 700 -o 10001 -g 10001 /var/lib/cliproxy-agy
```

**以下步骤仅供首次安装。** 内部密钥用于鉴权及状态加密。已有任一份密钥时先核对原件和备份，切勿重新生成。标准备份要求宿主机和门户使用同一份密钥。

```bash
(
  set -euC
  umask 077
  sudo install -d -m 700 /etc/cliproxy-agy
  sudo test ! -e /etc/cliproxy-agy/service.secret
  openssl rand -hex 32 > secrets/portal_agy_secret
  sudo install -m 600 secrets/portal_agy_secret /etc/cliproxy-agy/service.secret
  sudo chown 10001:10001 secrets/portal_agy_secret
)
```

## 2. 启动桥接并授权

将 [compose.agy.yaml](../../compose.agy.yaml) 加到现有 Compose 组合中。下面假设使用预编译门户和默认网关。已有 CPR、外部网络或其他自定义覆盖文件时，保留原组合再追加 AGY。

```bash
portal=(docker compose -f compose.prebuilt.yaml -f compose.gateway.yaml)
# 已接入 CPR 时保留
# portal+=(-f compose.relay.yaml)
portal+=(-f compose.agy.yaml)
"${portal[@]}" config --quiet
"${portal[@]}" up -d --build --no-deps cliproxy-portal
"${portal[@]}" logs --tail 50 cliproxy-portal
```

| 配置 | 默认或示例值 | 用途 |
| --- | --- | --- |
| `PORTAL_AGY_EMBEDDED` | `true` | 在门户进程内启动桥接 |
| `PORTAL_AGY_SECRET_FILE` | `/run/secrets/portal_agy_secret` | 内部服务凭据文件 |
| `AGY_COMMAND` | `/opt/cliproxy-agy/bin/agy` | CLI 可执行文件 |
| `AGY_HOME` | `/var/lib/cliproxy-agy` | 持久化工作目录 |
| `AGY_MAX_SESSIONS` | `3` | 并发请求槽位 |
| `PORTAL_CONTAINER_MEMORY` | `1024000000` | AGY 覆盖文件中的容器内存上限，字节 |
| `AGY_CATALOG_REFRESH_EXPERIMENTAL` | `false` | 实验性目录刷新，默认关闭 |

门户和 CLI 共享容器内存。并发槽位控制同时处理的请求数。「资源保护」中的常驻对话上限控制保留多少个内存会话，默认 3，范围 0 至 16，0 表示不限常驻数量。调低上限时优先转存已完成且空闲的会话。

1. 打开 **上游管理 → Antigravity CLI（ACP）→ 账号管理**，按页面指引完成 Google 授权。若卡片显示「尚未配置」，先检查 Compose 覆盖文件、CLI 权限和密钥挂载。
2. 点击「刷新配置」更新目录和思考档位。门户也会尝试读取 AGY 额度。只需更新余量时点「刷新额度」。仅显示官方返回的窗口，读取失败时注意区分上次同步值和暂无数据。
3. 在「配置模型与预设」启用模型，按需配置别名、是否保留原名及思考强度上限。应用后用已审批用户的 Key 核对目录。
4. 需要验证整条上游链路时，可在「可用模型」执行「测试连接」。这会发起真实的小请求。

更换账号时，新授权失败会保留当前账号。成功切换或退出后，旧账号运行中的会话及响应链失效。请先结束正在执行的任务。

## 3. 客户端调用

真实模型 ID 使用 `agy/<模型ID>`。显式配置的别名可以不带 `agy/`，但不能与其他路由冲突。客户端按保存的完整别名请求。目录只展示可见的真实模型，隐藏原名后不要依靠目录查找别名。

| 接口 | 行为 |
| --- | --- |
| `GET /v1/models` | 查看网关公开的真实模型 |
| `POST /v1/responses` | 流式或非流式生成，支持工具交接和会话续接 |
| `POST /v1/responses/compact` | 提交完整历史，返回本通道可重放的加密摘要项 |

下面的示例省略了思考档位。将 `agy/example-model` 换成已启用且可调用的名称。传入 `reasoning.effort` 时以当前模型声明为准，未声明的 `none` 也可能被拒绝。

```json
{
  "model": "agy/example-model",
  "input": "请用一句话概括你的用途。",
  "stream": true
}
```

AGY 生成使用 Responses HTTP 或 SSE。不要向此通道发送远程输入文件、远程图片 URL、WebSocket 请求或 `max_output_tokens`。图片需以内嵌数据提供。客户端项目文件由本地执行器读取，门户不会自动取得本地项目目录。

## 工具在哪里执行

| 执行方 | 负责的操作 |
| --- | --- |
| 客户端 | 文件读取、Shell、补丁、电脑操作和客户端提供的函数 |
| 官方 AGY | 由账号和 CLI 支持的网页搜索、网页读取及图片生成 |
| 远程 MCP 服务 | 使用该服务独立授权、经过审批的远程调用 |

客户端工具调用结束后，以原 `call_id` 回传结果。门户核对会话、工具声明、参数、类型和来源。并行调用要分别匹配 ID，切勿用空结果代替尚未完成的操作。

| 声明 | 调用 | 回传 |
| --- | --- | --- |
| `shell`，本机环境 | `shell_call` | `shell_call_output` |
| `local_shell` | `local_shell_call` | `local_shell_call_output` |
| `apply_patch` | `apply_patch_call` | `apply_patch_call_output` |
| `computer` / `computer_use_preview` | `computer_call` | `computer_call_output` |
| 客户端工具发现 | `tool_search_call` | `tool_search_output` |

同一会话省略 `tools` 沿用当前目录，显式传入 `[]` 撤销工具。新增、修改、撤销和批量结果需通过完整校验。延迟加载工具经发现或引用后才开放。`tool_choice` 可以指定自动、禁用、必须使用、指定工具或允许列表。自由文本工具的格式约束会作为说明交给模型。

文字、结构化数据和内嵌图片按真实结果回传。官方生图可返回 PNG、预览和有时效的原图下载链接。检查 `metadata.portal_unavailable_tools` 可了解缺失的可选能力。后台对退出码、运行中、异常输出、未执行和未知结果的分类仅供诊断，不会触发自动重试。

### 远程 MCP

带有 `server_url` 的声明由门户连接公共 HTTPS Streamable HTTP 服务。最多 4 个服务，不接受私网、回环地址、重定向、URL 内嵌凭据和旧式 SSE 传输。下例中服务地址、模型和授权都是占位符。

```json
{
  "model": "agy/example-model",
  "input": "读取已授权文档服务中的项目记录",
  "tools": [{
    "type": "mcp",
    "server_label": "docs",
    "server_url": "https://mcp.example.com/mcp",
    "authorization": "<远程服务的 bearer token>",
    "allowed_tools": ["read_record"],
    "require_approval": "always"
  }]
}
```

- 默认先返回 `mcp_approval_request`。客户端沿原响应链提交匹配的 `mcp_approval_response`，重新附上声明和远程授权。仅显式设置 `never` 时跳过审批。
- 执行结果以 `mcp_call` 返回。客户端无需重复执行。权限、声明或授权变化时重新校验，执行结果未知时不自动重发。
- 远程服务使用自己的凭据。不要复用门户 Key。远程 bearer 不写入模型定义、普通日志或恢复快照。

## 长对话与压缩

| 限制 | 计算范围 | 超限时先处理 |
| --- | --- | --- |
| 10 MiB | 单个 AGY HTTP 请求体，包含 JSON 与内嵌数据 | 缩小附件，拆分请求或精简历史 |
| 160 KiB | 单次交给 CLI 的文字，按实际字节计算 | 排查最新消息、未完成的工具交互、指令和工具定义 |
| 64 张 | 图片数量校验 | 减少单次传入的图片 |

续接时，门户结合用户、Key、实际模型、响应链和历史内容定位会话。历史前缀可对齐时通常只把新增内容交给 CLI。即使客户端重复上传整份历史，HTTP 请求体仍受大小限制。修改历史、系统指令或模型后可能需要重建。

新建或重建时，门户可将旧历史分段摘要，保留近期原文和最新输入。历史图片随文本进入多模态摘要。每次切分会计入已有摘要和指令占用，最终也会核对摘要、工具事实和保留原文的合计大小。最新用户输入或未完成的整轮交互本身过大时，仍可能收到 `413 latest_input_too_large`。优先减少工具返回的全文和重复数据，再拆分最新任务。

显式压缩需要完整的 `input`，只传 `previous_response_id` 不足以压缩。摘要项绑定门户用户、Key 和实际模型，仅能在本 AGY 通道重放。跨供应商切换时请新开会话，或只迁移可读历史。Codex 的固定交接摘要可以在对齐的原会话中生成，等待工具时要先补齐真实结果。

## 会话恢复与资源

- 同一会话仅追加用户或指令消息时，最多排队 4 项，还要满足门户并发限制。真实工具结果单独处理，避免被排在等待它的任务之后。
- 相同请求优先复用交付中的输出或完成回复缓存。断开后有 30 秒重连宽限，完成回复缓存有效期 10 分钟，容量有限。
- 未完成的交接最多尝试一次受限自动接管。已确认成功的操作不重复执行。明确失败的结果会交回模型。未收到结果时标记 `UNKNOWN`，跳过该操作及依赖它的步骤。后续真实结果通过原调用校验后可以更正未知状态。
- `AGY_HOME` 存放原生会话和加密恢复索引。完整快照在移出内存、关闭、中断或正常停机等时点保存。等待工具时先保存交接状态再释放。突然断电、强杀进程或磁盘故障可能丢失尚未归档的进度。后台清理闲置超过 7 天的会话。

## 日志与故障定位

流式请求通过校验并取得名额后发送 `response.created`。静默期间的 SSE 保活注释不代表模型有新输出。CLI 完成步骤后，门户读取实际用量增量。内部摘要也可能消耗额度。日志中的 `—` 表示没有可用数值，不能据此推断消耗为零。

| 现象 | 检查顺序 |
| --- | --- |
| `400 unsupported_model_option` | 刷新模型目录，核对请求模型和思考档位，包括命名等后台请求 |
| 加密或不透明上下文被拒绝 | 确认历史和压缩项是否来自其他供应商、用户或模型 |
| `413 tool_definitions_too_large` 或 `tool_update_too_large` | 减少一次声明或更新的工具及说明，检查系统指令长度 |
| `429 busy` | 并发请求槽位已满，等待最多 10 秒后仍未取得名额 |
| `429 session_limit` | 暂时没有可安全转存的会话，检查生成中和等待工具的任务 |
| 生成失败或中途断流 | 按请求时间、响应 ID 和工具状态区分排队、摘要、推理与交付。门户错误详情采用英文，客户端保留协议错误信息 |

## 备份与重建恢复

完整备份保留 AGY 登录凭据、内部密钥及必要配置，不包含 CLI 程序和历史会话。原机重建容器时可复用持久化目录。换机恢复时重新准备 CLI，按需重新授权 Google 账号。详见[备份范围](../backup/reference.md#agy-和宿主机任务)。

本目录的 `HANDOFF-*`、`PROTOCOL-VALIDATION-*` 和 `OPTIMIZATION-CHECKLIST-*` 是按日期保存的历史记录。[检查点预算补丁工具](patch_context_512k.py)只适用于脚本校验的特定 Linux x86-64 二进制，常规部署无需运行。
