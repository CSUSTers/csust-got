# Agent v3 Telegram 投递保护

本文描述 Agent v3 把模型输出投递到 Telegram 时的保护逻辑，覆盖流式（`handleStreaming` → `streamToTelegramWithDelivery`）与非流式（`handleNonStreaming` → `nonStreamResponseWithDelivery`）两条路径。实现位于 `agent/streaming.go` 与 `agent/format.go`。

## Rich 输出契约

`agents[].agent.rich: true` 允许 Agent v3 使用 Rich Markdown，但不改变普通文本的
`format: md|html`。只有本轮成功 `load_skill(name="rich-message")` 后，最终输出中的
首个 `<telegram_rich_message>...</telegram_rich_message>` 的非空正文才能作为 rich 消息投递；
后续工具调用不清除本轮授权，加载其他 skill 也不能代替该授权。内置 skill 还受
`agent_v3.skills.inject_builtin` 控制，见[统一 Skill 规范](superpowers/specs/2026-08-31-agent-v3-unified-skills-searxng-fetch-ua-design.md)。

标签内部是原始 Telegram Rich Markdown，不是 JSON、HTML 或 `InputRichMessage` 对象。
rich 投递使用 `sendRichMessage.rich_message.markdown`，不先转义为 MarkdownV2 或 HTML。
解析器只选择第一个起始标签；若闭合标签尚未出现，取其后全部内容作为正文。
交互流式预览在 envelope 拼装期间暂停普通 placeholder 编辑，最终再完成 rich 投递。
标签外文本不作为 rich 正文发送；缺少授权的 envelope 转成可见文本后走普通文本路径。
成功 rich 投递后删除原 placeholder，并为普通消息历史保存派生的可见文本。
此接口不提供 `sendRichMessageDraft`；在交互回复中支持通过 `workspace://` 占位符内嵌当前聊天隔离 `/workspace` 中的本地图片（走 Telegram Bot API 10.2 `sendRichMessage` `multipart/form-data` + `attach://` 上传，无需公网图床）。

交互响应的 rich 失败回退见 §1.4；[Cron 报告](agent-cron.md)采用持久化格式标记和回执，
rich 失败不会降级为普通文本。

## 1. 最终投递

### 1.1 Flood 重试

- 最终编辑或最终发送返回 `tb.FloodError` 时，等待 `RetryAfter`（上限 `telegramFloodRetryCap` = 60s，受 turn 的 `context` 控制，超时即放弃）后重试一次。
- 第二次仍为 flood 则按真实失败处理；flood 不会触发纯文本回退。
- "message is not modified" 视为成功（`telegramDeliveryProof`），不再重发。

### 1.2 格式回退

- 带 parse mode 的编辑/发送被 Telegram 拒绝（非 flood 错误）时，用**未格式化的原文**和 `tb.ModeDefault` 重试一次；不再使用已转义的 MarkdownV2 文本重试。
- 回退仍失败才返回错误；若 placeholder 是工具边界清空后的新内容（`deleteOnError`），保持原有的删除 placeholder 语义。

### 1.3 超长输出分段

- 以**格式化后**文本的 UTF-16 长度判断是否超过 `util.TelegramMessageLimit`（4096）。
- 超长时用 `formatTelegramChunks` 切分：对原文切分，再对每个原文片段单独格式化，确保 MarkdownV2/HTML 转义和 `quote`/`collapse`/`block` 包裹在每条消息内自洽（代码块围栏逐段闭合）。
- 切分点由共享切分器 `takeTelegramChunk` 决定：优先段落边界，其次行边界；跳过 ``` 围栏内部的边界；避免把一条消息切得不足一半（防止"一行标题 + 一大段"产生碎片消息）；都不满足时在 rune 边界硬切。
- 推理内容（reason）随第一段输出；若推理本身放不下，先按同样规则切成独立的引用段落。
- 第一段编辑 placeholder，后续各段依次作为上一段的回复发送（`AllowWithoutReply`）。所有已投递消息按顺序写入 `telegramResponseResult.deliveredAll`，`delivered` 为最后一条；`commitAgentV3Session` 以全部已投递消息 ID 作为 `DeliveryReceipt.MessageIDs`，回复任意一段都能续接会话。多段回复的每一段都单独 `SaveResponse`，使用 Telegram 返回的该段消息（自身文本与投递时的回复关系）；单条回复仍以完整可见文本保存。
- 某段在 §1.1/§1.2 的重试之后仍失败即停止投递（`deliverChunks`）：
  - 还没有任何段被证明已投递（第一段就失败）时返回错误，与以前一致。
  - 已有段投递成功时**不返回错误**：已投递段作为投递凭证（`deliveredAll`/`delivered` 只含真实存在的消息），调用方照常提交会话；结果的 `partial` 记录已发送段数、总段数和已投递段原文的拼接，会话归档末尾追加 `<delivery_note>` 说明用户只看到了前几段，raw-turn 回退只保存这段可见前缀；记录 `Warn` 日志（含失败段序号 `failed_chunk`），并尽力以回复最后一条已投递段的方式发送提示「后续内容发送失败，可回复上一条继续」（提示发送失败只记 `Debug`，提示本身不计入凭证）。
  - 理由：用户已经看到这些内容，部分可见的回复必须可以续接；删除已投递段会毁掉用户已读的内容，而把整轮当失败又会让会话不提交、回复不入缓存。
- 流式（`finalize` → `deliverPlainFinal`）与非流式（`nonStreamResponseWithDelivery`）共用这一规则。

### 1.4 Rich 消息回退与本地图片内嵌

- **折叠富文本内嵌本地关键帧**：当 `<telegram_rich_message>`（包括 `<details><summary>...</summary>...</details>` 折叠块内）包含 `![说明](workspace://<相对/workspace路径>)` 时，投递层校验路径安全（仅限 `/workspace` 内 ASCII 路径与 `.jpg/.jpeg/.png/.webp`，单消息最多 10 张、单张 ≤ 5 MiB、总计 ≤ 20 MiB，防路径穿越与符号链接逃逸，并做魔数与 SHA256 校验），从当前聊天隔离 Runtime 分片读取字节后，将 Markdown 改写为 `tg://photo?id=kf_<n>` 并通过自写 `multipart/form-data`（`rich_message.media` + `attach://kf_<n>`）发送 `sendRichMessage`；所有报错严格脱敏 Bot Token 与 URL。
- **一级降级（Rich 媒体失败）**：若带 `media`/`attach://` 的 `sendRichMessage` 失败，自动剥离 `workspace://` 发出纯文本 `sendRichMessage`，再补充发送带显式 `has_spoiler: true` 遮罩的 `sendMediaGroup`（2–10 张）或 `sendPhoto`（1 张），避免 `telebot.v3` 结构体 tag 差异并保证私密画面按需点击查看。
- **二级降级（纯文本回退）**：若纯文本 `sendRichMessage` 也失败，记录 `Warn` 日志，然后把 `delivery.VisibleText` 走普通（可分段）路径投递，不再直接删除 placeholder 并报错。
- 若回退也失败，返回的错误同时包含 rich 错误与回退错误（`%w; plain fallback: %w`）。

### 1.5 流式预览

- 生成过程中累计预览若超过 4096，仅显示尾部窗口并以 `…` 开头（`tailTelegramPreview`），避免 `MESSAGE_TOO_LONG` 导致中途编辑失败。

### 1.6 Cron 报告

- `cronReportChunks` 复用同一切分器，但保持原有的 1800 rune 分段尺寸，以免改变已有报告消息数量。

## 2. 流式编辑去重与退避

`streamProcessor.editPlaceholder` 维护以下状态：

- `lastSentFormatted` / `lastSentVersion`：上次成功发送的格式化文本及当时的 `TurnContext.placeholderVer`。周期性 tick 在文本未变化且版本未变时跳过编辑。最终编辑（`force`）**不走**这条去重：placeholder 由流式预览和 `update_progress` 共用，进度文本会在流式代码路径之外覆盖它，缓存无法代表 Telegram 上的实际内容，所以最终编辑总是真正发出请求，由 Telegram 给出凭证（`message is not modified` 视为已投递，见 `telegramDeliveryProof`）。
- `TurnContext.MarkPlaceholderOverwritten()`：非流式写入方（`update_progress`、阶段标记）成功改写 placeholder 后调用，使下一次 tick 不再把相同预览文本当作已可见而跳过。
- `floodNotBefore`：收到 `tb.FloodError` 时记为 `now + RetryAfter`，在此之前的 tick 一律跳过。
- `floodBackoff`：flood 持续时有效编辑间隔翻倍（基数为配置的 `edit_interval`，至少 1s），上限 `streamingEditBackoffCap` = 10s；编辑成功后清零。
- 任何一次编辑尝试（无论成败）都会调用 `TurnContext.MarkEdited()`，避免门控每个 tick 都重新触发。
- 周期性编辑遇到非 flood 失败时，用原文 + `ModeDefault` 重试一次；遇到 flood 不重试、不等待，只记录退避。
- 最终编辑（`force`）走 §1.1 的等待重试逻辑。

## 3. 工具调用与进度 URL 展示

工具调用标签和进度消息中的完整 HTTP(S) URL，仅在展示副本中将 host 最后一个非空标签从第二个字符起替换为 `*`：例如 `https://example.com/a` → `https://example.c**/a`、`.cn` → `.c*`、`.co.uk` → `.co.u*`。协议匹配不区分大小写，不依赖公共后缀列表；userinfo、端口、路径、查询、片段及周边文本保留原样。Unicode 标签按字符处理，punycode 保留原编码表示，尾随根点保留。IP、单标签 host 和单字符末标签不变；残缺或无法识别的 URL 不猜测。

命令和 skill 标签先处理 URL，再应用原有长度截断。普通进度正文与结构化 step/detail/details 均在 MarkdownV2/HTML 格式化前处理，进度发送和编辑统一禁用网页预览。该规则仅用于展示，不是全面脱敏：原始工具参数、实际执行 URL、模型收到的工具结果、最终答复及内部进度状态均不改写。无需新增配置、挂载、环境变量、TZ 设置或数据迁移。

## 4. 测试

- `agent/streaming_delivery_test.go`：`TestStreamFinalEditRetriesOnceAfterFlood`、`TestStreamFinalEditGivesUpAfterRepeatedFlood`、`TestStreamFinalLongOutputIsSplitIntoOrderedMessages`、`TestFinalLongOutputPartialDelivery`、`TestStreamFinalRichFailureFallsBackToPlainText`、`TestNonStreamRichFailureFallsBackToPlainText`、`TestNonStreamLongOutputIsSplitIntoOrderedMessages`、`TestNonStreamFinalSendRetriesOnceAfterFlood`、`TestNonStreamFormattedFailureRetriesWithRawText`、`TestUpdateMessageSkipsUnchangedText`、`TestStreamFinalEditIgnoresStaleDedupeAfterExternalOverwrite`、`TestUpdateMessageResendsAfterPlaceholderOverwrittenHook`、`TestUpdateMessagePausesEditsUntilFloodWindowPasses`、`TestUpdateMessageBackoffDoublesUpToCap`、`TestUpdateMessageRetriesRawTextOnceAndMarksEditTime`、`TestUpdateMessageShowsTailWhenPreviewExceedsLimit`。
- `agent/format_test.go`：`TestTakeTelegramChunkPrefersParagraphsAndAvoidsCodeFences`、`TestChunkPlainTelegramTextRoundTrips`、`TestFormatTelegramChunksFormatsEachChunkSeparately`、`TestFormatTelegramChunksKeepsReasonOnFirstChunk`、`TestTailTelegramPreview`。
- `util/utils_test.go`：`TestUTF16Len`、`TestFloodRetryAfterIgnoresOtherErrors`。
