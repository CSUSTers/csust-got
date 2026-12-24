# Agent v3 Telegram 投递

本文描述 Agent v3 怎样把答案送到 Telegram：主 agent 用内置 skill `submit` 提交答案，发送时的重试、回退与分段，以及流式预览。实现位于 `agent/submit.go`、`agent/streaming.go`、`agent/format.go` 与 `agent/rich_message_media.go`。

## 1. 提交答案（`submit`）

主 agent 做完一整轮工作后，用 `load_skill(name="submit", args="…")` 一次交出结果：正文和文件一起发到群里，本轮随即结束。普通问答和闲聊也这样回答。干活的过程只出现在状态消息里（`format.progress_summary`，见「部署与配置」），答案发出后状态消息删除。

`args` 开头每行一个选项，其余是正文：

| 选项 | 作用 |
| --- | --- |
| `--file <路径> [附言]` | 附上 `/workspace` 中的一个文件，可以写多行，限制见 [agent_media.md](agent_media.md#5-用-submit-发送工作区文件) |
| `--name <文件名>` | 写在 `--file` 之后：聊天里显示的文件名 |
| `--as document\|audio\|video` | 写在 `--file` 之后：发送方式 |
| `--rich` | 正文按 Telegram Rich Markdown 渲染，需要 `agents[].agent.rich: true`，见 §1.1 |

- 不带 `--rich` 的正文按 `format` 配置显示，发送规则见 §2。
- 选项和文件先全部检查，有一处不对就什么都不发。发到一半才失败时，结果会列出已经在群里的部分，模型只补交剩下的。出错原因都作为工具结果返回，模型改好后重新提交；Telegram 限流则由 Bot 等待后重试，见 §2.1。
- 模型没有提交就结束时会收到一次提醒，仍不提交就发送它的第一条回复，见 [agent_loop.md](agent_loop.md#1-步骤预算max_steps)。
- 回复答案的任意一条消息（正文、各分段或文件）都能续接会话。
- 子 agent 的结果只交给主 agent，不提交。定时任务的正文随报告发送，见 [agent-cron.md](agent-cron.md)。

### 1.1 富文本（`--rich`）

Telegram 的 Rich Markdown 与通用 Markdown 有差别，写错了大多不报错，只是排版不对。因此模型在每个对话里要先看过语法：当前模型输入中没有 `submit` 的完整说明时，带 `--rich` 的提交不会发出，结果附上完整说明，模型对照检查后重新提交。说明留在对话历史里，后续轮次可直接提交；新对话、压缩或重建之后需要再看一次。

- 正文原样作为 `sendRichMessage.rich_message.markdown` 发送。被 Telegram 拒绝时原因返回给模型，不降级为普通文本。
- 图片写成独立的一段 `![](workspace://charts/a.png "图注")`，也可以放在 `<details>` 折叠块里：仅限 `/workspace` 内的 `.jpg/.jpeg/.png/.webp`，单条消息最多 10 张、单张 ≤ 5 MiB、总计 ≤ 20 MiB。投递层校验路径、符号链接、魔数与 SHA256，把链接改写为 `tg://photo?id=kf_<n>`，图片随同一个 `multipart/form-data` 请求上传。任何一张读不到时整条不发。定时任务不支持这种图片，带这种图片的提交会被退回，改用 `--file` 发送。

## 2. 最终投递

### 2.1 Flood 重试

- 最终编辑、最终发送或上传文件被限流（`tb.FloodError`，上传时为 `telegramUploadFloodError`）时，等待 `RetryAfter`（上限 `telegramFloodRetryCap` = 60s，受 turn 的 `context` 控制，超时即放弃）后重试一次。
- 第二次仍为 flood 则按真实失败处理；flood 不会触发纯文本回退。
- 编辑时的 "message is not modified" 视为成功（`telegramDeliveryProof`），不再重发。

### 2.2 格式回退

- 带 parse mode 的编辑/发送被 Telegram 拒绝（非 flood 错误）时，用**未格式化的原文**和 `tb.ModeDefault` 重试一次；不再使用已转义的 MarkdownV2 文本重试。
- 回退仍失败才返回错误；若 placeholder 是工具边界清空后的新内容（`deleteOnError`），保持原有的删除 placeholder 语义。

### 2.3 超长输出分段

- 以**格式化后**文本的 UTF-16 长度判断是否超过 `util.TelegramMessageLimit`（4096）。
- 超长时用 `formatTelegramChunks` 切分：对原文切分，再对每个原文片段单独格式化，确保 MarkdownV2/HTML 转义和 `quote`/`collapse`/`block` 包裹在每条消息内自洽（代码块围栏逐段闭合）。
- 切分点由共享切分器 `takeTelegramChunk` 决定：优先段落边界，其次行边界；跳过 ``` 围栏内部的边界；避免把一条消息切得不足一半（防止"一行标题 + 一大段"产生碎片消息）；都不满足时在 rune 边界硬切。
- 推理内容（reason）随第一段输出；若推理本身放不下，先按同样规则切成独立的引用段落。
- 第一段回复提问（流式时编辑 placeholder），后续各段依次作为上一段的回复发送（`AllowWithoutReply`）。所有已投递消息按顺序写入 `telegramResponseResult.deliveredAll`，`delivered` 为最后一条；`commitAgentV3Session` 以全部已投递消息 ID 作为 `DeliveryReceipt.MessageIDs`，回复任意一段都能续接会话。多段回复的每一段都单独 `SaveResponse`，使用 Telegram 返回的该段消息（自身文本与投递时的回复关系）；单条回复仍以完整可见文本保存。
- 某段在 §2.1/§2.2 的重试之后仍失败即停止投递（`deliverChunks`）：
  - 还没有任何段被证明已投递（第一段就失败）时返回错误，与以前一致。
  - 已有段投递成功时**不返回错误**：已投递段作为投递凭证（`deliveredAll`/`delivered` 只含真实存在的消息），调用方照常提交会话；结果的 `partial` 记录已发送段数、总段数和已投递段原文的拼接，会话归档末尾追加 `<delivery_note>` 说明用户只看到了前几段，raw-turn 回退只保存这段可见前缀；记录 `Warn` 日志（含失败段序号 `failed_chunk`），并尽力以回复最后一条已投递段的方式发送提示「后续内容发送失败，可回复上一条继续」（提示发送失败只记 `Debug`，提示本身不计入凭证）。
  - 理由：用户已经看到这些内容，部分可见的回复必须可以续接；删除已投递段会毁掉用户已读的内容，而把整轮当失败又会让会话不提交、回复不入缓存。
- 流式（`finalize` → `deliverPlainFinal`）与非流式（`sendTelegramAnswer`）共用这一规则。

### 2.4 Cron 报告

- `cronReportChunks` 复用同一切分器，但保持原有的 1800 rune 分段尺寸，以免改变已有报告消息数量。

## 3. 流式预览

`format.stream_output: true` 只在没有 `submit`（`agent_v3.skills.inject_builtin: false`）时生效：答案边生成边显示。累计预览超过 4096 时仅显示尾部窗口并以 `…` 开头（`tailTelegramPreview`），避免 `MESSAGE_TOO_LONG` 导致中途编辑失败。

`streamProcessor.editPlaceholder` 维护以下状态：

- `lastSentFormatted` / `lastSentVersion`：上次成功发送的格式化文本及当时的 `TurnContext.placeholderVer`。周期性 tick 在文本未变化且版本未变时跳过编辑。最终编辑（`force`）**不走**这条去重：placeholder 由流式预览和 `update_progress` 共用，进度文本会在流式代码路径之外覆盖它，缓存无法代表 Telegram 上的实际内容，所以最终编辑总是真正发出请求，由 Telegram 给出凭证（`message is not modified` 视为已投递，见 `telegramDeliveryProof`）。
- `TurnContext.MarkPlaceholderOverwritten()`：非流式写入方（`update_progress`、阶段标记）成功改写 placeholder 后调用，使下一次 tick 不再把相同预览文本当作已可见而跳过。
- `floodNotBefore`：收到 `tb.FloodError` 时记为 `now + RetryAfter`，在此之前的 tick 一律跳过。
- `floodBackoff`：flood 持续时有效编辑间隔翻倍（基数为配置的 `edit_interval`，至少 1s），上限 `streamingEditBackoffCap` = 10s；编辑成功后清零。
- 任何一次编辑尝试（无论成败）都会调用 `TurnContext.MarkEdited()`，避免门控每个 tick 都重新触发。
- 周期性编辑遇到非 flood 失败时，用原文 + `ModeDefault` 重试一次；遇到 flood 不重试、不等待，只记录退避。
- 最终编辑（`force`）走 §2.1 的等待重试逻辑。

## 4. 工具调用与进度 URL 展示

工具调用标签和进度消息中的完整 HTTP(S) URL，仅在展示副本中将 host 最后一个非空标签从第二个字符起替换为 `*`：例如 `https://example.com/a` → `https://example.c**/a`、`.cn` → `.c*`、`.co.uk` → `.co.u*`。协议匹配不区分大小写，不依赖公共后缀列表；userinfo、端口、路径、查询、片段及周边文本保留原样。Unicode 标签按字符处理，punycode 保留原编码表示，尾随根点保留。IP、单标签 host 和单字符末标签不变；残缺或无法识别的 URL 不猜测。

命令和 skill 标签先处理 URL，再应用原有长度截断。普通进度正文与结构化 step/detail/details 均在 MarkdownV2/HTML 格式化前处理，进度发送和编辑统一禁用网页预览。该规则仅用于展示，不是全面脱敏：原始工具参数、实际执行 URL、模型收到的工具结果、最终答复及内部进度状态均不改写。无需新增配置、挂载、环境变量、TZ 设置或数据迁移。

## 5. 测试

- `agent/submit_test.go`：选项解析、正文与文件、部分失败后的补交、富文本语法检查、提醒、最后一轮、状态消息。
- `agent/media_send_test.go`、`agent/rich_message_media_test.go`、`agent/rich_message_test.go`：文件与图片上传、请求字段、错误脱敏。
- `agent/streaming_delivery_test.go`、`agent/format_test.go`：flood 重试、格式回退、分段、部分投递、流式去重与退避。
- `agent/agentv3_cron_rich_test.go`：定时任务的富文本报告与续发。
- `util/utils_test.go`：`TestUTF16Len`、`TestFloodRetryAfterIgnoresOtherErrors`。

## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `agent_v3.skills.inject_builtin` | 已有配置项 | `true` | 主 agent 用 `submit` 提交答案；设为 `false` 时没有 `submit`，最后一条回复就是答案，不能附文件，也没有富文本 | 无 |
| `agents[].agent.rich` | 已有配置项 | `false` | `submit` 不接受 `--rich` | 无 |
| `agents[].format.stream_output` | 已有配置项 | `false` | 有 `submit` 时不起作用：答案提交后一次发出，不再边写边显示 | 无 |
| `agents[].format.progress_summary.enable` | 已有配置项 | `false` | 没有状态消息：开头几秒显示「正在输入」，之后直到答案发出都没有提示。设为 `true` 时先发一条状态消息，调用工具和 skill 时自动更新 | 无 |
| `agents[].agent.tools` 中的 `update_progress` | 已有配置项 | 未启用 | 模型不能主动上报进度；与上一项一起使用 | 无 |
| `agents[].agent.tools` 中的 `send_telegram_file` | 已移除 | 无 | 由 `submit` 的 `--file` 取代，无需配置；仍然保留时启动失败 | 无 |

Redis key：无新增。时区：不依赖 `TZ`。

### 对已有部署的迁移步骤

1. 升级前：
   - 从 `agents[].agent.tools`、`agents[].agent.skills[].tools`，以及子 agent 的 `tools` 和 `skill_bundles[].tools` 中删除 `send_telegram_file`。留在主 agent 里会使启动因未知工具失败，留在子 agent 里会使该子 agent 被跳过。
   - `system_prompt`、`system_prompt_addon`、触发器的 `hint`、`soul_path` 文件和自己写的 `SKILL.md` 中提到 `rich-message`、`<telegram_rich_message>` 或 `send_telegram_file` 的地方改用 `submit`。
   - 从 `subagents[].skills` 中删除 `rich-message`，不要换成 `submit`：子 agent 的结果只交给主 agent。
   - 想在群里看到干活的过程，设置 `format.progress_summary.enable: true`。
2. 升级后：
   - 系统提示词改变，首次请求不命中提示词缓存。
   - 升级前的对话里若有 `<telegram_rich_message>`，模型可能照着再写，标签会原样显示；换一个新对话即可。
   - 升级前生成、尚未发出的富文本定时任务报告按普通文本发送。
   - 已有定时任务的 prompt 若提到这些旧名字，请任务创建者让 agent 用 `cron_tasks` 改掉，否则每次报告都可能原样显示标签。

### 回滚方式

- 换回旧版本，需要时把 `send_telegram_file` 加回 `agents[].agent.tools`，并把改成 `submit` 的提示词改回。
- 升级后保存的对话以提交的工具结果结尾，旧版本读不了。回复这些答案时整体回退到 `context_mode` 的上下文；到期后旧版本也删不掉它们，会反复记录 `session recovery failed; will retry`。要清理就停掉 Bot，清空 `agent_v3.session.directory`（所有对话都不能再续接），旧版本启动后会清掉 Redis 中的登记。
- 升级后生成、尚未发出的富文本定时任务报告在旧版本中按普通文本发送。
