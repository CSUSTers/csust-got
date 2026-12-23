# Agent token 用量统计

Bot 记录每次模型调用的 token 用量，按天、聊天和模型累计，用 `/token_usage` 查看。数字取自模型服务商随响应返回的 `usage`，Bot 不自行估算；agent-runtime 不经手模型调用，不参与统计。

**费用以服务商账单为准。** 这里的数字只用来了解用量和分布，不含价格。

## 统计范围

- 计入所有模型调用：主 agent 的每一步、子 agent、`analyze_image`、`update_progress` 的摘要、定时任务和后台会话压缩。用量归到触发它的聊天。
- 流式响应可能在多个分片里重复返回 `usage`，每个数字取最大值。流中断后的重试是新的请求，单独计一次。
- 没有得到响应的请求（被拒绝、连接失败、超时）不计入。
- 调用已得到响应但没有 `usage` 时，只计次数，并显示为「无数据」。常见原因是流中途断开、被取消，或服务商不支持 `stream_options.include_usage`（Bot 的流式请求都带此选项）。这些调用仍可能计费，所以统计值可能低于账单。

`agent_v3.observability.enable` 开启时，每轮 trace 也记录该轮的 token 合计，见[日志、Trace 与关停](observability.md#trace-jsonl-异步写入)。会话压缩不属于任何一轮，只出现在每日统计中。每日统计不依赖这个开关。

## 在聊天里查看

`/token_usage` 按今天、近 7 天和近 30 天（均含今天）各列一个表格，每行一个模型，例如：

**今天**：共 46.0万 token

| 模型 | 调用 | 输入 | 缓存 | 输出 | 推理 |
|:--|--:|--:|--:|--:|--:|
| `qwen-xxx` | 12（2 次无数据） | 45.2万 | 63% | 8210 | 5120 |

- 权限与 `/trace_last` 相同：群内仅管理员（按 Telegram「可限制成员」权限判定），私聊不限。
- 合计是输入加输出。输入包含命中缓存的部分，「缓存」是它占输入的比例；输出包含「推理」。
- 表格通过 Telegram 富文本接口 `sendRichMessage` 发送。接口拒绝时记录 warning `agentv3: failed to send token usage as a rich message, falling back to plain text`，改发同样内容的纯文本。
- 模型按 `model.model`（发给服务商的模型 ID）区分，不同服务商的同名模型合并计算。
- Bot 没有全局管理员的概念，因此不提供所有聊天的合计；需要时按下文的 key 布局直接读取 Redis。

## 写入与关停

每次调用结束后，用量在后台用一次事务写入 Redis，不占用回复时间，调用被取消时也照常写入。写入失败只记录 warning `agentv3: failed to save token usage`，该次用量不会补记。

退出时 `agentv3.Close()` 最长等待 5s 让剩余写入完成，超时记录 warning `agentv3: token usage was not saved completely`。

## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `agent_v3.token_usage_retention_days` | 配置项 | `90` | 每日统计保留 90 天；小于等于零同样按 90 处理。小于 30 时 `/token_usage` 只显示保留期内的天数 | 无 |

Redis key：`<prefix>:agentv3:<bot>:tg:token_usage:<YYYY-MM-DD>`，每个 bot 每天一个 Hash。字段为 `<chatID>:<model>:<counter>`，`counter` 是 `calls`、`unreported`、`prompt`、`cached`、`completion` 或 `reasoning`，为零的不写入。TTL 为当天最后一次写入后 `token_usage_retention_days` 天，修改该值不影响往日的 key。现有 [Redis 配置](../redis.conf) 使用 `allkeys-lfu`，内存不足时旧统计可能提前被淘汰。

时区：不依赖 `TZ`，固定按北京时间分天。

### 对已有部署的迁移步骤

1. 升级前：无需操作。
2. 升级后：从升级时起开始统计，不回填历史。trace（含 `/trace_last` 和 `/context_cache`）中的 `prompt_tokens` 与 `cached_tokens` 会比升级前高，因为现在还包含 `analyze_image`、进度摘要和重试前中断的流。需要命令提示时，在 BotFather 的命令列表中加入 `token_usage`。

### 回滚方式

- 旧版本不读取这些 key，它们会按 TTL 自动过期，也可以手动删除。`config.yaml` 中的新键在旧版本启动时只产生 `unknown config key` warning。
