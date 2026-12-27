# 备份文件与自定义部署

[返回备份操作指南](README.md)

## 包内文件

当前格式使用 `CPBACK02` 文件头、版本 2 的清单与凭据快照。旧版 lightweight 和 v1 文件不适用这套恢复流程。每个成功的 Release 只有一个 `backup.cbackup`。下面是标准部署解密后的目录示例，部分文件仅在对应组件启用时存在。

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
│   │   ├── credentials.json         # v2 GitHub、ESXi、隧道及 AGY 凭据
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
    ├── cpr/                         # 标准部署已安装 CPR 时
    │   ├── postgres.dump
    │   ├── redis.rdb
    │   ├── data/identity_hmac_secret
    │   ├── config.yaml
    │   ├── compose.yaml
    │   ├── compose.relay.yaml
    │   └── admin_key
    └── cpamp/
        ├── usage.sqlite            # 一致性数据库快照
        └── data.key                # 与 usage.sqlite 配套
```

`settings.json` 记录仓库、星期、时分、定时开关和保留数量。访问令牌另存于加密包内的凭据快照。恢复密钥、另存确认和目标服务器安装标识不会随这份设置迁移。要求新增或修改备份范围时，应核对[来源清单](sources.example.json)和[恢复策略](restore.example.json)，避免只改其中一份。

### AGY 和宿主机任务

配置 AGY 后，凭据快照自动收集下列内容。

| 内容 | 来源或用途 |
| --- | --- |
| Google OAuth 登录文件 | `/var/lib/cliproxy-agy/agy/antigravity-oauth-token`，完整保留文件中的令牌 |
| 内部服务密钥 | `/etc/cliproxy-agy/service.secret`。要求与门户的 `secrets/portal_agy_secret` 一致 |
| 安装身份 | `agy/installation_id`，存在时保存 |
| 资源限制 | 常驻数量及容器内存上限，读取受保护配置中的受限数值 |

恢复时按内置定义准备 UID/GID `10001:10001`、外部 CLI、只读密钥和回环地址。AGY 与门户共用容器。外部程序与挂载在门户启动前准备，失败按恢复事务回退。旧会话不能继续使用，未确认的客户端工具不会自动重放。Google 授权已失效时，需通过门户重新登录。

宿主机任务仅收录实际安装的项目及其允许的覆盖文件。任务定义或脚本不应内嵌访问令牌和密码。

| 归档位置 | 内容 |
| --- | --- |
| `portal/host/systemd/cliproxy-portal-backup.service` / `.timer` | 宿主机备份与恢复后台、每分钟检查任务 |
| `portal/host/systemd/cliproxy.slice` | 加入该组的容器共用的统计父级 |
| `portal/host/systemd/cliproxy-portal-log-metrics.service` / `.timer` | 日志大小采集任务 |
| `portal/host/systemd/cliproxy-esxi-metrics.service` | 已安装时的 ESXi 指标采集任务 |
| `portal/host/ops/collect-host-log-metrics.py` / `collect-esxi-metrics.py` | 对应已安装采集任务的脚本 |
| `portal/host/systemd/cloudflared.service.example` | 检测到隧道服务定义时生成的不含令牌的 IPv4 服务模板。不复制原含令牌的命令行 |
| `portal/backup/host-tasks.json` | 文件原目标路径、已启用状态及外部依赖提示 |

标准重建使用门户程序内嵌的 systemd 单元和采集脚本。归档中的任务文件仅供审查。ESXi 凭据和隧道令牌由凭据快照单独保存。数据提交后，配套任务安装失败时保留 `.host-restore-pending` 供后续重试。

## 自定义部署

本文中的安装路径基于 `/root/cliproxy-portal` 和 `/root/cpa-manager-plus`。若使用命名卷、不同目录或自定义服务名，请逐项核对。CPR 的备份与专用恢复依赖程序支持的标准目录、容器及挂载，不能仅靠修改下面两份 JSON 迁移到任意布局。

1. 将 `sources.example.json` 按实际路径调整，保存为 `/etc/cliproxy-portal-backup/sources.json`。
2. 将 `restore.example.json` 按实际路径调整，保存为同目录的 `restore.json`。填写正在使用的上游 Compose 的 SHA256、两个批准的镜像仓库、健康检查地址和管理密钥文件路径，以及 CPAMP 命名卷名称、宿主机 usage.sqlite/data.key 路径。用 `docker volume inspect <卷名>` 核对实际挂载目录，不要假定卷名和示例相同。普通恢复只需要数据库、门户容器及健康地址。重建和含 CPAMP 的备份需要全部字段。
3. 策略目录由 root 所有且权限 0700，JSON 文件由 root 所有且权限 0600。上游 Compose 及其父目录也必须由 root 控制，不能允许组或其他用户写入。
4. 数据库目录所有者与门户 UID/GID 相同（预编译部署为 10001:10001）。备份状态目录为同一所有者、0700。恢复目标的父目录须预先建立，不能通过符号链接重定向。
5. 安装本目录的宿主机 service/timer。service 需要读来源文件、访问本机 Docker，写门户 data/secrets、上游部署目录及 CPAMP 数据卷。修改路径时同步修改其 `ReadWritePaths`。来源、策略及服务单元应一并升级，旧来源配置不会自动把未列出的 CPAMP 文件加入包内。

### 策略安装示例

先准备并审查两份配置。以下示例使用工作目录下的 `sources.json` 与 `restore.json`，不要覆盖未经核对的线上策略。只在全新主机需要创建默认 CPAMP 卷时运行 `docker volume create`。

```sh
sudo install -d -m 700 /etc/cliproxy-portal-backup
# 先调整示例文件，并用 sha256sum /root/cpa-manager-plus/compose.yaml 填写批准摘要。
sudo install -m 600 ./sources.json /etc/cliproxy-portal-backup/sources.json
sudo install -m 600 ./restore.json /etc/cliproxy-portal-backup/restore.json
sudo install -d -m 700 -o 10001 -g 10001 /root/cliproxy-portal/data/backup
# 全新主机先准备批准的数据卷，确保 systemd 启动时可设置该目录的写权限。
# sudo docker volume create cpamp_cpa-manager-plus-data
sudo install -m 644 ops/backup/cliproxy-portal-backup.service /etc/systemd/system/
sudo install -m 644 ops/backup/cliproxy-portal-backup.timer /etc/systemd/system/
sudo systemctl daemon-reload
# 安装完成后先做只读检查。命令失败时补齐配置，不要提交重建恢复。
sudo /root/cliproxy-portal/dist/portal-linux-amd64 backup check-restore \
  --restore-config /etc/cliproxy-portal-backup/restore.json
sudo systemctl enable --now cliproxy-portal-backup.timer
```

后台以 [批准的 Compose](upstream.approved.yaml) 和本机策略校验部署。以下情况会阻止重建。

- 模板与批准的 SHA256 不一致，或者展开环境变量后的端口、挂载、命令或权限不符。
- 镜像仓库未经批准，或缺少固定镜像摘要。重建不会自动选用 `latest`。
- 门户与 CPAMP 对应的管理密钥不匹配，CPA 管理密钥与配置不一致，或缺少配套的 `usage.sqlite` 与 `data.key`。
- 只存在一个 CPA / CPAMP 容器、容器归属错误，或其他容器共享了受保护的数据库卷。

### 从离线提取目录核对策略

先按[离线解包](README.md#离线解包)提取。逐项检查 `portal/backup/restore.json`、`portal/backup/sources.json`、`upstream/compose.yaml` 和 `upstream/.env`。提取内容是原部署的参考资料，不会自动成为新机的执行策略。

下面的命令仅适用于确认采用相同路径、尚未写入生产配置的新机。

```sh
sudo install -d -m 700 /etc/cliproxy-portal-backup /root/cpa-manager-plus
sudo install -m 600 /root/portal-restore-review/files/portal/backup/restore.json /etc/cliproxy-portal-backup/restore.json
sudo install -m 600 /root/portal-restore-review/files/portal/backup/sources.json /etc/cliproxy-portal-backup/sources.json
sudo install -m 600 /root/portal-restore-review/files/upstream/compose.yaml /root/cpa-manager-plus/compose.yaml
sudo install -m 600 /root/portal-restore-review/files/upstream/.env /root/cpa-manager-plus/.env
# 按清单建立其余目标父目录、批准的数据卷，再按上面的策略安装示例配置宿主机任务。
```

## 验证与保留

1. 预检来源、策略和磁盘空间。SQLite 快照应计入已提交的 WAL，预检另留 128 MiB 余量。离线 CPR 导出、隔离校验和恢复回退可能还需额外空间。
2. 生成快照、执行数据库检查并写入文件 SHA256 清单。对快照进行 gzip 压缩和分帧 AES-256-GCM 加密。本地重新解密、解压和验证。单个加密附件须小于 2 GiB，解压总量上限 8 GiB，最多 10000 个文件。
3. 确认私有仓库，上传草稿并通过独立连接重新下载整个附件。核对大小和 SHA256 后才发布。下载校验超时或失败时，请保留上次成功备份。
4. 按保留份数清理本安装标识对应的成功 Release 和标签。不会清理其他实例、旧格式发布或失败恢复留下的本地回退目录。

`status.json` 通过 `phase`、`stage_duration_ms` 和 `total_duration_ms` 记录进度。重点区分 `snapshot`、`compress_encrypt`、`local_verify`、`upload` 和 `download_verify`。页面上的上次成功链接与本次尝试结果分别更新。

上传附件超时、响应不完整或收到 HTTP 408、5xx 时，后台按本次 Release ID 查询草稿。立即核对一次，若附件尚未就绪，再依次等待 2、5、8 秒核对。后台不会重复提交上传请求。草稿标识、标签、说明及唯一附件须与本次备份相符，核对大小和 GitHub 提供的摘要后，仍会完整下载并对照本地 SHA256。无法确认时保留旧备份，页面显示上传阶段的错误。

下载校验总时限为 10 分钟。临时网络错误最多尝试 3 次，每次重新请求附件地址。后续尝试使用 HTTP/1.1。权限、证书和摘要错误不能跳过。排查日志时不要公开令牌、签名下载地址和解密内容。

## 恢复事务

加密包认证、清单 SHA256、SQLite 结构及有效管理员检查通过后，先将候选文件暂存到目标所在文件系统。停止服务后生成一致性回退副本，再替换数据库及所选模式的其他文件。重建时 `auths` 整目录替换，不与旧授权文件合并。切换或健康检查失败时尝试恢复原文件及原镜像版本。回退失败保留事务记录，不把任务标为成功。

普通门户恢复与重建都会还原门户数据库和备份设置。仅恢复 CPR 时，回退范围限于相应的 CPR 数据与凭据。备份和恢复共享运行锁。若遇异常退出，请先确认宿主机任务状态，再检查 `runner.lock`、`.manager-backup-paused` 和 `.database-restore-transaction`。禁止在事务未完成时手动删除工作目录。

相关实现见 [运行任务](../../internal/backup/runner.go)、[恢复事务](../../internal/backup/portal_restore.go)、[CPR 快照](../../internal/backup/cpr.go) 和 [CPR 离线采集](../../internal/backup/cpr_offline.go)。
