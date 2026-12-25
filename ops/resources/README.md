# 资源保护与监测

[部署门户](../deployment.md) · [切换后端](../relay.md) · [备份与恢复](../backup/README.md)

从 **系统管理 → 资源保护 → 设置** 修改策略。新安装默认使用观察模式，实际生效值以当前页面为准。策略保存在门户数据库中，管理员保存后立即生效。过期页面不能覆盖较新的设置。

## 并发在哪里限制

| 层次 | 统计对象 | 达到上限后 |
| --- | --- | --- |
| 门户全局并发 | 经过门户网关的受保护请求，包括转发给 CPA、CPR 和 AGY 的请求 | 保护模式拒绝新的超额请求 |
| 门户每用户并发 | 同一门户用户的请求合并计数，未归属的 Key 共用一个额度 | 仅该用户或共享组的新请求受限 |
| CPR 账号和密钥 | CPR 内部的上游账号并发以及账号、密钥等待队列 | 按 CPR 设置等待、超时或返回错误 |
| AGY 常驻对话 | 保留在内存中的 CLI 会话 | 优先转存已完成且空闲的会话，活动任务结束后再收拢 |

例如门户允许同一用户并发 5 笔，CPR 当前可用账号只能并发 3 笔。5 笔都可能被门户放行，其中 2 笔可能在 CPR 排队。排队期间门户请求还没结束，仍占用门户并发。直连上游不经过门户这层保护。

门户保护覆盖支持的推理路径、`/v1/`、`/v1beta/`、`/backend-api/` 下的相关 POST 和 WebSocket 升级。登录、管理页面及健康检查不占用模型并发。SSE 与 WebSocket 在请求或连接结束时释放名额。资源保护不按请求体大小拦截，协议转换、AGY 或其他上游仍可有独立限制。

## 设置与响应

| 项目 | 首次默认值 | 说明 |
| --- | --- | --- |
| 运行模式 | 观察 | 观察模式记录超限并放行，保护模式拒绝超限的新请求 |
| 全局最大并发 | 2 | 已经执行的请求继续处理 |
| 每用户最大并发 | 1 | 限制单个用户同时占用的请求数 |
| CPU | 90% | 整机使用率连续 15 秒达到或超过上限时触发 |
| 已用内存 | 768 MB | 达到或超过上限即触发。非零上限须比整机总内存至少少 64 MB |
| AGY 常驻对话 | 3 | 范围为 0 到 16，与上游账号并发分别设置 |

以上数值上限填 `0` 表示对应项目不限。内存使用十进制 MB，1 MB 为 1,000,000 字节。基础 Compose 不设单容器硬上限。启用 [AGY 覆盖文件](../../compose.agy.yaml)时，门户与 CLI 共用容器，默认上限为 1,024,000,000 字节，可通过 `PORTAL_CONTAINER_MEMORY` 调整。准入保护不能保证正在运行的请求不会耗尽内存。

- 并发超限可返回 HTTP 429。整机资源超限、指标不可用或交互记录积压可返回 HTTP 503。门户拦截会带 `Retry-After: 5`。
- 全局并发非零时，后台交互记录积压达到全局上限加 4 会触发保护。
- 「已拦截」和「观察放行」逐笔进入请求日志。保护事件只记录必要元数据。最近 7 天的保护统计读取持久化事件，独立于最近 100 条日志的显示范围。

## 什么时候恢复接收请求

| 预算 | 暂停条件 | 恢复阈值 |
| --- | --- | --- |
| 整机已用内存 | 合计用量达到或超过上限 | `max(内存上限 − max(32 MB, 内存上限 × 5%), 内存上限 × 50%)` |
| 整机 CPU | 整机使用率达到或超过上限，持续 15 秒 | `max(CPU 上限 − 15 个百分点, CPU 上限 × 50%)` |

暂停后，启用的两项预算都必须回落到各自恢复阈值或以下，并连续保持 10 秒，才恢复接收新请求。填 `0` 的项目不参与判断。任一项超过恢复阈值，或采样无效、采样间隔超过 10 秒，都会重新累计稳定时间。后台每 2 秒采样，恢复判断随采样更新，不要求已有任务全部结束。

例如内存上限 8192 MB、CPU 上限 90% 时，整机已用内存须不高于 7782.4 MB、整机 CPU 须不高于 75%，两者同时满足并持续 10 秒。即使只是内存触发暂停，也须满足 CPU 的恢复条件。

## 指标从哪里来

默认每 2 秒读取 Linux `/proc/stat` 和 `/proc/meminfo`。整机已用内存按 `MemTotal − MemAvailable` 计算，包括门户、上游数据库、Docker、隧道和其他进程。服务器是虚拟机时，默认看到的是该虚拟机的资源。

最近 60 分钟趋势按 10 秒分组，分别记录 CPU 和内存峰值。两个峰值可能发生在不同时间。页面每 15 秒刷新，隐藏时暂停。中断处留空。内存中最多保留 361 个时间段，每分钟和正常退出时持久化，异常退出可能少最后一分钟。Linux 和 ESXi 使用独立的历史序列。

### 可选的 systemd 资源组

整机准入判断不依赖 cgroup。默认门户 Compose 仍会加入 `cliproxy.slice` 并只读挂载父组，便于单独查看组内资源。

```sh
sudo install -m 644 ops/cliproxy.slice /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now cliproxy.slice
```

若希望 CPA / CPAMP 也计入同一组，在**上游的 Compose 项目**叠加 [compose.resources.yaml](../../compose.resources.yaml)。以下操作会重建并启动指定服务，请在需要它们在线时执行，保留原项目名、环境文件和其他覆盖文件。

```sh
docker compose -f /path/to/upstream/compose.yaml -f /path/to/portal/compose.resources.yaml up -d --no-deps --force-recreate cli-proxy-api cpa-manager-plus
```

用 `docker inspect --format '{{.HostConfig.CgroupParent}}' 容器名` 核对父组。自定义路径时同步更新 `PORTAL_RESOURCE_CGROUP_PARENT` 和 `PORTAL_RESOURCE_CGROUP_HOST_PATH`。该覆盖文件不修改 CPR 的容器配置。

## 存储卡片与采集器

门户通过 [宿主机采集脚本](../collect-host-log-metrics.py)读取文件大小和容器状态。标准安装运行 `backup install-host` 时已安装对应任务。仅更新采集器时，可在标准项目目录执行以下命令。

```bash
sudo install -m 644 ops/cliproxy-portal-log-metrics.service ops/cliproxy-portal-log-metrics.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now cliproxy-portal-log-metrics.timer
sudo systemctl start cliproxy-portal-log-metrics.service
```

核对 service 中的脚本和输出路径。默认写入 `/root/cliproxy-portal/data/host-log-metrics.json`，门户读取 `/data/host-log-metrics.json`。非标准部署可通过 `--cpa-log-dir`、`--cpamp-db`、`--cpr-dir` 和 `--agy-data-dir` 指定来源。

| 页面区域 | 统计内容 |
| --- | --- |
| 门户 SQLite | 门户主数据库、WAL 和 SHM |
| CPAMP SQLite | 优先读取管理接口。使用 CPR 且 CPAMP 已正常停止时，读取采集器报告的数据库文件大小 |
| CPR 数据库 | PostgreSQL 与 Redis 数据目录的合计和分项 |
| 其他存储 | 交互正文、AGY 数据、CPA 日志、容器日志、CPR 运行文件和日志。配置 CPR 后另列明细 |

未选用的后端干净退出后显示灰色「已停用」，已知的文件大小仍计入合计。当前后端停止、异常退出或健康检查失败仍需处理。采集文件超过 5 分钟或格式异常时，页面不能据此确认服务已停。缺失的字节数不会按零拼成完整合计。

## 可选的 ESXi 物理宿主机监测

需要按物理机负载控制网关时，部署 [ESXi 采集脚本](../collect-esxi-metrics.py) 和 [systemd 单元](cliproxy-esxi-metrics.service)。为 `/etc/cliproxy-esxi` 设置 0700 权限，配置文件 `esxi.json` 设置 0600 权限。使用只读监测账号，独立核实证书指纹。示例值均需替换。

```json
{"url":"https://esxi.example","username":"monitor","password":"replace-locally","certificate_sha256":"replace-with-verified-sha256"}
```

```bash
sudo install -m 644 ops/resources/cliproxy-esxi-metrics.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now cliproxy-esxi-metrics.service
```

设置 `PORTAL_HOST_METRICS_PATH=/data/esxi-metrics.json` 后按原 Compose 组合重建门户。采集服务通过 `LoadCredential` 获取凭据，门户只读取结果。每 5 秒轮询一次，底层指标可能更新得更慢。

- CPU 按 `overallCpuUsage / (cpuMhz × numCpuCores)` 换算。内存使用 `overallMemoryUsage`，剩余量按物理总内存减去已用内存。
- 卡片、趋势、预算上限和保护判断同步切换到物理机口径，切换后应重新核对保护阈值。
- 指标超过 15 秒未更新或数据无效时，保护模式暂停新请求，避免混用 Linux 和 ESXi 两套数值。
- 标准完整备份可包含已安装的 ESXi 采集凭据。迁移后核对目标、指纹、采集时间和权限。

参考 [Linux cgroup v2](https://docs.kernel.org/admin-guide/cgroup-v2.html) 和 [ESXi 宿主机快速统计字段](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.host.Summary.QuickStats.html)。
