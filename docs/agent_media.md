# Telegram 音视频与媒体安全暂存（`stage_telegram_media`）

本文说明 bot 对 Telegram 音视频/文档消息（`voice`、`audio`、`video`、`video_note`、`document`）的上下文入库、元信息暴露，以及内置工具 `stage_telegram_media` 的安全边界与部署配置。

## 1. 消息入库与触发规则

- `main.go` 将 `OnPhoto`、`OnAudio`、`OnVideo`、`OnVoice`、`OnVideoNote`、`OnDocument` 统一接入 `customHandler`，并在 `shouldStoreMessage` 中允许无文字/无 caption 的 `voice`、`audio`、`video`、`video_note`、`document` 正常写入 Redis 缓存（`message_full` 与 `message_stream`），供 `reply_chain`、`get_context`、`get_message` 与后续媒体暂存引用。
- 触发过滤：
  - 纯媒体无文字且无 caption 时只入库、不触发 agent 回复（不乱回）。
  - 带 caption 命中命令触发器（`/cmd[@bot] ...`）、正则触发器或回复 bot 消息时，按 `command → regex → reply` 优先级进入 `handleAgentConfig`。

## 2. 上下文与提示中的媒体元信息

- `<MESSAGE_CONTEXT>`、`get_context`、`get_message` 与 `<reply_to_message>` 的 XML 输出对 `voice`、`audio`、`video`、`video_note`、`document` 暴露 `<media ... />` 节点，包含非空/正值的 `type`、`file_id`、`mime`、`duration`、`file_name`、`file_size`（音频另附 `title` / `performer`）。
- 当前消息、被回复消息以及 `reply_chain` 消息块的文本提示同样列出上述媒体元信息，模型可直接拿到 `file_id` 与 `message_id` 调用 `stage_telegram_media`。

## 3. 内置工具 `stage_telegram_media`

- **用途**：复用 Bot 自身的 Telegram Bot API 连接（包括已配置的本地 `botapi` 或代理）下载当前聊天中的合法媒体文件，以流式分块方式安全暂存到当前聊天隔离的 Runtime `/workspace/.tg_media/<safe_name>`，返回 JSON（`path`、`bytes`、`sha256`、`media_type`、`mime`、`duration`、`message_id`）。
- **安全边界**：
  - **仅限当前聊天**：调用 Telegram `getFile` 前，必须先证明 `file_id` 属于当前聊天（当前消息/回复链、当前聊天 `message_id` 缓存或当前聊天 `message_stream`），拒绝跨聊天 `file_id` 越权拉取。
  - **Bot Token 零暴露与错误脱敏**：Telegram Bot Token 与 Runtime Auth Token 绝不传入 Runtime、工具输出或报错信息；所有 Telegram 与 Runtime 错误统一脱敏 URL、Bot Token 与 Runtime Token。
  - **路径与文件名防护**：落盘目录固定为 `/workspace/.tg_media`；自定义 `filename` 仅允许 ASCII 安全文件名（`^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$`，禁止 `/`、`\`、`..`、隐藏文件与空白/控制字符）；省略时自动生成安全文件名。
  - **流式分块与现有 Runtime 兼容**：以 `768 KiB` 固定缓冲流式读取 Telegram 响应，通过现有 `agent-runtime` 的 `/v1/write`（单块 base64 约 `1 MiB`，低于 Axum `2 MiB` 默认请求体上限）与 `/v1/bash`（短命令 `base64 -d` 追加写入临时 `.part` 并最终原子 `mv`）完成落盘，无需重编 Rust `agent-runtime` 镜像；任意失败或取消均尽力清理临时文件。
  - **单文件大小上限**：在元数据阶段、`getFile` 阶段与流式读取阶段三重拦截超出 `agent_v3.runtime.max_media_bytes` 的文件（默认 `64 MiB`，对齐现有 `agent-runtime` 默认 `RLIMIT_FSIZE=64MiB`）。

## 4. 多图工作区视觉分析与折叠富文本关键帧

- **`analyze_image` 支持 `workspace_paths` 多图数组**：
  - 在保留原单图 `file_id` 与公网 `url` 100% 兼容的基础上，新增 `workspace_paths`（1–8 张 `/workspace/...` 本地 `.jpg/.jpeg/.png/.webp` 图片，单张 ≤ 2 MiB、总计 ≤ 10 MiB）与可选 `labels`（如每帧时间戳标注）。
  - 通过现有 `agent-runtime` `/v1/bash` 分片安全读取（自适应 `max_output_chars` 截断、防路径穿越与符号链接逃逸、SHA256 完整性与 JPEG/PNG/WebP 魔数校验），免重编 Rust Runtime 镜像。
  - 将多张关键帧组装为单条 `Role: user` 的多模态消息送入当前视觉模型（或 `tool_models.analyze_image` 覆盖模型），仅向主对话返回结构化文本分析，不把 base64 大图永久写入主会话 JSONL 归档。
- **折叠富文本内嵌本地关键帧**：
  - 当开启 `agents[].agent.rich: true` 并加载内置 `rich-message` skill 时，模型可在 `<telegram_rich_message>` 的 `<details><summary>...</summary>...</details>` 折叠块内引用 `![00:15 封面](workspace://.tg_media/frames/f01_00m15s.jpg)`；
  - 投递层优先走 Telegram Bot API 10.2 `sendRichMessage` multipart `attach://` 原生折叠嵌图，失败时自动降级为「纯文本 `sendRichMessage` + `has_spoiler: true` 遮罩图片/相册」（详见 `docs/agent_delivery.md` §1.4）。

## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `agent_v3.runtime.max_media_bytes` | 配置项 | `67108864`（64 MiB） | 使用 64 MiB 单文件大小上限；负值启动时告警并回退默认值 | 无；注意现有 `agent-runtime` 默认 `RLIMIT_FSIZE` 为 64 MiB，调高超过 64 MiB 需同步调整 Runtime |
| `agents[].agent.tools` 中的 `stage_telegram_media` | 配置项 | 未启用 | 不向模型暴露 `stage_telegram_media` 工具；消息入库与媒体元信息暴露仍默认生效 | 无（复用现有 `agent-runtime` `/workspace`） |

Redis key：无新增，复用现有 `<prefix>message_full:c<chat>:u<message_id>` 与 `<prefix>message_stream:c<chat>`。

时区：不依赖 `TZ`。

### 对已有部署的迁移步骤

1. 升级前：无需数据迁移，无需重建或升级 `agent-runtime` 镜像。
2. 升级后：若需要模型在 Runtime 内处理 Telegram 音视频/文档（例如配合 `media-asr` skill 转写语音或视频），在目标 agent（或子 agent）的 `agent.tools`（或 `skills[].tools`）中加入 `stage_telegram_media`；如需自定义大小上限，配置 `agent_v3.runtime.max_media_bytes`。

### 回滚方式

- 回滚到旧版本前，先从配置中移除 `agents[].agent.tools` 里的 `stage_telegram_media`（否则旧版本启动会因未知内置工具失败）；`agent_v3.runtime.max_media_bytes` 在旧版本会被忽略或记录一条 `unknown config key` warning。
- 已暂存在 `/workspace/.tg_media/` 的临时媒体文件不会影响旧版本运行，可忽略或通过 `/runtime_reset` 清理。
