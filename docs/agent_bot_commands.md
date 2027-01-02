# Agent 调用 Bot 内置命令（`cmd` skill）

内置 skill `cmd` 允许主 Agent 在 `bash` 中通过 `bot cmd <command> [args...]` 替当前提问者执行白名单内的 Bot 斜杠命令（例如「把这张贴纸转成 gif」「10 分钟后提醒我开会」「搜一句某角色的语音」）。

## 工作方式

1. `load_skill(name="cmd")` 按需返回可用命令与参数说明（常驻系统提示词的 `description` 只保留简短摘要）。
2. 模型在 `bash` 中运行 `bot cmd <command> [args...]`，经 `agent/bot_command.go` 回传到 Bot 进程内执行。
3. 命令以当前提问者（`tc.Message.Sender`）和当前聊天（`tc.Message.Chat`）的身份执行：
   - 文字回复通过 `util.TextCapturer` 截获并返回给模型（不直接发到群里），由模型通过 `bot submit` 整理回答；
   - 文件（贴纸转码结果）与语音（`getvoice` 命中结果）由原命令直接发到聊天中，不经模型二次转发。
   - `getvoice` 未命中或上游异常时，只把文字原因返回给模型，不往群里发送异常语音。

## 白名单命令

| 命令 | 说明 | 限制 |
| --- | --- | --- |
| `run_after <duration> <text>` | 定时文本提醒 | 启用 `cron` 时，说明文档会引导仅固定文本提醒用 `run_after`，需再次运行 Agent 用 `delegate` |
| `hitokoto [types]` | 一言（支持类别字母 `a`–`l`） | 文字返回给模型 |
| `getvoice [index] [ch=<角色>] [text]` | 搜索/随机发送游戏语音 | 命中直接发语音；未命中仅返回文字原因给模型 |
| `iwant [msg_id] [f=...] [vf=...] [sf=...]` | 贴纸转码下载 | 默认取回复的贴纸或同群 `msg_id`；禁用 `pack`/`p`/`pf`（并强制附加 `!pack` 覆盖用户历史默认整包配置） |
| `setiwant [f=...] [vf=...] [sf=...] [~show] [~clear]` | 查看/设置/清空提问者默认贴纸格式 | 禁用 `pack`/`p`/`pf` |
| `info` | Bot 版本与当前聊天状态 | 文字返回给模型 |

未列入白名单的命令（如管理类 `ban`/`shutdown`/`mc`/`bye_world`/`runtime_reset` 等）一律拒绝。

## 安全与运行边界

- **仅限交互式主 Agent**：子 Agent 不注入 `bot` shell 函数；后台定时任务（`TurnContext.Background`）显式拒绝 `bot cmd`。
- **单轮次数上限**：每轮最多执行 4 次 `bot cmd`，防止绕过 `rateMiddleware` 连续刷提醒或语音。
- **panic 隔离**：命令执行层独立 `recover()`，记录错误日志并向模型返回固定错误提示，不崩溃进程。
- **审计日志**：每次调用记录结构化日志（`command`、`chat_id`、`user_id`、`argc`、`sent_media`、`ok`）。

## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `agent_v3.skills.inject_builtin` | 已有配置项 | `true` | `true` 时自动注入 `cmd` 内置 skill；设为 `false` 时关闭全部内置 skill | 无 |

没有新增配置项、挂载、环境变量、Redis key 或后台任务。`run_after` 与 `setiwant` 复用现有定时提醒队列与贴纸配置存储。

### 对已有部署的迁移步骤

1. 无需修改配置或迁移数据，直接升级 Bot 镜像即可生效。

### 回滚方式

- 直接回滚到旧版 Bot 镜像即可；通过 `run_after` / `setiwant` 写入的数据格式与原有斜杠命令完全一致，旧版本可直接读取。
