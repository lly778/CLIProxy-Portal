# 可选的 CPR 后端

门户仍通过 CPA / CPAMP 管理 Key、对账和读取历史用量。选择 CPR 后，门户网关把支持的模型请求转发给 codex-proxy-rs，独立的 AGY 路由保持不变。直连 CPA 或 CPR 的调用不受门户开关控制。当前部署适用于单实例门户。

部署时在原有 Compose 文件后加上 `-f compose.relay.yaml`。默认地址为 `http://host.docker.internal:8080`，可通过 `PORTAL_RELAY_ENDPOINT` 覆盖。将 CPR 管理密钥放入仅门户运行用户可读的 `secrets/cpr_admin_key`。不要将管理接口公开到模型网关。

```sh
docker compose -f compose.prebuilt.yaml -f compose.gateway.yaml -f compose.agy.yaml -f compose.relay.yaml up -d --no-build
```

1. 在 CPR 管理页添加上游账号。门户的「上游管理」展示账号状态、额度和配置。首次部署默认使用 CPA / CPAMP。
2. 首次切换前，确认 CPR 中已配置现有的有效门户 Key。
3. 点击「切换到 CPR」。门户检查正常账号、所有有效门户 Key 及一个 Key 的模型列表。不会自动发送付费生成请求。成功后选择写入门户 SQLite 并立即生效。
4. 如需回退，点击「切回 CPA / CPAMP」。先切回再移除 Compose 覆盖文件。已选择 CPR 但缺少配置时门户会拒绝启动，以防意外改道。

配置 CPR 后，任一模式下新领取的 Key 都同时写入两端。撤销时先核对并删除 CPR 上的对应副本，再删除 CPA Key。CPR 不可用时撤销可能需要重试。切换至 CPR 后，在原有「配置模型与预设」弹窗中管理启停、别名、保留原名和思考强度上限。两端预设分开展示。模型别名写入 CPR，启停、隐藏原名和思考强度上限由门户网关执行，直连 CPR 不受门户规则限制。发布给客户端的档位和默认值按当前规则取上限，保留未超限的低档。切换后端不改写保存的共享配置。管理员仍可在模型预设中调整完整档位。模型测试结果按用户、后端和模型分别保存。

## 日志与用量

- 门户网关记录交付状态、耗时、客户端和可提取的文本交互。CPR 模式支持受控的 Gemini 原生模型目录、生成和计数路径。图片和向量请求只提取可读文本，图片文件和向量数组不写入交互记录。模型端点是否实际可用仍取决于上游提供商。
- 后台每分钟读取 CPR 原生用量，首次回看 29 天，此后按游标重叠查询。按 Key 和 CPR 请求 ID 关联，旧记录可按同一 Key 的响应 ID 核对。不会仅按时间或名称把两笔请求合并。未确认归属的记录单独保存，绑定恢复后再计入。
- 同名实际模型合并调用数和 Token，再计算成功率。交付失败可与上游成功同时存在。旧记录只有重叠的无用量请求时，仅补计缺失的 Token，可能重复的记录先留待核对。系统管理显示最近 24 小时的对账结果。仅存在于 CPR 的记录会标注来源，无法补建从未采集的对话。
- 失败记录展示实际 HTTP 状态。流式响应在 200 后中断时保留 200 并说明未完整返回。没有记录状态码时明确标注。CPAMP 暂时不可用时，页面保留门户已采集的 CPR 与 AGY 数据，并提示历史数据不完整。
- 只有成功请求缺少 Token 用量时，页面才提醒并显示缺失条数。失败、超时和取消的请求仍计入调用次数，其已上报的 Token 仍计入总量。已明确上报 0 Token 的请求不会触发提示。
- Key 对账报告 CPR 缺失、停用和额外启用的副本。只有曾经核实绑定、已在门户标记撤销、CPA 已不存在且摘要仍一致的 CPR 副本会自动停用。未托管的 Key 不会被自动修改。系统健康还会核对门户与 CPR 的模型别名，发现差异后请在上游管理确认配置。

## 存储与备份

标准 Docker 部署使用 `/root/codex-proxy-rs`。更新门户时同步更新 `ops/collect-host-log-metrics.py` 和 `ops/backup/cliproxy-portal-backup.service`，重新加载 systemd 并启动一次采集服务。系统管理的「CPR 数据库」卡片展示 PostgreSQL 和 Redis 的合计与分项占用。「其他存储」单列明细，其中「CPR 运行数据」包含运行文件、应用日志和 CPR 各容器的日志。采集文件包含字节数、时间与各容器的健康状态。门户另检查 CPR 的存活和就绪接口，检查不提交模型请求。

在默认宿主机恢复策略下，安装 CPR 后，手动及定时加密备份均包含 PostgreSQL 逻辑快照、Redis RDB、身份密钥、应用配置、门户管理凭据和部署模板。两个数据库分别在线采集，采集时间可能略有差异。文件日志、临时备份目录不打包。读不到必要数据或隔离恢复验证失败时，任务会报错并停止上传。

可在宿主机执行下列命令检查快照以及隔离恢复，线上容器保持运行，不上传备份。

```sh
/root/cliproxy-portal/dist/portal-linux-amd64 backup check-cpr --restore-config /etc/cliproxy-portal-backup/restore.json
```

仅恢复 CPR 时，门户和 CPR 短暂停服，门户数据库、CPA 和 CPAMP 数据不变。需要已有与备份匹配的 CPR 容器、Compose 模板和数据库连接配置。完成后请在「系统健康」核对 Key 和模型映射。

完整恢复会同时还原包中的 CPR 数据。不含 CPR 数据的旧包不会改动原 CPR，也不能单独恢复 CPR。已安装门户并通过 `backup install-host` 启用标准重建策略的新机，可在没有 CPR 时选择「重建并恢复」。当前支持已批准的 CPR 3.69.0 部署模板和固定摘要的应用、PostgreSQL 18 与 Redis 8 镜像。存在残留数据、冲突容器、未批准的模板或服务配置时拒绝重建。恢复后沿用标准部署的 8080 端口，需按原策略限制管理端访问。

可在已有 CPR 的源机执行下列命令验证新机模板和数据卷。验证在无网络的临时容器中导入 PostgreSQL 并从 RDB 重建 Redis AOF，生产服务保持运行。该命令不会启动第二套对外服务。

```sh
/root/cliproxy-portal/dist/portal-linux-amd64 backup check-cpr --bootstrap --restore-config /etc/cliproxy-portal-backup/restore.json
```

正式恢复会先校验候选数据，停服后保留回退副本。服务及管理接口检查失败时自动回退。新机回退只清理本次恢复事务创建并验证过归属的 CPR 容器。
