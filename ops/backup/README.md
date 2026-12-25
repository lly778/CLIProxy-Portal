# 加密备份与恢复

门户显示备份状态及“备份”“恢复”两个按钮。“备份”弹窗内可设置 GitHub 私有仓库和访问令牌、自动备份开关、备份星期和北京时间（可选择时、分），并下载备份恢复密钥。保留份数、备份来源及部署策略仍由服务器管理员在后台配置。加密、上传、停服及数据切换由宿主机任务执行；门户容器无需 Docker socket 或上游目录挂载。

## 备份范围与两种恢复

仅支持当前 v2 备份（文件头 `CPBACK02`、清单版本 `2`、加密凭据快照版本 `2`），不兼容 v1 或早期 lightweight 备份。来源清单、恢复策略、备份设置及凭据快照均为必需资料，缺失时拒绝备份或恢复，不降级处理。历史文件不由升级过程删除。

远端校验必须完整下载加密附件并核对大小与 SHA256。页面显示获取附件地址、连接下载节点、已读取大小/百分比及尝试次数；下载连接独立于上传连接池。连接与 TLS 握手各限 10 秒，响应头限 20 秒，连续 30 秒无数据则取消本次尝试。临时网络错误最多尝试 3 次，间隔 1、2 秒，每次重新请求附件地址并建立新连接；第二次起使用 HTTP/1.1，避免反复使用可能异常的 HTTP/2 连接。下载校验总时限 10 分钟。内容不一致、API 权限失败和 TLS 证书校验失败不会跳过检查；错误和重试日志只含固定阶段及错误类别，不含令牌、签名下载链接或原始网络错误。未经完整下载验证的附件仍是草稿，不触发旧成功备份清理。

GitHub 管理 API 同样在请求前关闭空闲连接，小型管理请求限 30 秒；安全的 GET 可在临时网络错误后重试三次。POST/PATCH/DELETE 等写请求不自动重试；上传仍保留 10 分钟总时限。各次请求保留证书校验，错误仅记录阶段、方法和错误类别。

备份包含门户 SQLite 和 CPAMP `usage.sqlite` 一致性快照、CPAMP `data.key`、CPA 的 `config.yaml` 和 `auths`，以及用于重新部署的 Compose、`.env`、管理密钥及门户应用密钥。来源由受保护的 `sources.json` 列出，限定允许的文件名称，不允许网页选择任意服务器文件。宿主机任务还会自动生成 `portal/backup/settings.json`，保存仓库地址、自动备份开关、星期、时分和保留份数，无需改动 sources.json。该快照不包含 GitHub 令牌、恢复密钥、密钥保存确认或安装标识。必须来源缺失、链接或读取失败时，不会发布成功备份。

后台恢复策略为备份必填配置。任务会自动保存 `portal/backup/sources.json` 和 `portal/backup/restore.json`，记录实际容器名、Compose 服务名、项目、数据卷、数据库/密钥目标、镜像仓库、健康检查地址及已批准的模板 SHA256。无需在来源配置里手动添加这些生成文件。完整重建策略下，所有重建目标都必须作为对应路径的必需来源列入；不能遗漏、改为可选或指向另一文件。模板权限/批准摘要会在备份前检查，暂存后的模板及配置清单再次比对摘要；不一致时拒绝生成成功备份。两份清单与数据一起加密并进入文件 SHA256 清单，作为新服务器迁移资料，不自动覆盖目标主机当前的后台执行策略。

Linux 后台恢复策略已配置时，任务还会自动保存门户配套的 systemd 定义、定时器、覆盖配置和采集脚本，见下文“宿主机配套任务”。这些文件同样不需要手动加入 sources.json。

`data.key` 用于解密 CPAMP 数据库保存的 CPA 连接凭据，必须与 `usage.sqlite` 成套保留。宿主机核对 CPAMP 的卷、数据库及密钥路径后，使用 SQLite `VACUUM INTO` 生成含已提交 WAL 数据的独立快照。正在运行的 CPAMP 会在取快照前暂停，随后立即恢复并检查健康状态。已经停止的 CPAMP 会保持停止。门户和 CPA 不因备份暂停。

手动和定时备份都允许用 `docker stop` 停用 CPA、CPAMP、CPR 或其数据库容器。请保留容器、镜像、密钥、配置和数据卷。备份不会根据当前路由省略另一端的数据。请避免在备份期间切换容器状态。

标准部署的 CPR 数据库运行时直接导出。若 PostgreSQL 18 或 Redis 已停止，任务会逐个复制其数据目录，用本机同一镜像在无外网的隔离容器中导出副本，原容器保持停止。Redis 会校验并回放 AOF，包含上次 RDB 快照之后的写入。离线导出需留出最大单个数据库目录的临时空间。如果发现数据不全、离线容器在采集期间重启或恢复校验失败，本次备份会报错。执行重建恢复时仍会启动并检查恢复后的服务。

| 操作 | 覆盖内容 | 服务处理 |
| --- | --- | --- |
| 恢复 | 门户 SQLite 及备份设置；本机缺少恢复密钥时补存本次解密密钥 | 停止门户、替换数据库和备份设置、重新启动并验证；不操作 CPA/CPAMP |
| 重建并恢复 | 门户 SQLite 及备份设置、CPAMP usage.sqlite/data.key、CPA 配置与 auths、上游 Compose/.env、CPA/CPAMP 管理密钥及门户连接 CPAMP 的管理密钥、备份及宿主机配套凭据、已配置的 AGY 登录态与内部密钥、本次解密密钥 | 先下载备份记录的固定镜像摘要；停止门户和上游，再重建 CPA/CPAMP、启动门户并检查健康；默认部署继续安装配套宿主机任务及已配置的 AGY |

普通恢复不会还原 CPA 中的原始 API Key、模型别名、思考强度上限或模型启用状态。数据库中的 Key 元数据、账号、客户端模型同步设置、预设、布局和门户统计会恢复到快照时间；运行后仍按当前上游配置正常对账。重建并恢复会把上述上游配置也恢复到备份时间，包括原始 API Key。过期或被撤销的 OAuth 授权仍需重新登录。

客户端模型同步的可选模型、默认模型和各模型默认思考强度保存在门户数据库的 `settings` 表中，两种恢复模式都包含，无需增加备份来源。同步时使用恢复后当前部署的调用地址及当前上游声明的档位。用户电脑上的 Codex 配置、API Key 和脚本生成的本地回退副本不属于服务器备份。

两种在线恢复都会清空备份中的登录会话、密码重置码和待执行同步任务，避免旧会话复活或重放过时上游操作。需要重新登录。门户应用密钥只为全新服务器初始化保留，在线恢复不轮换当前应用密钥；门户本身的 Compose/.env 不由网页恢复覆盖。

恢复任务将阶段、阶段开始时间及提示写入 `restore-status.json`：请求与策略检查、解密解压、清单及数据库校验、部署核对与镜像下载（仅重建）、数据卷准备（仅重建）、目标和磁盘检查、数据暂存、停服、回退快照、数据替换、服务启动/重建及健康检查。失败结果保留出错阶段，自动回退单独提示；进度报告失败不会中断数据切换或回退。页面运行时约每五秒刷新，停服期间保留旧页面等待服务恢复；目前不报告镜像下载百分比或速度。恢复成功后重新登录，成功长提示及回退路径不再显示；失败及异常回退提示保留，后台状态与回退副本不因隐藏提示而删除。

重建模式在解密之前先检查全部必填后台字段、部署模板权限及批准的 SHA256。仅配置门户数据库恢复的主机，会直接列出 `restore.json` 缺失的字段，不再等完整解密后才报“后台重建服务配置不完整”。模板摘要缺失、格式错误或内容变化同样在解密前退出；普通恢复仍只要求门户数据库恢复配置。

两种在线恢复都会还原备份设置，并与数据库置于同一恢复事务中；服务验证失败会一起回退。普通恢复保留已有凭据；本机没有恢复密钥时，将本次成功解密使用的密钥一并纳入事务，已有密钥损坏或无法读取时拒绝自动更换。补存密钥不会自动确认密钥已另存或启用定时备份，仍需管理员保存设置。完整重建恢复会将配套凭据和本次使用的密钥一并纳入事务，备份仓库匹配且凭据成套时恢复自动备份开关。目标主机始终保留自己的安装标识；新机生成新标识，避免清理原服务器的历史备份。

不备份 `usage-archives`、门户独立交互正文、普通日志、镜像文件或备份恢复密钥。GitHub、ESXi、Cloudflare 及 AGY 凭据在独立加密快照中保存。CPAMP 数据库内仍在线的请求记录、用量统计、价格、Key 别名及设置随快照保留；门户内部审计、计时样本也保留。重建恢复替换 CPAMP 数据库和 data.key，不合并新旧统计、不删除现有归档目录或 manager.lock。Docker/Compose、门户程序、DNS 和防火墙是新机安装前提，云端隧道域名路由仍由 Cloudflare 账户管理。

本方案按要求排除归档文件，并非启用历史归档后的完整 CPAMP 归档灾备。如果数据库含已有归档任务/segment 索引，备份仍保留原始数据库，不擅自删除归档索引或 identity ledger；自动重建恢复会在停服前拒绝该包，提示管理员处理配套归档，避免重新启动缺少文件的维护任务。普通门户恢复不受影响。参考 [CPAMP 官方备份说明](https://seakee.github.io/CPA-Manager-Plus/docs/operations/backup.html)。

## 加密包目录结构

GitHub Release 上传单个加密附件 `backup.cbackup`。以下为默认完整部署在解密后的目录示意，不是服务器运行目录，也不代表仓库中已有历史附件已被重新生成：

```text
备份根目录/
├── manifest.json                    # v2 清单、文件 SHA256、上游固定镜像摘要
├── portal/
│   ├── .env
│   ├── compose.prebuilt.yaml
│   ├── compose.gateway.yaml         # 按来源配置和文件存在情况收录
│   ├── data/
│   │   └── portal.db                # 一致性快照，包含资源保护等门户设置
│   ├── secrets/
│   │   ├── portal_app_secret
│   │   └── cpamp_admin_key
│   ├── backup/
│   │   ├── settings.json            # 备份计划、仓库与保留份数
│   │   ├── sources.json             # 备份来源清单
│   │   ├── restore.json             # 后台恢复策略
│   │   ├── credentials.json         # v2：GitHub、ESXi、隧道及 AGY 凭据
│   │   └── host-tasks.json          # Linux 宿主机任务参考清单
│   └── host/
│       ├── ops/
│       │   ├── collect-host-log-metrics.py
│       │   └── collect-esxi-metrics.py
│       └── systemd/
│           ├── cliproxy.slice
│           ├── cliproxy-portal-backup.service
│           ├── cliproxy-portal-backup.timer
│           ├── cliproxy-portal-log-metrics.service
│           ├── cliproxy-portal-log-metrics.timer
│           ├── cliproxy-esxi-metrics.service
│           ├── cloudflared.service.example
│           └── <上述任务名>.d/*.conf
└── upstream/
    ├── compose.yaml
    ├── .env
    ├── versions.json                # 按来源配置和文件存在情况收录
    ├── secrets/
    │   ├── cpamp-admin-key
    │   └── cpa-management-key
    ├── cliproxyapi/
    │   ├── config.yaml
    │   └── auths/                   # 上游授权文件，可为空目录
    └── cpamp/
        ├── usage.sqlite            # 一致性数据库快照
        └── data.key                # 与 usage.sqlite 配套
```

`portal/host/` 只收录实际安装的允许任务、覆盖文件及相应采集脚本；检测到原隧道服务定义时生成不含令牌的 `cloudflared.service.example`。这些参考文件不直接作为恢复程序执行，自动安装使用当前门户程序内置资源。`credentials.json` 必须存在，其中 ESXi、隧道和 AGY 字段仅在已配置时保存。

包内不含备份恢复密钥 `recovery.key`、Docker 镜像、门户二进制、普通日志、`usage-archives/` 或门户独立交互正文。`portal/backup/runtime/` 是恢复时在私有工作目录中生成的凭据暂存目录，不属于原备份内容；普通恢复补存的密钥来自本次成功解密所用密钥，不是从备份包中读取。

## 安装和批准部署档案

### AGY 凭据与重建

已配置 AGY 时，自动生成的 `portal/backup/credentials.json` 还保存以下内容，无需在 `sources.json` 增加 AGY 来源：

| 内容 | 来源或用途 |
| --- | --- |
| Google OAuth 登录文件 | `/var/lib/cliproxy-agy/agy/antigravity-oauth-token`，完整保留文件中的令牌 |
| 内部服务密钥 | `/etc/cliproxy-agy/service.secret`；要求与门户的 `secrets/portal_agy_secret` 一致 |
| 安装身份 | `agy/installation_id`，存在时保存 |
| 资源限制 | 常驻数量及容器内存上限，读取受保护配置中的受限数值 |

会话数据库、恢复索引、生成图片、缓存、日志和程序文件不进入 AGY 归档。加密凭据快照版本为 2，旧版快照拒绝恢复；恢复密钥始终单独保管。普通数据库恢复不替换 AGY 登录态或服务；整套重建将凭据与数据库一同提交/回退，数据提交后安装 AGY。

安装后台时预先创建专用用户和固定目录；AGY 桥接现在随门户在同一个容器中运行。重建按内置定义准备 UID/GID 10001 的持久化目录及登录凭据、内部回环地址、只读密钥和外部官方 CLI 挂载，并恢复常驻数与容器内存上限。新机从 Google 官方固定版本地址下载 CLI 并校验内置 SHA512，同机保留已有官方程序；CLI 不来自备份、不进入镜像。Debian 运行基础镜像由内置 Dockerfile 构建，构建上下文仅包含运行环境文件，不发送数据或密钥目录。

AGY 外部挂载和程序准备在门户容器启动及健康检查前执行，失败遵循数据恢复事务回退；不会启用旧 AGY systemd 服务。数据提交后的其他宿主机任务失败仍保留 `.host-restore-pending` 重试。恢复会使旧 AGY 会话映射失效，不自动重放工具；Google 撤销授权时需在“账号管理”重新登录。升级恢复后台需重新运行 `backup install-host` 更新写入范围，此命令不发起备份。


## 默认部署的一键恢复

Linux systemd 新服务器安装好 Docker/Compose，并将门户程序安装到 `/root/cliproxy-portal/dist/portal-linux-amd64` 后，以 root 执行：

```sh
sudo /root/cliproxy-portal/dist/portal-linux-amd64 backup install-host
```

该步骤属于门户安装：检查 Docker/Compose，缺少 Python 3 时通过系统 apt 安装，建立目录、默认后台策略与来源，安装并启用恢复队列服务/定时器、资源 slice 及日志采集任务；保留已有数据库、后台策略、备份计划和凭据，不提交任何备份请求。然后登录门户，上传 `.cbackup`、输入独立恢复密钥，选择“重建并恢复”。

新机没有 CPA/CPAMP 时，程序只采用内置默认 Compose（与备份模板逐字及 SHA256 核对），校验固定镜像、环境变量和端口后建立部署目录、卷和上游服务；不用手工提取、填写服务名或 SHA256。内置模板支持项目 `cpamp`、CPA 8317（或本机回环 18319）和 CPAMP 18317，以及默认 `/root/cliproxy-portal`、`/root/cpa-manager-plus` 路径。自定义部署仍按下文配置批准档案，不能把任意备份中的模板直接批准为 root 执行文件。

备份的 `portal/backup/credentials.json` 自动包含 GitHub 令牌、存在的 `/etc/cliproxy-esxi/esxi.json` 凭据和证书指纹，以及 `/etc/cliproxy-cloudflared/tunnel-token` 或原 Cloudflare unit 中的 `--token`。快照与数据一同加密，错误与页面不显示秘密；恢复密钥不放入包内。凭据文件以 0600 安装，与数据库、备份计划在同一事务提交或回退。本次解密使用的密钥会被安全保留，供后续备份使用。普通数据库恢复不导入这些宿主机凭据。

数据验证通过后，恢复流程会重新创建门户以刷新管理密钥的单文件挂载，再安装程序内置的备份任务、日志采集、资源 slice、ESXi 采集和隧道服务（相应凭据存在时）。缺少 cloudflared 时自动从 Cloudflare 官方 GitHub Release 下载当前架构附件并核对 API 提供的 SHA256；缺少有效摘要、下载失败或安装失败会保留 `.host-restore-pending`，后台继续重试，只重试配套安装，不再覆盖已提交的数据。完整恢复成功后重新登录，成功提示隐藏；未配置 ESXi 或隧道时，相应可选任务不会自动启用，恢复结果会提示。

### 自定义部署与人工检查

示例对应门户 `/root/cliproxy-portal`、上游 `/root/cpa-manager-plus`。先核对实际路径、容器及 Compose 服务名，不要直接套用于其他部署。

1. 将 `sources.example.json` 按实际路径调整，保存为 `/etc/cliproxy-portal-backup/sources.json`。
2. 将 `restore.example.json` 按实际路径调整，保存为同目录的 `restore.json`。填写正在使用的上游 Compose 的 SHA256、两个批准的镜像仓库、健康检查地址和管理密钥文件路径，以及 CPAMP 命名卷名称、宿主机 usage.sqlite/data.key 路径。用 `docker volume inspect <卷名>` 核对实际挂载目录，不要假定卷名和示例相同。普通恢复只需要数据库、门户容器及健康地址；重建和含 CPAMP 的备份需要全部字段。
3. 策略目录由 root 所有且权限 0700，JSON 文件由 root 所有且权限 0600。上游 Compose 及其父目录也必须由 root 控制，不能允许组或其他用户写入。
4. 数据库目录所有者与门户 UID/GID 相同（预编译部署为 10001:10001）；备份状态目录为同一所有者、0700。恢复目标的父目录须预先建立，不能通过符号链接重定向。
5. 安装本目录的宿主机 service/timer。service 需要读来源文件、访问本机 Docker，写门户 data/secrets、上游部署目录及 CPAMP 数据卷；修改路径时同步修改其 `ReadWritePaths`。三个配置文件应一并升级，旧来源配置不会自动把未列出的 CPAMP 文件加入包内。

```sh
sudo install -d -m 700 /etc/cliproxy-portal-backup
# 先调整示例文件，并用 sha256sum /root/cpa-manager-plus/compose.yaml 填写批准摘要。
sudo install -m 600 ops/backup/sources.example.json /etc/cliproxy-portal-backup/sources.json
sudo install -m 600 ops/backup/restore.example.json /etc/cliproxy-portal-backup/restore.json
sudo install -d -m 700 -o 10001 -g 10001 /root/cliproxy-portal/data/backup
# 全新主机先准备批准的数据卷，确保 systemd 启动时可设置该目录的写权限。
sudo docker volume create cpamp_cpa-manager-plus-data
sudo install -m 644 ops/backup/cliproxy-portal-backup.service /etc/systemd/system/
sudo install -m 644 ops/backup/cliproxy-portal-backup.timer /etc/systemd/system/
sudo systemctl daemon-reload
# 安装完成后先做只读检查；命令失败时补齐配置，不要提交重建恢复。
sudo /root/cliproxy-portal/dist/portal-linux-amd64 backup check-restore \
  --restore-config /etc/cliproxy-portal-backup/restore.json
sudo systemctl enable --now cliproxy-portal-backup.timer
```

重建使用管理员批准的 Compose，而不执行任意上传的部署文件。备份中的 Compose 必须与批准模板完全一致；展开 .env 后的端口、挂载、命令、环境及权限结构也必须与后台档案一致。镜像仅接受批准仓库的 `@sha256` 固定摘要，不自动追踪 latest。模板或结构改变需管理员先审查和重新批准。管理密钥文件可恢复，但门户/CPAMP 的密钥必须相同，CPA 配置中的管理密钥必须匹配。

`backup check-restore` 默认检查重建模式：必填配置、模板权限及 SHA256、各目标的真实父目录、Compose 展开结果、CPAMP 数据卷声明、门户挂载和已有上游容器归属。它允许两个上游容器均不存在，拒绝只存在其中一个的残留部署；不下载镜像、创建卷、停服或覆盖数据，也不访问 GitHub。检查普通恢复时加 `--mode replace-portal-database`。检查通过只表示服务器准备就绪，备份本身的认证、模板兼容性、固定镜像摘要和数据库校验仍在实际恢复时执行。

### 新服务器只有备份文件时

先安装门户程序和 Docker，再完成上面的后台配置。若原批准模板只保存在加密包内，可用独立恢复密钥将备份解密到一个**全新的 root 私有目录**供管理员审查：

```sh
sudo install -d -m 700 /root/portal-restore-review
sudo /root/cliproxy-portal/dist/portal-linux-amd64 backup restore \
  --file /root/backup.cbackup --key-file /root/portal-recovery.key \
  --output /root/portal-restore-review/files
```

该命令只提取并校验，不启动包内服务。备份的 `portal/backup/restore.json` 和 `portal/backup/sources.json` 已保存完整后台清单，同路径迁移无需重新逐项填写；先核对原路径、卷和容器名适用于目标服务器，再采用这两份清单。审查提取目录内 `upstream/compose.yaml` 和 `upstream/.env` 的挂载、端口、环境及权限后，将批准文件按实际路径安装；`restore.json` 已记录模板的批准 SHA256，`sha256sum` 可再次核对。先建立目标父目录及批准的数据卷，再运行 `backup check-restore`，通过后从门户选择“重建并恢复”。提取目录包含明文密钥，完成后清理。

下例仅用于已核对、采用默认同路径的新主机：

```sh
sudo install -d -m 700 /etc/cliproxy-portal-backup /root/cpa-manager-plus
sudo install -m 600 /root/portal-restore-review/files/portal/backup/restore.json /etc/cliproxy-portal-backup/restore.json
sudo install -m 600 /root/portal-restore-review/files/portal/backup/sources.json /etc/cliproxy-portal-backup/sources.json
sudo install -m 600 /root/portal-restore-review/files/upstream/compose.yaml /root/cpa-manager-plus/compose.yaml
sudo install -m 600 /root/portal-restore-review/files/upstream/.env /root/cpa-manager-plus/.env
# 按清单建立其余目标父目录、批准的数据卷，并安装下文的宿主机任务。
```

备份提供原部署资料，目标服务器的管理员负责批准这些资料；程序不会把上传包中的 Compose 自动批准为可执行配置，也不会为缺失字段猜测服务器路径。

### 宿主机配套任务

Linux 新备份自动收集当前安装的以下门户任务及其 `.d/*.conf` 覆盖文件；文件不存在则不虚构已安装状态，存在但权限不安全或无法读取时备份失败：

| 归档位置 | 内容 |
| --- | --- |
| `portal/host/systemd/cliproxy-portal-backup.service` / `.timer` | 宿主机备份与恢复后台、每分钟检查任务 |
| `portal/host/systemd/cliproxy.slice` | 三个容器的资源统计父级 |
| `portal/host/systemd/cliproxy-portal-log-metrics.service` / `.timer` | 日志大小采集任务 |
| `portal/host/systemd/cliproxy-esxi-metrics.service` | 已安装时的 ESXi 指标采集任务 |
| `portal/host/ops/collect-host-log-metrics.py` / `collect-esxi-metrics.py` | 对应已安装采集任务的脚本 |
| `portal/host/systemd/cloudflared.service.example` | 检测到隧道服务定义时生成的不含令牌的 IPv4 服务模板；不复制原含令牌的命令行 |
| `portal/backup/host-tasks.json` | 文件原目标路径、已启用状态及外部依赖提示 |

归档任务是人工审查参考。默认部署的“重建并恢复”自动安装程序内置的 systemd 单元和采集脚本，启用备份 timer、日志采集和资源 slice，并在具备凭据时启用 ESXi 采集与隧道。不会执行归档中上传的脚本或 unit。自定义手工迁移时才按 `host-tasks.json` 核对原路径和启用状态。没有备份整套操作系统或 Docker 程序，Docker 镜像按记录的摘要下载；cloudflared 的自动安装验证官方 SHA256。

任务参考文件不夹带凭据；ESXi 账号密码/证书指纹及隧道令牌由 `credentials.json` 单独加密保存，重建恢复自动写入批准的 0600 文件。旧隧道 unit 的 `--token` 只用于提取令牌，不复制其执行代码。其他门户任务若把令牌或密码直接写在 unit 中，仍会拒绝任务参考快照，要求改用外部凭据文件。

安装策略后，新备份会自动从正在运行的两个上游镜像记录仓库摘要。缺少两项镜像摘要或 CPAMP usage.sqlite/data.key 时拒绝重建恢复。备份期间上游镜像摘要无法确认会失败；不要在凭据或模型配置变更途中备份，跨服务文件并非同一数据库事务。

两个上游容器均存在或均缺失时可以执行重建；仅缺一个时会拒绝，需管理员先核对残留部署。容器必须属于批准的 Compose 项目和服务；数据卷不得被其他容器共享，数据库与 data.key 必须使用批准的命名卷。镜像下载失败会在停服前退出。

## 后台仓库和密钥设置

也可在系统管理页点击“备份”，展开“备份设置”：填写仓库 `owner/repo` 与 GitHub 访问令牌，选择是否启用每周自动备份、备份星期及北京时间（00:00–23:59），验证管理员密码后下载独立恢复密钥；另存保管并勾选确认，再验证密码保存设置。已有令牌留空保持不变，不会回显。保留份数与实例标识保持不变，首次显示默认每周一北京时间 03:00、保留 3 份的计划。保存设置不会排队手动备份；启用自动备份后已过本周计划时间且尚未执行时，宿主机下一次检查可能补执行。下载沿用已有恢复密钥，不轮换。设置保存及密钥下载均需管理员、CSRF 和密码验证，并记录不含秘密内容的操作日志；备份/恢复运行或排队期间禁止修改。来源及恢复策略不能通过网页更改。

恢复后的密钥下载使用门户管理员登录密码验证。普通恢复补存的密钥可从同一入口重新下载，但不会自动勾选另存确认或启用定时备份。已有备份配置却缺少密钥时，下载接口拒绝自动生成替代密钥；需补回原密钥，或通过成功的在线恢复按上述规则保存本次解密密钥。新密钥无法解密旧密钥加密的历史备份。

新建专用 GitHub 私有仓库，并用 README 初始化。fine-grained token 仅授予该仓库 Contents 读写权限，通过 0600 文件传入，不放进聊天、命令参数或日志。恢复密钥独立于应用密钥，必须另存到其他设备；不会进入备份包。

```sh
/root/cliproxy-portal/dist/portal-linux-amd64 backup key \
  --state-dir /root/cliproxy-portal/data/backup \
  --output /root/portal-recovery-export.key

/root/cliproxy-portal/dist/portal-linux-amd64 backup configure \
  --state-dir /root/cliproxy-portal/data/backup \
  --repository lly778/CLIProxy-Portal-Backups \
  --token-file /root/private-backup-token \
  --weekday 1 --hour 3 --minute 0 --retain 3 --enabled=true --key-saved
```

密钥导出目标必须是新文件且在共享备份目录外；已有密钥不会轮换。确认另存后才使用 `--key-saved`。更新配置可省略 `--token-file` 沿用令牌。`--enabled=false` 只停用每周自动调度，不取消运行或排队任务。默认每周一北京时间 03:00、保留最近 3 份；`--weekday` 为 0–6（0 周日，1 周一）。一周按北京时间周一至周日计算，本周计划时间已过且尚未尝试时，下一次 tick 补执行一次；失败不在本周循环重试，手动备份仍可随时请求。

## 门户操作与失败回退

备份和恢复均需要管理员密码和 CSRF 验证。恢复弹窗选择模式，勾选覆盖确认，上传加密的 `.cbackup`；不能填写服务器目标路径。默认使用后台恢复密钥，新服务器也可在弹窗提供独立保管的密钥。密钥随请求私密暂存，解密校验成功后，普通恢复仅在本机缺少密钥时补存，完整重建恢复保存本次使用的密钥，均与数据一同提交或回退；未确认或校验失败不会覆盖数据。

完整加密认证、清单 SHA256、SQLite 结构及有效管理员检查通过后，先将候选文件暂存到目标所在文件系统。停止服务后生成一致性回退副本，再替换数据库及所选模式的其他文件。auths 整目录替换，不与旧授权文件合并。切换或健康检查失败时尝试恢复原文件及原镜像版本；回退失败保留事务记录，不把任务标为成功。

回退副本保存在 `restore-rollback-<随机标识>` 的 root 私有目录中，页面只显示相对标识，无明文下载。副本不纳入定时备份，也不会自动删除，管理员确认恢复结果后再清理。上传包、临时密钥和解密工作目录在任务结束后删除。备份/恢复共享运行锁，不允许同时执行。

异常中断不会盲目清锁或抹掉事务。先确认宿主机任务已结束，检查 `runner.lock` 及 `.database-restore-transaction`；未完成事务由下一次 runner 按记录完成健康检查或回退。只有确认没有仍运行的任务，才可人工移除明确的旧锁。不要手工删除未完成事务或回退目录。

## 加密、上传和保留

流程为 SQLite `VACUUM INTO` → `quick_check` → 文件 SHA256 清单 → gzip → 分块 AES-256-GCM → 本地解密验证 → 确认私有仓库 → 草稿 Release 上传 → 下载 SHA256 验证 → 发布 → 清理旧备份。

低配置主机默认使用 gzip 快速等级 1，压缩与加密直接串流执行；AES 帧缓冲区复用，不按帧反复分配大块内存。本地验证与恢复采用解密 → 解压 → 文件校验的流式处理，不落盘中间 `archive.tar.gz`。同一轮中已做完整性检查的快照只追加 CPAMP 表结构与配套 `data.key` 校验，避免重复扫描；解压后的数据库仍单独检查。末尾认证帧、gzip 校验、文件 SHA256、SQLite 完整性和远端下载校验均保留。

磁盘空间采用分阶段检查。备份预检要求一份源数据（数据库包含 WAL）的快照空间加 128 MiB 余量，并在每个快照文件生成前重查；压缩加密的每次输出写入都检查实际余量，解压验证按待写入文件检查空间，不预设压缩率，也不再以三份完整数据作为启动门槛。快照在验证前清理，验证文件在上传前清理，下载校验不保存副本。空间不足会中止并清理本次临时工作目录，保留现有数据库和旧成功备份；运行时错误会显示所需和可用 MiB。数据库覆盖恢复仍按新数据及回退副本预留空间，未降低回退保障。

快照采用 `VACUUM INTO`。备份性能应按快照、压缩加密、本地验证、上传和下载校验分别衡量；本地处理耗时不包含网络传输，不能据此推算完整任务耗时或保证固定的提速比例。

任务状态 `status.json` 的 `phase` 表示当前阶段，`stage_duration_ms` 记录 `preflight`、`snapshot`、`compress_encrypt`、`local_verify`、`upload`、`download_verify`、`publish`、`retention` 的毫秒耗时，`total_duration_ms` 记录当前尝试总耗时。失败保留失败阶段和已有耗时，不覆盖上次成功备份链接；下一次真实任务开始时重置阶段耗时。宿主机日志也记录 `backup stage=... duration_ms=...`，不包含密钥或文件正文。通过 `journalctl -u cliproxy-portal-backup.service` 可判断瓶颈；不要将每分钟空闲检查的耗时当成实际备份耗时。

每个 Release 仅包含加密的 `backup.cbackup`，标题为“门户备份”，标签使用 `portal-backup-` 前缀，说明标识为 `CLIProxy Portal backup v2`；不再生成或上传恢复脚本。保留份数仅统计当前格式的发布；不识别、恢复或自动清理旧格式发布。认证帧与末尾标记检测损坏、乱序和截断；加密文件小于 GitHub 单附件 2 GiB 限制，解压总量限制为 8 GiB、最多 10000 文件。压缩直接流向加密输出，生成快照的临时副本在验证前释放。备份和恢复在停服前检查磁盘余量，为快照、解密验证及失败回退预留空间；容量不够会拒绝，不会自动删除现有数据或回退副本。只清理本安装标识的成功备份 Release 和 tag，不碰其他安装、软件发布或源码。失败不会清理旧成功备份。

如果快照任务异常退出，下一次 tick 通过独立的宿主机文件锁确认没有仍在取快照的进程，再启动批准的 CPAMP 容器。暂停记录位于 `.manager-backup-paused`；启动或健康检查失败会保留记录。主任务遗留的 `runner.lock` 不会盲目删除，确认任务结束后由管理员处理。

## 全新服务器首次准备

网页一键重建需要一个已经运行的门户、Docker/Compose 和管理员批准的后台策略。整台服务器丢失后，不能在尚不存在的门户里点击按钮。

取回对应版本门户二进制、加密包及另存的恢复密钥，使用原生离线解包命令准备数据。它不读取线上配置、不连接 GitHub、不启动服务，只写尚不存在的目录；不提供额外恢复脚本。

```sh
/path/to/portal-linux-amd64 backup restore \
  --file /path/to/backup.cbackup \
  --key-file /path/to/portal-recovery.key \
  --output /root/recovered-portal
```

默认新机先运行门户程序的 `backup install-host`，再从门户选择“重建并恢复”；新版凭据和配套任务会一并恢复，旧会话与待执行同步任务会清理。自定义部署可先人工检查提取的 `portal/`、`upstream/` 和 `manifest.json`，按上文批准档案配置。恢复密钥仍须从服务器之外提供，DNS 和防火墙按新网络核对。不要执行 `docker compose down -v` 或覆盖未经确认的现有数据。
