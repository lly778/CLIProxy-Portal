# 可选的 CPR 后端

门户仍通过 CPA / CPAMP 管理 Key、对账和读取历史用量。选择 CPR 后，门户网关把支持的模型请求转发给 codex-proxy-rs，独立的 AGY 路由保持不变。直连 CPA 或 CPR 的调用不受门户开关控制。当前部署适用于单实例门户。

部署时在原有 Compose 文件后加上 `-f compose.relay.yaml`。默认地址为 `http://host.docker.internal:8080`，可通过 `PORTAL_RELAY_ENDPOINT` 覆盖。将 CPR 管理密钥放入仅门户运行用户可读的 `secrets/cpr_admin_key`。不要将管理接口公开到模型网关。

```sh
docker compose -f compose.prebuilt.yaml -f compose.gateway.yaml -f compose.agy.yaml -f compose.relay.yaml up -d --no-build
```

1. 在 CPR 管理页添加上游账号。门户的「上游管理」展示账号状态、额度、Key 数量和配置。首次部署默认使用 CPA / CPAMP。
2. 按需点击「同步缺失的 Key 到 CPR」。此操作会复制门户有效 Key，不会自动启用已停用的 Key，也不会删除额外 Key。部分完成时可重试。
3. 点击「切换到 CPR」。门户检查正常账号、所有有效门户 Key 及一个 Key 的模型列表。不会自动发送付费生成请求。成功后选择写入门户 SQLite 并立即生效。
4. 如需回退，点击「切回 CPA / CPAMP」。先切回再移除 Compose 覆盖文件。已选择 CPR 但缺少配置时门户会拒绝启动，以防意外改道。

配置 CPR 后，任一模式下新领取的 Key 都同时写入两端。撤销时先核对并删除 CPR 上的对应副本，再删除 CPA Key。CPR 不可用时撤销可能需要重试。切换至 CPR 后，在原有「配置模型与预设」弹窗中管理启停、别名、保留原名和思考强度上限。两端预设分开展示。模型别名写入 CPR，启停、隐藏原名和思考强度上限由门户网关执行，直连 CPR 不受门户规则限制。默认思考强度沿用客户端模型同步设置。
