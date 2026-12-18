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
  - **流式二进制写入与旧版 Runtime 兼容**：优先调用 `agent-runtime` 新增的流式端点 **`POST /v1/write_bytes`**（`Authorization: Bearer <token>`，鉴权不匹配返回 `403`；请求头携带 `X-Runtime-Namespace`、`X-Runtime-Run-Id`、可选 `X-Runtime-Cwd`（默认 `/workspace`）、`X-Runtime-Path` 与可选 `X-Runtime-Max-Bytes`（默认 `64 MiB`，硬上限 `256 MiB`），`Content-Type: application/octet-stream`，请求体为原始二进制流，返回 `{"ok": true, "path": "/workspace/...", "bytes_written": N, "sha256": "<64-hex>"}`；服务端全程持有 `NamespaceGate` 读租约、增量校验 `WorkspaceBudget`、nofollow 建父目录与临时文件并 `fsync` + 原子重命名，失败或取消时自动清理临时文件并回滚配额，错误码含 `400`/`403`/`404`/`413`/`500`）。若连接旧版 `agent-runtime` 返回 `404`，自动无感回退到原有分块路径（`768 KiB` 固定缓冲 + `/v1/write` base64 + `/v1/bash` `base64 -d` 追加 `.part` 并原子 `mv`），保持对旧版 Runtime 的完全向后兼容；任意失败或取消均尽力清理临时文件。
  - **单文件大小上限**：在元数据阶段、`getFile` 阶段与流式读取阶段三重拦截超出 `agent_v3.runtime.max_media_bytes` 的文件（默认 `64 MiB`，对齐现有 `agent-runtime` 默认 `RLIMIT_FSIZE=64MiB`）。

## 4. 多图工作区视觉分析与折叠富文本关键帧

- **`analyze_image` 支持 `workspace_paths` 多图数组**：
  - 在保留原单图 `file_id` 与公网 `url` 100% 兼容的基础上，新增 `workspace_paths`（1–8 张 `/workspace/...` 本地 `.jpg/.jpeg/.png/.webp` 图片，单张 ≤ 2 MiB、总计 ≤ 10 MiB）与可选 `labels`（如每帧时间戳标注）。
  - 优先通过 `agent-runtime` `POST /v1/read_bytes` 流式读取并做有界截断、防路径穿越与符号链接逃逸、SHA256 完整性与 JPEG/PNG/WebP 魔数校验；若旧版 Runtime 返回 `404`，自动回退到 `/v1/bash` 分片安全读取，免强制同步升级旧版 Runtime 镜像。
  - 将多张关键帧组装为单条 `Role: user` 的多模态消息送入当前视觉模型（或 `tool_models.analyze_image` 覆盖模型），仅向主对话返回结构化文本分析，不把 base64 大图永久写入主会话 JSONL 归档。
- **折叠富文本内嵌本地关键帧**：
  - 当开启 `agents[].agent.rich: true` 并加载内置 `rich-message` skill 时，模型可在 `<telegram_rich_message>` 的 `<details><summary>...</summary>...</details>` 折叠块内引用 `![00:15 封面](workspace://.tg_media/frames/f01_00m15s.jpg)`；
  - 投递层优先走 Telegram Bot API 10.2 `sendRichMessage` multipart `attach://` 原生折叠嵌图，失败时自动降级为「纯文本 `sendRichMessage` + `has_spoiler: true` 遮罩图片/相册」（详见 `docs/agent_delivery.md` §1.4）；
  - 注意：`workspace://` 仅支持图片内嵌（`.jpg/.jpeg/.png/.webp`），不可用于发送 `.srt`/`.txt`/`.md`/`.pdf` 等普通可下载文件。

## 5. 内置工具 `send_telegram_file`（流式发送工作区文件/音视频到 Telegram）

- **用途**：将当前聊天隔离 Runtime `/workspace` 中的受控非隐藏文件通过流式二进制管道（`agent-runtime` `POST /v1/read_bytes` → Go `io.Pipe()` 流式 multipart 上传，300s 超时，端到端内存峰值 `< 2 MiB`）发送到当前聊天，返回含真实 `message_id`、`method`、`filename`、`size_bytes`、`sha256`、`path` 的 JSON 回执，适用于向群聊/私聊交付 `.srt` 字幕、`.md`/`.txt` 报告、`.pdf` 文档、压缩包以及受控下载的音频/视频文件（最高 `50 MiB`）。
- **参数**：
  - `path`（必填）：`/workspace/...` 下的非隐藏 ASCII 文件路径（如 `/workspace/subtitles.srt` 或 `/workspace/media_downloads/clip.mp4`）；
  - `filename`（可选）：Telegram 展示文件名，支持中文/Unicode（如 `密码学之危_世界周刊.srt`），严格拒绝 `/`、`\`、`..`、`"` 与控制字符；省略扩展名时自动补齐源文件扩展名，指定扩展名时同样须在白名单内；
  - `caption`（可选）：文件附言，上限 1024 字符；
  - `send_as`（可选）：投递模式，可选 `auto`（默认）、`document`、`audio`、`video`：
    - `auto`：`.mp4` 走 `sendVideo`（带 `supports_streaming=true`，群内可直接流畅播放）、`.mp3`/`.m4a` 走 `sendAudio`，其余全部走 `sendDocument`；
    - 若 `sendVideo` / `sendAudio` 被 Telegram 拒绝，自动关闭旧流并重开新流降级重试 `sendDocument`；需要原文件零压缩时可显式传 `send_as: "document"`；
    - 对非视频/非音频文件强传不匹配的 `send_as` 会直接报错。
- **安全边界与向后兼容**：
  - **严格绑定当前聊天**：不支持工具参数指定目标 `chat_id`，只能发往当前会话 `tc.ChatID`，自动携带 `reply_parameters`（`allow_sending_without_reply: true`）与 `message_thread_id`。
  - **路径与扩展名白名单**：锁死 `/workspace/`、拒绝任意以 `.` 开头的隐藏路径段（如 `.env`/`.git`/`.secrets`/`.tg_media`/`.asr-sidecar`）、防路径穿越与 `FollowSymlinks::No` / `realpath -e` 符号链接逃逸；扩展名白名单限定为 `.srt`/`.vtt`/`.ass`/`.txt`/`.md`/`.csv`/`.tsv`/`.json`/`.jsonl`/`.yaml`/`.yml`/`.xml`/`.log`/`.pdf`/`.zip`/`.gz`/`.tgz`/`.png`/`.jpg`/`.jpeg`/`.webp`/`.mp3`/`.m4a`/`.ogg`/`.opus`/`.wav`/`.flac`/`.aac`/`.mp4`/`.mov`/`.webm`/`.mkv`（拒绝脚本、可执行文件与密钥文件）。
  - **大文件流式与旧版 Runtime 兼容**：优先走 `agent-runtime` 新增的 `POST /v1/read_bytes`（64 KiB 流式分块、带 `Content-Length`、硬上限 `50 MiB`）；若连接旧版 `agent-runtime` 返回 `404`，对 `≤ 2 MiB` 小文件自动回退旧 `/v1/bash` 分片读，对 `> 2 MiB` 文件返回清晰提示要求升级 `agent-runtime`。单轮默认最多发送 `3` 个文件（硬上限 `10` 个，失败不误占名额）；全链路脱敏 Bot Token 与 Runtime Token。

## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `agent_v3.runtime.max_media_bytes` | 配置项 | `67108864`（64 MiB） | 使用 64 MiB 单文件大小上限；负值启动时告警并回退默认值 | 无；注意现有 `agent-runtime` 默认 `RLIMIT_FSIZE` 为 64 MiB，调高超过 64 MiB 需同步调整 Runtime |
| `agent_v3.runtime.max_send_file_bytes` | 配置项 | `20971520`（20 MiB） | 使用 20 MiB 单文件发送上限；硬上限 50 MiB（超限自动裁剪并告警） | 无 |
| `agent_v3.runtime.max_send_files_per_turn` | 配置项 | `3` | 单轮最多通过 `send_telegram_file` 发送 3 个文件；硬上限 10（超限自动裁剪并告警） | 无 |
| `agents[].agent.tools` 中的 `stage_telegram_media` | 配置项 | 未启用 | 不向模型暴露 `stage_telegram_media` 工具；消息入库与媒体元信息暴露仍默认生效 | 无（复用现有 `agent-runtime` `/workspace`） |
| `agents[].agent.tools` 中的 `send_telegram_file` | 配置项 | 未启用 | 不向模型暴露 `send_telegram_file` 工具（默认关闭） | 无（复用现有 `agent-runtime` `/workspace`） |

Redis key：无新增，复用现有 `<prefix>message_full:c<chat>:u<message_id>` 与 `<prefix>message_stream:c<chat>`。

时区：不依赖 `TZ`。

### 对已有部署的迁移步骤

1. 升级前：若通过 `send_telegram_file` 发送 `> 2 MiB`（最高 `50 MiB`）的音视频或大文件，或希望 `stage_telegram_media` 启用 `POST /v1/write_bytes` 零 base64 流式落盘及工作区图片 `POST /v1/read_bytes` 直读，建议同步升级 `agent-runtime` 镜像至包含 `POST /v1/read_bytes` 与 `POST /v1/write_bytes` 的版本；未升级旧版 `agent-runtime` 时，Bot 收到 `404` 会自动回退旧路径（`stage_telegram_media` 回退 `/v1/write` + `/v1/bash` 分块，`analyze_image` / `send_telegram_file` 对 `≤ 2 MiB` 文件回退 `/v1/bash`），与旧版 Runtime 100% 向后兼容。
2. 升级后：若需要模型在 Runtime 内处理 Telegram 音视频/文档（例如配合 `media-asr` skill 转写语音或视频），在目标 agent（或子 agent）的 `agent.tools`（或 `skills[].tools`）中加入 `stage_telegram_media`；若需要模型把 `/workspace` 中生成的 `.srt`/`.md`/`.txt`/`.pdf` 等文件发回当前群聊，加入 `send_telegram_file`；如需自定义大小/频次上限，配置 `agent_v3.runtime.max_media_bytes`、`max_send_file_bytes`、`max_send_files_per_turn`。

### 回滚方式

- 回滚到旧版本前，先从配置中移除 `agents[].agent.tools` 里的 `stage_telegram_media` 与 `send_telegram_file`（否则旧版本启动会因未知内置工具失败）；`agent_v3.runtime.max_media_bytes`、`max_send_file_bytes`、`max_send_files_per_turn` 在旧版本会被忽略或记录一条 `unknown config key` warning。
- 已暂存在 `/workspace/.tg_media/` 的临时媒体文件不会影响旧版本运行，可忽略或通过 `/runtime_reset` 清理。
