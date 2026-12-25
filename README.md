# CLIProxy Portal

CLIProxy Portal 是一个多用户模型服务门户。管理员可以审批账号、管理上游、发布模型并查看全局用量。用户登录后领取自己的 API Key，用同一个网关地址访问获准的模型。

门户支持 **CPA / CPAMP** 和 **codex-proxy-rs（CPR）**。两套后端可以同时部署，也可以在切换后只运行选中的一套。可选的 Antigravity CLI（AGY）独立处理自己的模型请求。

[部署门户](ops/deployment.md) · [切换后端](ops/relay.md) · [同步 Codex](internal/clientsync/README.md) · [备份与恢复](ops/backup/README.md)

## 先选接入方式

| 使用场景 | 组件 | 客户端请求发往 |
| --- | --- | --- |
| 已有 CPA，只需要账号、Key 和用量管理 | 门户、CLIProxyAPI（CPA）、CPA-Manager-Plus（CPAMP） | CPA |
| 需要统一入口、并发保护、耗时分析和交互下载 | 在上面基础上开启门户网关 | 门户网关 |
| 需要在 CPA 与 CPR 之间切换 | 门户网关、已配置的 CPA / CPAMP 和 CPR | 门户网关，由管理员选择后端 |
| 切到 CPR 后节省服务器内存 | 门户网关、CPR 及其 PostgreSQL 和 Redis，保留原 CPA / CPAMP 配置 | 门户网关 |
| 需要通过 Google 账号使用 AGY 模型 | 给已开启网关的门户加装 Antigravity CLI | 同一个门户网关 |

首次部署默认选择 CPA / CPAMP。已有部署切换到 CPR 后，可停止 CPA 和 CPAMP，保留管理密钥文件、连接配置、网络和持久化数据。CPAMP 停用期间，门户只能展示本地已记录的 CPR 和 AGY 用量，CPA 历史在 CPAMP 恢复后可查。

### 请求怎么走

```mermaid
flowchart LR
    user["浏览器"] --> portal["门户管理页面"]
    portal --> db[("门户 SQLite")]
    portal --> cpamp["CPAMP 管理与历史用量"]
    cpamp --> cpa["CPA"]
    portal --> cpr["CPR"]
    client["Codex / DSH 等客户端"] --> gateway["门户模型网关"]
    gateway -->|选用 CPA| cpa
    gateway -->|选用 CPR| cpr
    gateway -->|AGY 模型或别名| agy["Antigravity CLI"]
```

管理页面和模型网关由同一个 Go 程序提供，分别监听不同端口。页面和静态资源已嵌入程序，门户使用 SQLite WAL。门户本身无需 Node.js 或独立数据库服务。各上游的运行依赖由各自部署提供。

## 第一次使用

### 管理员

1. 按[部署指南](ops/deployment.md)配置门户、内部管理接口和客户端地址，创建首位管理员。
2. 在「管理中心 → 上游管理」检查账号。CPA 授权从 CPAMP 管理，CPR 账号从 CPR 管理端添加，AGY 登录在门户完成。
3. 打开「配置模型与预设」，设置模型启停、别名和思考强度上限。需要操作 CPR 时，先按[切换指南](ops/relay.md)核对 Key 并切换。
4. 在「客户端模型同步」选择要下发的模型、默认模型和各模型的默认思考强度。保存后，用户即可下载同步脚本。
5. 审批用户，检查「系统管理」中的模型网关、模型上游和 Key 对账。在开放服务前配置[资源保护](ops/resources/README.md)和[备份任务](ops/backup/README.md)。

### 使用者

1. 注册并等待审批。获批后打开「API Key」，用登录密码确认领取，立即保存完整 Key。每位用户最多持有一把有效 Key。
2. 打开「可用模型」，复制实际模型名。在客户端填写门户提供的 API 地址和自己的 Key。Codex 用户可按[同步指南](internal/clientsync/README.md)从自己的门户下载 `Sync-Codex.bat`，DSH 用户可参考 [DSH 配置](ops/agy/dsh.md)。
3. 需要验证链路时点击「测试连接」。这会发出一笔真实的小请求，可能消耗上游额度。
4. 在个人用量和日志中查看调用情况。上游额度池展示共享账号的剩余额度，所有使用该账号的用户共同消耗。
5. 如果 Key 遗失或泄漏，请先撤销，再领取新 Key，并更新客户端。完整 Key 仅在领取时展示。撤销也需要验证登录密码。

两端都在线时，门户在 CPA 和 CPR 同时处理 Key。只开一端时，另一端的变更会等待管理员[手动同步](ops/relay.md#key-对账和同步)。重新开放上游直连前，请先同步撤销记录，避免旧 Key 仍能使用。

## 哪项设置影响实际请求

| 设置 | 生效范围 |
| --- | --- |
| 接入后端 | 新进入网关的常规模型请求。已在处理的请求和 AGY 路由保持原样 |
| 模型启停、别名与保留原名 | 决定哪些模型名能调用、别名指向哪个模型。「可用模型」只列真实模型，兼容别名仍可用于请求 |
| 思考强度上限 | 限制请求可使用的最高档位。受支持的较低档位保持不变 |
| 客户端模型同步 | 设置 Codex 可选模型及默认值。用户运行脚本后才会改动本机配置 |
| 资源保护 | 对经过门户网关的新请求检查用户并发、全局并发和主机负载。CPR 内部的账号并发和排队另行生效 |

直连上游的请求绕过门户网关。门户无法为这些请求执行网关限流，也无法补录从未经过网关的交互正文和传输分段。

## 用量和日志怎么读

- **模型**显示请求名和实际模型的对应关系。相同实际模型的用量合并汇总。
- **成功、失败和已拦截**描述请求结果。上游已经开始返回 HTTP 200 的流，后续仍可能中断。已取消的 CPR 请求归入失败，保留具体原因。
- **平均耗时**按请求总耗时除以样本数计算。分段缺失时显示 `—`，不计为零。详见[用量、日志和耗时](ops/relay.md#用量日志和耗时)。
- **交互下载**取决于网关是否采集到可保存的文本、记录保留情况和访问权限。全局日志显示最近 100 条，统计总量可以更大。
- **刷新配置**重新读取配置与目录。**刷新额度**主动查询上游剩余额度，不能重置上游的计费窗口。

## 运维文档

| 想完成的操作 | 入口 |
| --- | --- |
| 构建、创建管理员、配置地址、升级 | [Docker 部署与升级](ops/deployment.md) |
| 切换 CPA / CPR、同步 Key、配置模型、排查统计 | [后端与网关](ops/relay.md) |
| 给用户下发 Codex 配置、恢复本机文件 | [Codex 配置同步](internal/clientsync/README.md) |
| 接入 Google 账号、处理工具回传和长会话 | [AGY 接入](ops/agy/README.md) · [DSH 配置](ops/agy/dsh.md) |
| 设置并发、监控 CPU 和内存、采集磁盘占用 | [资源保护与监测](ops/resources/README.md) |
| 定时备份、单独恢复 CPR、整机迁移 | [备份与恢复](ops/backup/README.md) |
| 排查连接慢、上传超时、不同网络表现不一致 | [Windows 网络诊断](ops/portal-network-diagnostics.md) |

## 开发

使用 Go 1.24 或更高版本。在仓库根目录运行所需的检查。前端测试使用 Node.js 内置测试运行器，无需安装 npm 依赖。运维脚本的测试使用 Python 3。

```bash
go test ./...
go vet ./...
go build ./cmd/portal
node --test internal/webui/tests/*.test.cjs
python3 -B -m unittest discover -s ops -p 'test_*.py'
```

| 目录 | 主要职责 |
| --- | --- |
| [cmd/portal](cmd/portal) | 服务启动、管理员初始化、备份命令 |
| [internal/httpserver](internal/httpserver) · [internal/webui](internal/webui) | 路由、权限、页面、样式和前端脚本 |
| [internal/service](internal/service) · [internal/store](internal/store) | 业务规则、用量统计、SQLite 存储和迁移 |
| [internal/gateway](internal/gateway) · [internal/agy](internal/agy) | 网关转发、计时、交互采集、ACP 桥接 |
| [internal/cpamp](internal/cpamp) · [internal/relay](internal/relay) | CPAMP 和 CPR 接口客户端 |
| [internal/clientsync](internal/clientsync) · [internal/backup](internal/backup) | 客户端配置生成、备份和恢复 |

反馈问题时请注明后端、是否经过门户网关、时间范围和脱敏后的错误信息。请勿提交真实 Key、密钥文件、用户会话、数据库或交互正文。
