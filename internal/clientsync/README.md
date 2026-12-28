# 将门户模型同步到 Codex

[返回首页](../../README.md) · [模型和后端设置](../../ops/relay.md) · [AGY 接入](../../ops/agy/README.md)

`Sync-Codex.bat` 把管理员选定的模型、默认模型、思考强度和 API 地址写入当前 Windows 用户的 Codex 配置。下载文件不含用户 Key。请先领取门户 Key，或准备沿用本机已有的有效 Key。

## 用户操作

1. 从自己的门户下载 `Sync-Codex.bat`。无需单独下载 PowerShell 文件。
2. 完全退出 Codex，双击运行脚本。核对预览中的门户地址、模型和目标目录。
3. 已有有效 Key 时默认沿用。需要更换时输入 `y` 并按提示输入新 Key。最后确认处按回车备份并应用，输入 `n` 取消。
4. 重新打开 Codex 并新建聊天，检查默认模型和可选档位。旧聊天可以继续使用此前手动指定的选择。

脚本优先使用 `-CodexHome` 指定的目录，然后是 `CODEX_HOME`，最后是 `%USERPROFILE%\.codex`。有多个实例时，可以先预览再应用。

```powershell
# 指定目标目录，只预览
.\Sync-Codex.bat -CodexHome "C:\Codex Instance\.codex"

# 应用到同一个目录
.\Sync-Codex.bat -CodexHome "C:\Codex Instance\.codex" -Apply

# 在默认目录应用，同时更换 Key
.\Sync-Codex.bat -UpdateApiKey -Apply
```

无参数运行会进入交互确认。带参数运行时，未指定 `-Interactive` 或 `-Apply` 则只预览。`-Apply` 不会跳过缺失 Key 时的输入步骤。请从可信的门户下载并确认目标 API 地址后再使用现有凭据。

## 脚本改动哪些文件

| 文件 | 操作 |
| --- | --- |
| `config.toml` | 写入根级 `model`、`model_provider`、`model_catalog_json` 和需要的 `model_reasoning_effort`，更新 `model_providers.cliproxy_portal` |
| `portal-models.json` | 生成模型目录，默认模型排在首位，每个模型分别保存支持档位和默认值 |
| `models_cache.json` | 只读取匹配模型的本机元数据 |
| `auth.json` | 只读取可用的 `OPENAI_API_KEY`。不会拿 OAuth 登录令牌充当 API Key |
| `.portal-sync-*.bak` 后缀的副本 | 应用时为已有目标文件创建，可能包含旧连接凭据 |

根级 `profile` 选择会移除，已有的 profile 表和其他供应商表保留。项目配置、显式启动参数和组织策略仍可能覆盖用户默认值。脚本不会结束 Codex 进程或改写聊天记录。

### Key 从哪里来

查找顺序为当前活动连接（含根级 profile）、已有门户连接、`auth.json` 的 `OPENAI_API_KEY`。连接可使用 `experimental_bearer_token` 或指向现有环境变量的 `env_key`。脚本会检查进程、用户和系统环境。

若 `env_key` 对应的环境变量有效，脚本可沿用该引用。手动输入的 Key 会以明文写入门户连接的 `experimental_bearer_token`。脚本限制配置及备份的文件访问权限。请把这些文件视作凭据保管，勿上传到工单或提交到仓库。

### 如何撤销本次同步

退出 Codex，按同一次同步的时间及随机标识找到两个目标文件的备份，分别恢复 `config.toml` 和 `portal-models.json`。如果 `portal-models.json` 是这次新建的，恢复旧配置并确认它不再引用该文件后，即可移除该文件。

脚本会检查目标文件是否被其他进程改动，再准备两个文件并逐个原子替换。中途失败会尝试还原本次已替换的文件。若检测到外部改写，会保留备份并提示手工核对。多行 TOML 字符串、目标内联表或复杂自有 provider 子表可能导致脚本在写入前停止。

## 管理员操作

在「上游管理 → 客户端模型同步 → 配置模型与思考强度」勾选模型，指定一项为默认模型，再为每个模型设置默认思考强度。保存后立即可以读取。保存只更新门户设置，用户需要重新运行同步脚本才能更新本机。

### 区分支持档位、默认值与上限

| 设置 | 行为 |
| --- | --- |
| 支持档位 | 按门户下发的 `supported_reasoning_levels` 生成。不会从本地目录、默认值或预算区间推测 |
| 沿用模型默认 | 保留本机已有的 `model_reasoning_effort` 和模型原生默认档位。若模型目录缺少默认值，脚本只用 CPR 提供的原生值补齐，不会根据可选档位猜测或降级 |
| 指定默认档位 | 将门户指定的档位写入对应模型的目录。默认模型还会更新 `config.toml` 的根级思考强度 |
| CPR 上限 | 门户按策略过滤可选档位，并限制管理员明确指定的默认值。保留的本机强度即使超过上限也不会被脚本改写，实际请求由网关执行上限 |

CPR 模式下原默认模型被过滤时，门户选用剩余列表的第一项。若无可发布模型，接口返回 404。切回 CPA 后重新按原始设置生成。实际网关请求仍受[模型策略](../../ops/relay.md#模型别名与思考强度)约束。

门户复用完整模型目录缓存。OAuth 别名、兼容 API 别名和配置前缀可继承来源模型的声明。兼容上游的目录支持读取 `effort.supported_levels`、`thinking.levels` 和 `supported_reasoning_levels`。读取目录不会调用模型生成内容。需要马上重新读取时，在「上游管理」点击「刷新配置」。

### 接口和访问范围

| 请求 | 用途 |
| --- | --- |
| `GET /downloads/codex-sync.bat` | 公开下载内置站点地址和脚本的批处理文件 |
| `GET /downloads/codex-sync.ps1` | 保留 PowerShell 下载入口 |
| `GET /api/client-model-config` | 公开的模型和默认值，使用当前 `CPA_API_BASE_URL`。每 IP 每分钟最多 60 次，响应设为 `no-store` |
| `GET /admin/upstreams/client-models/catalog` | 管理员编辑用的完整目录，包含停用和暂不可用项。缓存通常为 1 小时 |
| `POST /admin/upstreams/client-models` | 管理员保存，校验 CSRF 和版本。版本冲突返回 409，重新加载后再提交 |

公开接口无需门户账号，不能用它领取或导出用户 Key。管理员选择的模型名会公开。模型调用仍需有效的 Key。门户数据库备份包含选定的模型、默认值和修订号，本地文件和 Key 由用户自行保管。

## 故障排查

| 现象 | 处理 |
| --- | --- |
| 运行后还是原模型 | 检查 `CODEX_HOME`、启动参数和项目配置。关闭所有 Codex 进程，重新启动并新建聊天 |
| 缺少默认档位或校验失败 | 管理员刷新上游配置，核对上游实际声明和 CPR 上限，再保存并重新同步 |
| 脚本提示配置已变化 | 退出其他配置管理工具，核对备份后重试 |
| 新模型的上下文窗口与预期不同 | 精确匹配时保留本机元数据。没有匹配时生成保守配置，默认窗口为 500,000 tokens。窗口字段无法扩大上游实际容量 |
| AGY 工具或图片能力未更新 | 下载新版脚本重新同步，检查模型是否实际支持输入类型和相应工具 |

生成目录时保留已有 `base_instructions`，必要时从指令模板补齐。旧脚本生成且标有 `portal_sync_fallback=true` 的 128,000 窗口会更新为 500,000。缺少输入类型声明时补入文字和图片。服务端与本机都不应靠这些默认字段推断真实额度或能力。

[批处理模板](Sync-Codex.bat)由[下载生成器](script.go)嵌入站点地址和 [PowerShell 源码](Sync-Codex.ps1)。双击版使用 Windows PowerShell 5.1，在独立临时目录中检查并执行脚本，退出时清理。开发时可用 Windows PowerShell 5.1 或 PowerShell 7 直接运行源码，并传入 `-PortalUrl https://portal.example.com -Interactive`。
