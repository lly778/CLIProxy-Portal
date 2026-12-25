# 在 DSH 中使用 AGY 模型

[AGY 安装与授权](README.md) · [网关和模型配置](../relay.md) · [网络诊断](../portal-network-diagnostics.md)

DSH 通过 `llm-pi-ai` 的 `openai-responses` 接口连接门户网关。Google 授权保存在服务器上。DSH 只需门户用户的 API Key，文件和终端工具仍在客户端按本地权限执行。

## 修改前核对三项

1. 管理员已在门户授权 AGY 账号并启用目标模型。用户账号已经审批并持有有效 Key。
2. 拿到模型网关的 HTTPS 地址、完整模型 ID 和可用思考档位。真实名称通常以 `agy/` 开头。使用别名时按管理员保存的名称填写。
3. 在 DSH 凭据管理中配置 `PORTAL_API_KEY`。备份当前 profile 的 `cordis.patch.yml`，只在配置中引用凭据名称。

## 合并模型配置

下面用 `cpa` 作为 DSH 供应商标识。它只用于 DSH 本地引用，门户选择 CPR 后仍可沿用。已有该供应商时，把模型条目合并到原 `models` 数组，保留其他模型与凭据。替换示例地址和 `agy/example-model`。

```yaml
- id: llm-pi-ai
  config:
    providers:
      cpa:
        apiKeyEnv: PORTAL_API_KEY
        api: openai-responses
        baseURL: https://api.example.com/v1
        transport: sse
        models:
          - id: agy/example-model
            name: AGY Example
            reasoningEfforts:
              low: low
              medium: medium
              high: high
            compat:
              supportsMaxOutputTokens: false
```

- `reasoningEfforts` 只列该模型实际支持并允许使用的档位。示例假定有低、中、高三档。上游还声明了极高档时，可按实际配置增加 `xhigh: xhigh`。
- `compat.supportsMaxOutputTokens: false` 放在这个模型内部，避免 DSH 发送 AGY 不支持的 `max_output_tokens`，其他模型仍可保留原设置。
- 使用 SSE。不要将 Chat Completions 或 WebSocket 传输配置直接套用到 AGY。

需要默认选中该模型时，再调整已有的 `agent-default-model`。`provider` 与 `model` 应分别对应上面的供应商和模型 ID。示例中的 `high` 也要在允许的档位内。

```yaml
- id: agent-default-model
  config:
    provider: cpa
    model: agy/example-model
    reasoningEffort: high
```

完全退出并重新打开 DSH。先新建聊天，确认能收到文本回复。再让它读取一个已授权的本地测试文件，确认 DSH 提示工具执行、门户收到工具结果、模型能基于结果回答。这些操作会发出真实请求。

## 常见问题

| 现象 | 如何处理 |
| --- | --- |
| 列表没有目标模型 | 核对当前 profile、模型 ID 和实际生效的配置。隐藏原名的别名需要手动填写 |
| 正常对话可用，自动命名时报 400 | 先对照失败请求的模型与 `reasoning.effort`。若命名请求发送了未支持的 `none`，调整该任务的档位或省略该字段 |
| 开始生成前报参数错误 | 检查请求是否仍带 `max_output_tokens`，核对 `compat` 的缩进和模型归属 |
| 切换模型后提示无法读取历史 | 检查是否携带其他供应商的加密上下文。新建会话，按需迁移可读内容 |
| 工具调用后等待很久 | 检查 DSH 权限确认、执行器状态和原 `call_id` 的结果回传。未核实结果前不要重复执行写操作 |
| 收到 413 | 依据错误码分别处理整包大小、最新输入、工具结果或工具定义，见[长对话与压缩](README.md#长对话与压缩) |
| 请求成功但 Token 列为空 | 上游可能未提供该步骤的用量元数据。结合响应 ID 和工具状态排查 |

## 聊天续接和恢复

历史前缀匹配时，桥接尽量沿用同一会话。历史被改写、指令变化或切换模型可能触发重建，长历史摘要会延后首个正式回复。支持续接的客户端可用有效的 `previous_response_id` 继续已保存的同一会话。已清理的会话和崩溃前未保存的进度无法保证恢复。

服务器的 [AGY 备份](README.md#备份与重建恢复)不包含 DSH 本机聊天和 profile。回退配置时，恢复修改前的本地文件并重启 DSH。

## 历史验证范围

2026-11-09 的独立 DSH 环境验证过普通回复、本地文件读取、连续工具回传、聊天切换和约 295 KiB 旧历史的分段摘要。另通过 Responses HTTP 接口验证了图片摘要、显式压缩、会话转存与逐步用量采集。那次 DSH 验证未覆盖长时间工具等待、取消和所有插件。
