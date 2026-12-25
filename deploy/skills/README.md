# dev bot 的 skill 归档

这里存放 dev bot 实际使用的 skill，取自服务器 2026-12-25 15:40（Asia/Shanghai）的版本，对应 `bot submit` 写法。只是归档：改这里不会改服务器，改了服务器也要手动同步回来。

| 目录 | 服务器上的位置（相对部署目录） | 挂载到 |
| --- | --- | --- |
| `bot/` | `bot-skills/` | Bot 的 `/app/skills`（`agent_v3.skills.root`） |
| `runtime/` | `skills/` | Runtime 的 `/runtime/skills`，沙箱里是 `/skills`（`agent_v3.skills.runtime_global`） |

同名时 `bot/` 优先。加载规则见 [`skills/README.md`](../../skills/README.md)；内置的 `submit`、`token-usage` 等编译在程序里，不在这里。

## 包含的 skill

| skill | 用途 | 依赖 |
| --- | --- | --- |
| `bot/content-analysis` | 总结和分析正文、链接、图片 | Runtime fetch |
| `bot/exa-search` | 联网搜索 | `runtime/web-research/exa_mcp.pl` 和 Exa MCP 服务 |
| `bot/media-asr` | 音视频转写、关键帧、受控下载 | `runtime/media-asr/asr_client.pl` 和 media-asr 服务 |
| `bot/pastebin` | 把内容贴到 ipfS3 Pastebin，得到公开链接 | Runtime fetch |
| `bot/web-research` | 检索流程和来源核对 | `bot/exa-search` |
| `runtime/repo-inspect` | 工作区内的代码搜索示例 | 无 |

Exa MCP 和 media-asr 是单独部署的服务，代码和密钥都不在这里。客户端脚本通过 Unix socket（`.exa-mcp/exa.sock`、`.asr-sidecar/asr.sock`）连接它们，socket 由服务运行时创建，没有归档。

prod bot 用的是另一套文案（版本较旧，没有 `bot submit`），不要把 `bot/` 整个复制过去；`bot/pastebin` 不依赖版本，两边通用。

## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `bot-skills/pastebin/SKILL.md` | 挂载目录内的文件 | 无 | Bot 没有这个 skill，其他功能不变 | 沿用 `bot-skills` 的只读挂载 |
| `agent_v3.runtime.fetch_enabled` | 配置项 | `false` | `pastebin` 无法上传 | 需启用 Fetch Broker |

- **迁移：** 把 `bot/pastebin/` 复制到部署目录的 `bot-skills/`，然后重启 Bot。skill 只在启动时读取。
- **回滚：** 移走 `bot-skills/pastebin/` 并重启 Bot。已经贴出去的内容不会因此消失。
