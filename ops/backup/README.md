# 备份与恢复

[部署门户](../deployment.md) · [双后端运行](../relay.md) · [备份文件与自定义部署](reference.md)

管理员在 **系统管理 → 存储占用** 中提交备份和恢复请求。宿主机的 systemd 任务负责读取文件、生成快照、加密、上传和恢复。门户容器无需挂载 Docker socket。

**恢复前先确认三件事**。找到对应的 `backup.cbackup`、保存到服务器之外的恢复密钥，以及与目标主机匹配的恢复策略。三种页面恢复都会短暂停止门户，请安排维护窗口。只需检查文件时使用[离线解包](#离线解包)。

## 选择恢复范围

| 页面选项 | 会覆盖什么 | 保留什么 |
| --- | --- | --- |
| 恢复 | 门户 SQLite 和备份设置。包括用户、Key 元数据、当前后端选择、客户端模型配置、预设、审计及本地用量 | 上游服务、原始 Key、上游账号和现有门户应用密钥 |
| 仅恢复 CPR | CPR PostgreSQL、Redis、运行身份、应用配置和门户连接 CPR 的管理密钥。需要标准宿主机部署及包含 CPR 的备份 | 门户 SQLite、备份设置和 CPA / CPAMP 数据 |
| 重建并恢复 | 门户数据库及备份设置、CPA / CPAMP 数据和配套凭据，以及包内包含的 CPR、AGY 和宿主机配套配置 | 不含 CPR 的旧包不会替换已有 CPR。在线恢复保留当前门户应用密钥和本机安装标识 |

普通恢复和完整重建会清理恢复数据库里的旧登录会话、重置码和待执行同步任务。管理员需要重新登录。只恢复一端后，先检查 Key、路由和模型映射，再决定是否同步，避免将不同时间点的配置直接混用。

## 首次配置备份

### 1. 安装宿主机任务

标准部署使用 Linux、systemd 和 Docker Compose，门户程序位于 `/root/cliproxy-portal/dist/portal-linux-amd64`。已有自定义部署请先看[部署策略](reference.md#自定义部署)。

```bash
sudo /root/cliproxy-portal/dist/portal-linux-amd64 backup install-host
sudo systemctl is-active cliproxy-portal-backup.timer
sudo systemctl is-active cliproxy-portal-log-metrics.timer
```

安装器检查 Docker 和 Compose，准备目录、策略、采集器、资源组和定时器。缺少 Python 3 时会尝试通过 apt 安装。已有数据库、备份计划、策略和凭据会保留。安装本身不会立即生成备份。升级后台程序后，重新执行安装命令以同步宿主机任务。

### 2. 保存仓库和恢复密钥

1. 准备专用的 GitHub 私有仓库，完成首次提交。使用仅可读写该仓库内容的令牌。
2. 打开「备份 → 备份设置」，填写 `owner/repo` 和访问令牌。修改已有设置时，令牌留空可沿用已有值。
3. 通过管理员密码验证后下载恢复密钥，将它保存在另一台设备或独立的密钥保管位置。确认可取回后，勾选已另存并保存设置。
4. 选择每周执行的星期和北京时间。首次默认周一 03:00，保留 3 份。保留份数通过[宿主机命令](#命令行管理备份设置)调整。

恢复密钥与 `portal_app_secret` 用途不同。`recovery.key` 不会打进备份包，重新下载沿用已有密钥。启用定时备份时，如果本周计划时间已过且尚未执行，下次检查可能补执行。

### 3. 验证首份备份

点击「备份」并验证管理员密码。宿主机定时器约每分钟检查一次计划和队列，空闲检查成功不代表已生成新备份。

在页面核对上次成功时间、附件大小和下载校验结果，再到专用仓库确认 Release 中的 `backup.cbackup`。只有本地解密验证和远端重新下载校验都通过后才正式发布。未验证成功的草稿不会触发旧备份清理。

```bash
sudo systemctl status cliproxy-portal-backup.timer --no-pager
sudo journalctl -u cliproxy-portal-backup.service --since today --no-pager
```

## 停用某个后端后还能备份吗

可以。**备份范围由宿主机策略和已安装组件决定，不随当前流量切换。** 使用 `docker stop` 停用后，保留容器、镜像、卷、配置和密钥。采集期间不要改变容器状态。

| 组件 | 快照行为 |
| --- | --- |
| 门户 | SQLite 使用 `VACUUM INTO` 生成一致性快照，含已提交的 WAL 数据。普通备份不停止门户 |
| CPA / CPAMP | CPA 配置、授权文件、管理凭据、CPAMP `usage.sqlite` 和配套 `data.key` 一并保存。运行中的 CPAMP 在取快照时短暂停止，随后恢复并检查健康。原本已停用的 CPAMP 保持停用 |
| CPR | 标准部署下自动收集 PostgreSQL 逻辑快照、Redis RDB、身份密钥、配置和部署模板。在线时分别导出，两个快照时间可能略有差别 |
| 已停止的 CPR 数据库 | 逐个复制数据目录，用本机相同镜像在隔离容器中导出。Redis 校验并回放 AOF。原容器保持停止，需要额外预留最大单个数据库目录的临时空间 |
| AGY | 保存已配置的登录态、内部密钥及必要的安装和资源设置。恢复后视 Google 授权状态决定是否重新登录 |

离线数据库资料不全、采集期间被启动或隔离恢复验证失败时，本次备份会报错。正式恢复会启动并验证恢复后的相关服务，恢复后应重新确认需要保持停用的容器。

**不在备份中的内容**包括独立交互正文、普通日志、CPAMP `usage-archives`、AGY 会话和生成图片、用户电脑上的 Codex 配置、门户二进制和 Docker 镜像。若 CPAMP 数据库仍引用外部归档，重建可能在停服前被拒绝。请保留并核对配套归档。

## 恢复前检查

在目标主机执行适合本次恢复范围的命令。`check-restore` 检查部署策略及目标路径，不下载镜像、不创建卷、不替换数据。实际恢复时仍会验证上传的备份。

```bash
portal_bin=/root/cliproxy-portal/dist/portal-linux-amd64
policy=/etc/cliproxy-portal-backup/restore.json

sudo "$portal_bin" backup check-restore --restore-config "$policy" --mode replace-portal-database
# 以下两项按实际部署和目标模式选择
sudo "$portal_bin" backup check-restore --restore-config "$policy" --mode restore-cpr
sudo "$portal_bin" backup check-restore --restore-config "$policy" --mode rebuild-and-restore
```

在**已安装 CPR 的源机**上，还可以单独验证数据库导出和隔离恢复。该操作会用到临时磁盘和 Docker 资源，不上传备份，不停止生产服务。

```bash
sudo "$portal_bin" backup check-cpr --restore-config "$policy"
# 计划在标准新机重建 CPR 时，额外验证内置模板和固定数据库镜像
sudo "$portal_bin" backup check-cpr --bootstrap --restore-config "$policy"
```

## 执行恢复

1. 先确认没有备份或恢复任务在运行，并保留当前系统可用的回退资料。核对目标主机容量和本机部署策略。
2. 登录「系统管理 → 恢复」，选择范围并勾选覆盖确认。上传加密包，验证管理员密码。新机可提供独立保管的恢复密钥。
3. 等待程序校验文件、数据库、目标、镜像和可用空间。通过后会暂存数据、停止相关服务、创建回退副本、替换数据并执行健康检查。
4. 门户停止时页面可能暂时无法刷新。恢复后检查任务结果、管理员登录、当前接入后端、模型映射、Key、历史统计和下一次定时备份。确认业务正常后，再按保留计划处理回退副本。

普通恢复沿用目标主机的已有凭据。本机缺少恢复密钥时，成功解密的密钥可随本次事务补存。已有密钥损坏时程序拒绝自动替换。完整重建将配套凭据和本次恢复密钥一起恢复，仓库与凭据匹配后再检查自动备份开关。

### 迁移到新服务器

先安装 Docker、Compose 和可登录的门户，再运行 `backup install-host`。标准新机在「重建并恢复」中使用已批准的模板和固定镜像摘要。只剩备份文件时，可先离线解包检查原部署资料。

- CPA / CPAMP 必须同时存在或同时缺失。只剩一个容器时，先检查原部署和数据卷。
- 包内含 CPR 且目标尚未安装 CPR 时，只有符合内置引导策略的标准部署才能自动重建。当前模板对应 CPR 3.69.0、PostgreSQL 18 和 Redis 8。存在冲突容器、残留数据或模板差异时需先处理。已有 CPR 时核对挂载和凭据。
- AGY 使用外部 CLI。恢复流程按批准的定义准备程序和挂载，旧会话不会自动重放。DNS、防火墙及云端隧道域名路由需另行核对。

### 离线解包

`backup restore` 命令只解密、校验并提取文件。输出目录必须是新目录。解包内容可能含用户数据、原始 API Key 和访问凭据，使用受限目录，完成后妥善保管或清理。

```bash
sudo install -d -m 700 /root/portal-restore-review
sudo /root/cliproxy-portal/dist/portal-linux-amd64 backup restore \
  --file /root/backup.cbackup \
  --key-file /root/portal-recovery.key \
  --output /root/portal-restore-review/files
```

## 命令行管理备份设置

以下是页面之外的可选入口。导出目标必须是共享状态目录以外的新文件。先将导出的恢复密钥另存到服务器之外，确认可用后才使用 `--key-saved`。令牌文件只允许任务执行者读取。

```bash
sudo /root/cliproxy-portal/dist/portal-linux-amd64 backup key \
  --state-dir /root/cliproxy-portal/data/backup \
  --output /root/portal-recovery-export.key
```

```bash
sudo /root/cliproxy-portal/dist/portal-linux-amd64 backup configure \
  --state-dir /root/cliproxy-portal/data/backup \
  --repository owner/private-backups \
  --token-file /root/private-backup-token \
  --weekday 1 --hour 3 --minute 0 --retain 3 --enabled=true --key-saved
```

`--weekday` 取 0 到 6，0 代表星期日。更新设置时可省略 `--token-file` 以沿用已有令牌。

## 失败排查

| 现象 | 检查项 |
| --- | --- |
| 点了备份后一直等待 | 定时器、`heartbeat.json`、共享状态目录权限及宿主机日志 |
| 未收到上传确认 | 后台会自动核对本次草稿的附件。等待核对结束，避免重复发起备份。若仍失败，请检查 GitHub 连接和草稿状态 |
| 下载校验失败 | 核对网络、仓库权限和文件摘要。不要把草稿当作成功备份 |
| 找不到 CPR 快照 | 确认是标准部署、备份时间和 `upstream/cpr/` 内容。缺少该目录的包无法单独恢复 CPR |
| 主机拒绝重建 | 检查批准模板摘要、Compose 服务归属、卷、镜像摘要和残留容器 |
| 停服后验证失败 | 查看 `restore-status.json` 和回退结果。回退副本保存在 root 私有的 `restore-rollback-…` 目录中 |
| 进程异常退出 | 先核实任务和文件锁。保留 `.database-restore-transaction`、`.manager-backup-paused` 和回退目录，让后续任务按记录恢复。不要直接删除活动锁 |

更多细节见[文件清单、授权策略和校验流程](reference.md)。
