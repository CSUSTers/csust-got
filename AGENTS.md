This repo is a modern Telegram bot for CSUST built with Go 1.27+, featuring AI chat and comprehensive permission controls.

## Architecture Overview

### Core Components
- **Entry Point**: `main.go` (plus `middleware.go` and `agent_dispatch.go`) - Initializes all services, registers handlers, and configures middleware chain
- **Bot Framework**: `gopkg.in/telebot.v4` - All commands registered via `bot.Handle()`
- **Configuration**: `config.yaml` → structs in `config/` → global `config.BotConfig`
- **Data Layer**: `orm/` - Redis-based persistence (NOT a SQL ORM); stores chat state, user lists, caches
- **Queue System**: `store/` - Background task processing (message deletion)
- **Feature Packages**: `agent/` (package `agentv3`), `restrict/`, `base/`, `inline/`

### Middleware Pipeline
All requests flow through this ordered chain (registered in `initBot()` in `main.go`, implemented in `middleware.go`):
```go
middleware.Recover() → loggerMiddleware → skipMiddleware → blockMiddleware →
normalizeThreadMiddleware → chatFlagsMiddleware → fakeBanMiddleware → rateMiddleware →
noStickerMiddleware → shutdownMiddleware → messageStoreMiddleware → byeWorldMiddleware → mcMiddleware
```
**Key Insight**: Middleware order matters! `blockMiddleware` must run before permission checks, and `chatFlagsMiddleware` batches Redis chat/member flags before downstream middlewares.

### Handler Registration Patterns
1. **Static Commands**: `bot.Handle("/hello", base.Hello)` in `registerBaseHandler()` (`main.go`)
2. **Dynamic Agent Commands**: Generated from top-level `agents:` entries in `config.yaml` by `registerAgentConfigHandler()` (`agent_dispatch.go`)
3. **Regex Triggers**: Initialized via `initAgentRegexHandlers()` and matched in `customHandler()` (`agent_dispatch.go`)
4. **Event Handlers**: `OnUserJoined`, `OnPhoto`, `OnAudio`, `OnVideo`, `OnVoice`, `OnVideoNote`, `OnDocument`, etc. in `registerEventHandler()` (`main.go`); `OnSticker` (private-chat sticker download), `OnText`, `OnEdited`, and `OnEditedChannelPost` are registered in `registerBaseHandler()` (`main.go`)

### Command Scope Helpers (util/utils.go)
- `util.PrivateCommand(handler)` - Only in private chats
- `util.GroupCommand(handler)` - Only in group chats
- `util.GroupCommandCtx(handler)` - Group-only with context tracking

### Redis Key Patterns (orm/redis.go)
- `wrapKey(key)` - Adds global prefix
- `wrapKeyWithChat(key, chatID)` - `prefix:key:c<chatID>`
- `wrapKeyWithUser(key, userID)` - `prefix:key:u<userID>`
- `wrapKeyWithChatMember(key, chatID, userID)` - Combined scoping

### Async Task Queues (store/)
- `TaskQueue[T]` interface: `Push()`, `Cancel()`, `fetch()`, `process()`
- Example: `ByeWorldQueue` for delayed message deletion
- Background goroutines: `store.InitQueues(ctx, bot)` (stopped via `store.CloseQueues()`)

### Agent Configuration (`config/`)
- Top-level `agents:` entries define models, templates, command/regex/reply triggers, filters, and output settings.
- Each enabled entry is compiled at startup by the `agentv3` package.
- Agent options support configured tools, subagents, and skill configuration.
- Global `agent_v3` settings control the Runtime, memory, prompt cache, trace output, built-in skills, and SearXNG.

## Development Workflows

### Adding a New Command
1. Define handler: `func MyHandler(ctx telebot.Context) error { ... }`
2. Register in `main.go`: `bot.Handle("/mycommand", MyHandler)` or use scope helper
3. Add config if needed: struct in `config/`, read in `readConfig()`, validate in `checkConfig()`
4. Write tests: `myfeature/handler_test.go` using `github.com/stretchr/testify`

### Adding an Agent Configuration
1. Add an entry under top-level `agents:` in `config.yaml` with its model, prompts, and triggers.
2. Enable `agent_v3` and the entry's `agent` settings as required. Startup compiles enabled agents and `registerAgentConfigHandler()` registers command triggers.
3. Test a command trigger first, then enable regex or reply triggers.
4. Templates receive parsed message context with preserved link entities.

### Build & Test Commands
```bash
make deps      # Download dependencies
make build     # Build executable → ./got
make test      # Run tests with race detector
make fmt       # Format with gofmt + golangci-lint
make deploy    # Build with version info from git
make run       # Deploy + execute
```

### Testing Patterns
- Use `require.*` from testify for assertions
- Table-driven tests: `tests := []struct { args, want }{ ... }`
- See `base/encode_test.go`, `inline/*_test.go` for examples

## Project-Specific Conventions

### Error Handling
- Use `util.SendMessageWithError()` / `util.SendReplyWithError()` for Telegram sends
- Log errors via `log.Error()` from `csust-got/log` (zap wrapper)
- Middleware: return `nil` to halt chain silently, return `error` to trigger `OnError` handler

### Message Utilities (util/utils.go)
- `SendMessage()` / `SendReply()` - Auto-log errors, return message
- `DeleteMessage()` - Safe deletion with error logging
- `GetName(user)` - Format full name from Telegram user
- `CanRestrictMembers(chat, user)` - Check admin permissions

### Config Loading (config/config.go)
- `InitConfig("config.yaml", "BOT")` - Loads file + env vars with `BOT_*` prefix
- Viper merges: `config.yaml` (optional; missing file falls through cleanly) < `custom.yaml` < env vars
- Special lists: `orm.LoadWhiteList()`, `orm.LoadBlockList()` from Redis

### Code Style Notes
- **Do NOT** add package-level comments or excess inline comments (CI enforced)
- Prefer `zap.String()`, `zap.Int64()` for structured logging
- Use `lo` (samber/lo) for functional patterns: `lo.Map`, `lo.Filter`, `lo.FlatMap`

## Key Integration Points

### AI Agent Module (`agent/`, package `agentv3`)
`main.go` imports the package as `agentv3 "csust-got/agent"`. There is one Agent v3 runtime path and no legacy chat fallback.

#### Agent Request Flow
1. `handleAgentConfig()` selects a compiled enabled agent, then `agentv3.Chat()` runs `ProcessFilters()`.
2. The agent parses input and message context, preserving Telegram link entities and reply history, then renders configured templates and the Agent v3 stable prefix.
3. Eino creates the model and `CustomAgent` executes the compiled agent. Its tools can include fixed remote Runtime tools, built-in tools, subagents, and skills.
4. Agent v3 manages chat-scoped memory, prompt-cache state, trace data, and built-in SearXNG guidance. Runtime tools call the configured remote Runtime, whose code is in the repository `CSUSTers/agent-runtime`.
5. The agent hands in its answer with the shell command `bot submit`, which the built-in skill `submit` describes (`agent/bot_command.go`, `agent/submit.go`): text, files, and optional rich Markdown go out together and the turn ends. `agent/streaming.go` sends text in the configured Markdown or HTML format and streams it only if built-in skills are off.

#### Extending the Agent
1. Add filters in `agent/filter.go` and register their configuration handling there.
2. Update Agent v3 context/template construction in `agent/agentv3_context.go` when a new prompt field is necessary.
3. Give a built-in skill a `run` function to make it a command of `bot` in the shell (`agent/bot_command.go`). `load_skill` only returns instructions.
4. Update `agent/submit.go`, `agent/format.go`, `agent/streaming.go`, or `agent/rich_message_media.go` for output behavior.

## Pull Request Guidelines
1. **Base branch**: Always create PRs against `dev` (not `master`)
2. **Pre-commit**: Run `make build && make fmt && make test`
3. **Code review**: No style complaints (gofmt/golangci-lint handles it)
4. **Deployment docs**: Follow the checklist in `.github/PULL_REQUEST_TEMPLATE.md`; see 部署文档随功能走 below

## 部署文档随功能走
运维不应靠读 Go 源码才能知道一个版本怎么配置。凡是改变部署面的 PR，部署文档必须在同一个 PR 内落地。

1. **触发范围**：新增或修改配置项、挂载、环境变量、时区（TZ）依赖、Redis key 布局或后台任务的 PR，必须同步更新对应 `docs/<feature>.md` 的「部署与配置」段（没有则新增）。
2. **该段必须包含**：键名与路径、默认值、不配置时的行为、是否需要挂载 / 环境变量 / TZ、对已有部署的迁移步骤、回滚方式。表格模板见 `docs/deployment_checklist.md`。
3. **`config.yaml` 示例同步更新**：新键必须出现在仓库内的 `config.yaml` 示例中，并带默认值或注释。
4. **PR 描述勾选部署检查项**：按 `.github/PULL_REQUEST_TEMPLATE.md` 填写，未勾选或勾选不实视为未完成。
5. 启动时未知配置键会以 warning 记录到日志。运维据此发现"代码已删、文档未改"或"文档写了、代码不认"的不一致，PR 作者在改键名时同样要检查这类告警。
