# Docker 部署与升级

[返回首页](../README.md) · [后端切换](relay.md) · [资源监测](resources/README.md) · [备份与恢复](backup/README.md)

本指南按 Linux x86_64、Bash、Docker Compose、systemd 和 cgroup v2 编写。命令从项目根目录执行。首次部署从已有 CPA / CPAMP 环境开始。仓库中的 Compose 文件只创建门户服务，其他后端需单独部署。

## 1. 选择部署方式

| 方式 | 基础文件 | 程序 | 数据目录 |
| --- | --- | --- | --- |
| 预编译，本文采用 | [compose.prebuilt.yaml](../compose.prebuilt.yaml) | 挂载 `./dist/portal-linux-amd64`，运行镜像由 [Dockerfile.runtime](agy/Dockerfile.runtime) 构建 | 宿主机 `./data` |
| Docker 内编译 | [compose.yaml](../compose.yaml) | [Dockerfile](../Dockerfile) 在构建阶段编译 | Docker 命名卷 `portal-data` |

两种方式的容器都以 `10001:10001` 运行。切换基础文件前，先核对数据库和备份状态目录所在的挂载。挂载变更可能使门户打开一个空数据库。

标准备份安装器使用 `/root/cliproxy-portal` 和预编译版本。使用其他路径、架构或命名卷时请核对[宿主机任务和恢复策略](backup/README.md)。

## 2. 获取程序

全新部署执行以下命令。已有安装直接看[升级与验证](#升级与验证)。

```bash
git clone https://github.com/lly778/CLIProxy-Portal.git cliproxy-portal
cd cliproxy-portal
cp -n .env.example .env
mkdir -p dist data secrets
chmod 700 secrets
```

使用预编译方式时，需要 Go 1.24 或更高版本。编译可在另一台机器上进行。

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w" -o dist/portal-linux-amd64 ./cmd/portal
```

ARM64 改用 `GOARCH=arm64`，输出到 `dist/portal-linux-arm64`，并在 `.env` 设置 `PORTAL_BINARY=portal-linux-arm64`。Docker 内编译方式跳过这一步。

## 3. 确定四个地址

| 变量 | 谁访问 | 示例 |
| --- | --- | --- |
| `PORTAL_EXTERNAL_URL` | 浏览器与同步脚本访问门户 | `https://portal.example.com` |
| `CPA_API_BASE_URL` | 用户的模型客户端，切到 CPR 后也沿用这个变量 | `https://api.example.com`，不带末尾 `/v1` |
| `CPAMP_BASE_URL` | 门户访问管理接口 | `http://host.docker.internal:18317` |
| `CPA_UPSTREAM_URL` | 网关访问 CPA 的内部服务 | `http://cli-proxy-api:8317` |

编辑 [`.env` 示例](../.env.example)的本地副本。公网入口使用 HTTPS。门户公开地址和模型地址可由反向代理分别转发到宿主机的 `18080` 和 `8317`。启用网关前，先核对原 CPA 的端口映射，避免两个服务同时占用宿主机 `8317`。

容器内的 `localhost` 指向容器自身。网关上游要填内部服务地址，避免把请求再次发回门户。`.env` 仅替换 Compose 显式引用的变量。配置未出现在 Compose 中时，应在自有覆盖文件的 `environment` 中添加。用 `docker compose config` 检查最终合并结果，分享输出前请脱敏。

## 4. 准备密钥和资源组

以下命令仅用于首次初始化。已有安装必须保留原 `portal_app_secret`，会话和加密交互记录依赖它。`cpamp_admin_key` 使用 CPAMP 管理员 Key，用户调用模型的 Key 另由门户发放。

```bash
(
  set -euC
  umask 077
  openssl rand -hex 32 > secrets/portal_app_secret
  read -r -s -p "输入 CPAMP 管理员 Key " portal_cpamp_key
  printf '\n'
  test -n "$portal_cpamp_key"
  printf '%s' "$portal_cpamp_key" > secrets/cpamp_admin_key
)
sudo chown 10001:10001 data secrets/portal_app_secret secrets/cpamp_admin_key
sudo chmod 600 secrets/portal_app_secret secrets/cpamp_admin_key
```

默认 Compose 使用 [cliproxy.slice](cliproxy.slice)。在使用 systemd cgroup 驱动的主机上安装它。

```bash
sudo install -m 644 ops/cliproxy.slice /etc/systemd/system/cliproxy.slice
sudo systemctl daemon-reload
sudo systemctl enable --now cliproxy.slice
```

该步骤创建资源组。要统计其他容器，还要让它们加入同一组。非 systemd 主机需调整 `cgroup_parent` 和只读挂载。详见[资源保护与监测](resources/README.md)。

## 5. 组合并启动服务

下文使用 Bash 数组保存整套 Compose 参数。在同一终端中先选择基础文件，再按需追加覆盖文件，后续启动、创建管理员和升级都复用同一组参数。

```bash
portal=(docker compose -f compose.prebuilt.yaml)
# Docker 内编译时改用下一行
# portal=(docker compose -f compose.yaml)
```

| 可选文件 | 启用条件 |
| --- | --- |
| [compose.gateway.yaml](../compose.gateway.yaml) | 默认加入外部网络 `cpamp_default`，将宿主机 `8317` 转到网关 `18318`，设置内部地址 `http://cli-proxy-api:8317` |
| [compose.relay.yaml](../compose.relay.yaml) | 需要网关、CPR 管理地址和 `secrets/cpr_admin_key`。先完成 [CPR 准备工作](relay.md#启用切换入口) |
| [compose.agy.yaml](../compose.agy.yaml) | 需要网关、CLI、持久化目录和内部密钥。先完成 [AGY 安装](agy/README.md) |

只需要门户管理功能时，跳过下一段。启用网关时先确认网络名称与上游服务名。自定义覆盖文件放在最后，以便覆盖示例默认值。

```bash
docker network inspect cpamp_default >/dev/null
portal+=(-f compose.gateway.yaml)
# 完成相应准备工作后再添加
# portal+=(-f compose.relay.yaml)
# portal+=(-f compose.agy.yaml)
```

启动并查看结果。

```bash
"${portal[@]}" config --quiet
"${portal[@]}" up -d --build
"${portal[@]}" ps
curl -fsS http://127.0.0.1:18080/healthz
# 仅启用网关且使用默认映射时执行
# curl -fsS http://127.0.0.1:8317/healthz
```

健康接口验证进程可达。实际模型链路还需要账号、可用模型和有效的用户 Key。

## 6. 创建首位管理员

替换示例手机号和姓名。管理员密码至少 14 个字符，普通用户密码至少 10 个字符，均不能包含完整手机号。下面使用临时文件传入密码，命令退出后删除该文件。

```bash
(
  set -eu
  password_file=$(mktemp "$PWD/secrets/initial-admin.XXXXXXXX")
  trap 'sudo rm -f -- "$password_file"' EXIT
  read -r -s -p "输入初始管理员密码 " admin_password
  printf '\n'
  printf '%s' "$admin_password" > "$password_file"
  unset admin_password
  sudo chown 10001:10001 "$password_file"
  "${portal[@]}" run --rm --no-deps \
    -v "$password_file:/run/secrets/initial_admin_password:ro" \
    cliproxy-portal create-admin \
    --phone 13800138000 --name 系统管理员 \
    --password-file /run/secrets/initial_admin_password
)
```

打开 `/login` 登录。依次检查 `/admin/system` 和 `/admin/upstreams`，确认网关、当前上游、Key 对账以及模型列表。需要备份时单独安装[备份后台](backup/README.md)。

## 升级与验证

1. 记录当前部署版本、完整 Compose 参数和挂载。确认备份可用，保存需要回退的旧程序。避开备份和正在处理的模型请求。
2. 使用新源码编译。预编译方式先写入同目录的新文件，再替换文件名并重建门户容器。直接重写运行中的二进制可能失败，单独重启旧容器也可能继续使用原挂载。
3. 对照仓库更新宿主机采集脚本和 systemd 单元。门户镜像更新不会自动替换宿主机文件。
4. 验证健康接口、后端选择、Key 状态和样本用量。变更涉及数据库迁移时，回退前核对旧程序与数据库的兼容性。

以下示例假设已切换到目标版本源码，`portal` 数组与线上部署一致，使用 Linux amd64 预编译程序。

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w" -o dist/portal-linux-amd64.next ./cmd/portal &&
  mv -f dist/portal-linux-amd64.next dist/portal-linux-amd64 &&
  "${portal[@]}" up -d --build --no-deps --force-recreate cliproxy-portal
"${portal[@]}" ps
"${portal[@]}" logs --tail 50 cliproxy-portal
```

## 常用配置速查

程序默认值见 [config.go](../internal/config/config.go)，CPR 的启动条件见 [main.go](../cmd/portal/main.go)。Compose 中的显式值优先生效。

| 配置 | 默认值或用途 |
| --- | --- |
| `PORTAL_LISTEN_ADDR` / `PORTAL_DATABASE_PATH` | `:18080` / `/data/portal.db` |
| `PORTAL_APP_SECRET_FILE` / `CPAMP_ADMIN_KEY_FILE` | `/run/secrets/portal_app_secret` / `/run/secrets/cpamp_admin_key` |
| `PORTAL_GATEWAY_LISTEN_ADDR` | 留空关闭网关。启用后必须有 `CPA_UPSTREAM_URL` |
| `PORTAL_RELAY_ENDPOINT` | 留空不加载 CPR。覆盖文件默认 `http://host.docker.internal:8080` |
| `PORTAL_GATEWAY_CAPTURE_DIR` | `/data/gateway-captures`，加密交互正文 |
| `PORTAL_TIME_ZONE` / `PORTAL_USAGE_CACHE_TTL` | `Asia/Shanghai` / `2m` |
| `PORTAL_RECONCILE_INTERVAL` / `PORTAL_PENDING_RETRY` / `CPAMP_TIMEOUT` | `5m` / `30s` / `15s`。两端之间待手动同步的 Key 另行处理 |
| `PORTAL_REGISTRATION_OPEN` | 初次建库时默认开放注册。已有数据库沿用保存的设置 |
| `PORTAL_TRUST_PROXY_HEADERS` | 默认关闭。仅在转发头由受控反向代理重写时启用 |
| `PORTAL_HOST_METRICS_PATH` / `PORTAL_HOST_LOG_METRICS_PATH` | 可选宿主机监测文件 / 宿主机存储采集文件 |
| `PORTAL_BACKUP_STATE_DIR` | 默认位于门户数据库同级的 `backup` 目录，需与宿主机任务指向同一份数据 |
