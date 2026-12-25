# Agent token 用量统计

Bot 记录每次模型调用的 token 用量，保留 30 天。所有人都可以用 `/token_usage` 查看整个聊天或一个对话串的用量，也可以直接问 agent，包括每个对话串、每小时和每天用了多少。数字取自模型服务商随响应返回的 `usage`，Bot 不自行估算；agent-runtime 不经手模型调用，不参与统计。

**费用以服务商账单为准。** 这里的数字只用来了解用量和分布，不含价格。

## 统计范围

- 计入所有模型调用：主 agent 的每一步、子 agent、`analyze_image`、`update_progress` 的摘要、定时任务和后台会话压缩。用量归到触发它的聊天。
- 流式响应可能在多个分片里重复返回 `usage`，每个数字取最大值。流中断后的重试是新的请求，单独计一次。
- 没有得到响应的请求（被拒绝、连接失败、超时）不计入。
- 调用已得到响应但没有 `usage` 时，只计次数，并显示为「无数据」。常见原因是流中途断开、被取消，或服务商不支持 `stream_options.include_usage`（Bot 的流式请求都带此选项）。这些调用仍可能计费，所以统计值可能低于账单。

`agent_v3.observability.enable` 开启时，每轮 trace 也记录该轮的 token 合计，见[日志、Trace 与关停](observability.md#trace-jsonl-异步写入)。会话压缩不属于任何一轮，只出现在本文的统计中。本文的统计不依赖这个开关。

## 查看整个聊天

`/token_usage` 按今天、近 7 天和近 30 天（均含今天）各列一个表格，每行一个模型，例如：

**今天**：共 46.0万 token

| 模型 | 调用 | 输入 | 缓存 | 输出 | 推理 |
|:--|--:|--:|--:|--:|--:|
| `qwen-xxx` | 12（2 次无数据） | 45.2万 | 63% | 8210 | 5120 |

- 合计是输入加输出。输入包含命中缓存的部分，「缓存」是它占输入的比例；输出包含「推理」。
- 表格通过 Telegram 富文本接口 `sendRichMessage` 发送。接口拒绝时记录 warning `agentv3: failed to send token usage as a rich message, falling back to plain text`，改发同样内容的纯文本。
- 模型按 `model.model`（发给服务商的模型 ID）区分，不同服务商的同名模型合并计算。
- Bot 没有全局管理员的概念，因此不提供所有聊天的合计；需要时按下文的 key 布局直接读取 Redis。

## 查看一个对话串

一次提问和之后续接它的所有轮次（`session.load_context: true` 时包括后续命令）是一个对话串，同一条回答下的不同分支合并计算。用 `/token_usage` **回复 agent 在这个对话串里的回答**即可查看，最好回复最近的一条。

- 统计覆盖该对话串近 30 天的所有模型调用，包括失败的轮次和后台压缩。上下文超限后重建的对话仍算同一个对话串。
- 能查询的前提是[会话归档](agent_session_context.md)还在：闲置超过 `agent_v3.session.ttl`（默认 24h）后，归档在每日清理时删除，之后命令查不到这个对话串，只能问 agent 那一天的用量；再回复它时按新的对话串计算。`agent_v3.session.enable: false` 时命令同样查不到，每次提问各算一个对话串。
- 回复用户自己的提问、进度消息、错误提示，或没有归档的回答（例如被输出上限截断，或 `session.save_context: false` 时的首次回答）时找不到对话串，命令会提示改为回复 agent 的回答。接着这些消息提问会开始新的对话串，不含之前的用量。

## 直接问 agent

也可以用自然语言问 agent，例如「今天哪个对话用得最多」「昨天每小时用了多少」或「这轮对话一共用了多少 token」；问当前对话串时，同样要回复 agent 在其中的回答。

内置 skill `token-usage` 说明怎样读这些数字，数字由模型在 `bash` 里运行 `bot token-usage` 取得（[原理](agent_delivery.md#11-bot-命令怎样到达-bot)）：

- `bot token-usage`：该对话串（不含这次提问）和整个聊天的用量表，以及近 30 天每天的合计。
- `bot token-usage 2026-12-24`：整个聊天这一天按模型、按小时和按对话串的用量，问几天就运行几次。对话串的部分例如：

  - 张三：帮我看看这个报错（共 2.8万：输入 2.7万，其中缓存 2.2万，输出 500；08:59:07 1.5万，09:40:32 1.2万）
  - 定时任务：汇总昨天的消息（共 2.4万：输入 2.3万，其中缓存 0，输出 600；08:00:01 2.4万）

对话串以它的第一次提问命名：提问人和开头的文字，共 40 字以内。括号里是它当天的用量，分号后面是当天每次提问的时间和用量（输入加输出）。一次提问引起的所有调用都算在提问的时间，后台压缩算在它完成的时间。

每次提问都重新运行命令，所以数字总是最新的。这样的提问是一轮普通的对话，本身也消耗 token，一天的对话串越多，输出越长；只想看总数时用命令更省。

## 写入与关停

每次调用结束后，用量在后台写入 Redis，不占用回复时间，调用被取消时也照常写入。写入失败只记录 warning `agentv3: failed to save token usage`，该次用量不会补记。

退出时 `agentv3.Close()` 最长等待 5s 让剩余写入完成，超时记录 warning `agentv3: token usage was not saved completely`。

## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `agent_v3.skills.inject_builtin` | 已有配置项 | `true` | 所有主 agent 都有 `token-usage`；设为 `false` 时它和其他内置 skill 一起关闭，`/token_usage` 不受影响 | 无 |

Redis key：每个聊天每天一个 List `<prefix>:agentv3:<bot>:tg:<chatID>:token_usage:<YYYY-MM-DD>`，日期是提问的日期，最后一次写入 30 天后过期。每次模型调用追加一个 JSON，约 0.3 KB：

| 字段 | 内容 |
| --- | --- |
| `asked_at` | 提问的时间，同一次提问的所有调用相同 |
| `session_id` | 会话 ID |
| `question` | 提问人和提问开头的文字，共 40 字以内；后台压缩为空 |
| `model` | 发给服务商的模型 ID |
| `prompt`、`cached`、`completion`、`reasoning` | token 数；`prompt` 和 `completion` 都为 0 即「无数据」 |

提问开头的文字因此保留 30 天，在 Telegram 删除消息不会删掉它，本聊天的所有人都能通过 agent 看到。

现有 [Redis 配置](../redis.conf) 开启了 AOF 落盘，重启后统计仍在；没有设置 `maxmemory`，因此不会淘汰数据。部署时若设了上限，`allkeys-lfu` 可能提前淘汰旧统计。

时区：不依赖 `TZ`，固定按北京时间分天和分小时。

### 对已有部署的迁移步骤

1. 升级前：无需操作。
2. 升级后：从升级时起开始统计，不回填历史。trace（含 `/trace_last` 和 `/context_cache`）中的 `prompt_tokens` 与 `cached_tokens` 会比升级前高，因为现在还包含 `analyze_image`、进度摘要和重试前中断的流。需要命令提示时，在 BotFather 的命令列表中加入 `token_usage`。用过 2026-12-24 的 `dev` 版本时，它记录的用量不再显示，旧 key 会自动过期；配置项 `agent_v3.token_usage_retention_days` 已取消，请从 `config.yaml` 中删除，否则启动时产生 `unknown config key` warning。
3. 主 agent 的 skill 列表会多出 `token-usage`，原本没有 skill 的 agent 还会多出 `load_skill` 工具。系统提示词因此改变，升级后的首次请求不命中提示词缓存。

### 回滚方式

直接换回旧版本即可。旧版本不读取这些 key，它们会按 TTL 自动过期，也可以手动删除。
