# 部署检查清单

一页纸：给升级 dev 镜像的运维，和改了部署面的 PR 作者。规则本身在 `AGENTS.md`「部署文档随功能走」，PR 勾选项在 `.github/PULL_REQUEST_TEMPLATE.md`。

## 运维：升级新 dev 镜像前

逐项对照 `git log <当前版本>..<目标版本> -- config.yaml docs/ docker-compose.yml Dockerfile`，以及各 PR 描述里的「部署影响」段。

| 检查项 | 看哪里 | 不做会怎样 |
| --- | --- | --- |
| 新增 / 改名 / 删除的配置键 | 目标版本 `config.yaml` 与各 `docs/<feature>.md`「部署与配置」段的 diff | 新键按默认值运行（行为可能变化）；被删或改名的旧键启动时以 warning 记入日志，功能静默失效 |
| 新增挂载 | `docker-compose.yml` `volumes`、`Dockerfile` `VOLUME`、功能文档 | 数据落在容器可写层，重建容器即丢；bind 挂载 `create_host_path: false` 时宿主目录不存在直接启动失败 |
| 新增 / 必填环境变量 | `docker-compose.yml` `environment`（`${VAR:?...}` 为必填）、功能文档 | 必填项缺失 Compose 拒绝启动；可选项缺失按默认值运行 |
| 时区（TZ）依赖 | 功能文档是否声明依赖本地时间（cron、定时清理、日期格式化） | 镜像默认 `TZ=Asia/Shanghai`，Compose 用 `BOT_TZ` 覆盖；与 Redis 中已存的时间戳口径不一致会导致任务错时或重复触发 |
| Redis key 布局与策略 | 功能文档中的 key 前缀、TTL；`redis.conf` 的 `maxmemory-policy`（当前 `allkeys-lfu`）与 `save` 规则 | key 布局变更需要迁移或双读，否则旧数据不可见；`allkeys-lfu` 下无 TTL 的 key 也可能被淘汰，不要把它当持久存储 |
| 后台任务与关停优雅期 | 功能文档中的队列 / 定时任务说明、`docker-compose.yml` 的 `stop_grace_period`（默认 `75s`，须大于 `agent_v3.shutdown_grace` 默认 `60s`） | 多实例共用一个 Redis scope 时重复执行；需要共享卷的任务见对应文档的锁要求；编排层 `stop_grace_period` 小于 `shutdown_grace` 会在 drain 完成前被 `SIGKILL` |
| 自动更新器（Watchtower 等） | 该部署是否对 `ghcr.io/csusters/csust-got:latest` 启用了自动拉取 | 新镜像会在无人值守时上线，上面所有项都没人检查。要么关掉 bot 服务的自动更新、钉住 tag，要么确认每个合入 dev 的 PR 都带了部署文档 |
| 回滚路径 | 目标版本每个「部署与配置」段的「回滚方式」 | 不知道回滚后旧版本能否读新 key 布局 / 新挂载内的数据 |

升级后看启动日志：有未知配置键 warning（`unknown config key`，覆盖 `config.yaml` 与 `custom.yaml` 的整棵配置树，路径形如 `log.max_size_mbb`、`agents[0].typo`；读取但未实现的键记为 `config key is read but not implemented`；这些 warning 在配置加载时收集、日志初始化后紧接着输出，位于启动日志开头），先对照文档确认是文档漏写还是键已删除，再决定是否清理 `config.yaml`。

## 近期配置与容器部署变更

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `listen`、`message.fake_ban_in_cd`、`meili.enabled`、`meili.index_prefix`、`agents[].model.features.white_list` | 已移除的未生效配置键 | 无 | 不再定义；旧 `config.yaml` 若保留，启动时仅记入无害的 `unknown config key` warning，不影响运行 | 无 |
| `agents[].model.features.image` | 配置项 | `false`（仓库示例 `&main_model` 设为 `true`） | 省略时模型不启用识图能力；仓库示例已与 `agents[0].features.image: true` 对齐，开箱支持视觉输入 | 无 |
| `config.yaml` | 配置文件 | 可选 | 缺失时不再中断，继续合并 `custom.yaml` 与 `BOT_*` 环境变量（支持纯环境变量启动）；`get_voice.meili` 亦可在全局 `meili.address` 为空时独立工作 | 可选挂载 |
| `docker-compose.yml`（`ghcr.io/csusters/csust-got:latest`、`stop_grace_period: 75s`、移除未用端口 `7777:7777`） | Compose | `ghcr.io/csusters/csust-got:latest`、`stop_grace_period: 75s` | 默认预留大于 `agent_v3.shutdown_grace`（`60s`）的优雅关停窗口；不再暴露未监听的 `7777` 端口 | 无 |
| 仓库示例 `config.yaml` 的取值（2026-12-25 按 dev bot 实际配置更新） | 示例取值 | 键的程序默认值不变；示例改为启用 `cron-runner` 与 `/mc`，并调整超时、步数、并发和内置工具 | 挂载自己 `config.yaml` 的部署不受影响；只用 `custom.yaml` 或 `BOT_*` 覆盖镜像内置示例的部署会随新镜像改用新取值，不想要的项请在 `custom.yaml` 中写明。其中 `custom.yaml` 自带 `agents` 列表但没有 `cron-runner` 时，须加上 `agent_v3.cron.runner_agent: ""`，否则启动失败 | 无 |

### 对已有部署的迁移步骤

1. 升级前：如仍使用旧镜像名 `csust/csust-got:latest` 或手动编排，请切换至 `ghcr.io/csusters/csust-got:latest` 并设置 `stop_grace_period: 75s`（大于 `agent_v3.shutdown_grace`）。
2. 升级后：检查启动日志，按需从 `config.yaml` / `custom.yaml` 清理上述已移除的未生效键；如使用支持视觉的模型，确认 `agents[].model.features.image: true` 与 `agents[].features.image: true` 已同时开启。

### 回滚方式

- 回滚到旧版本镜像后，上述已移除键本就不生效，清理或保留均不影响旧版本。

## Bash 沙箱：部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `AGENT_RUNTIME_BASH_SANDBOX` | Runtime 环境变量 | `auto` | 启动探测 `namespace`，不可用时回退 `proot`。显式指定任一后端时不回退 | 可选 |
| `AGENT_RUNTIME_BASH_LANDLOCK` | Runtime 环境变量 | `auto` | 在 `namespace` 中按探测结果启用 Landlock；`off` 关闭，`required` 要求两者均可用，禁止回退 | 可选 |
| `AGENT_RUNTIME_CONFIG_FILE` | Runtime 环境变量 | 未设置 | 不读配置文件 | 可选，只读挂载 JSON，传容器内绝对路径 |
| `agent_v3.runtime.required_bash_sandbox` | Bot 配置项 | `""` | 不限制后端；设为 `namespace` 或 `proot` 时，每次 Bash 前检查实际后端，不匹配则拒绝执行 | 无 |

Runtime 启动时按内置默认值、JSON、显式环境变量的顺序逐项覆盖。使用文件时，在 `agent-runtime.volumes` 加 `./config.json:/runtime/config.json:ro`，设置 `AGENT_RUNTIME_CONFIG_FILE=/runtime/config.json`。文件须为不超过 64 KiB 的普通文件，仅支持 `{"bash_sandbox":"namespace","bash_landlock":"auto"}` 中的两个键。配置无效或 `proot` 搭配 `required` 会使启动失败。本功能不依赖 TZ，不改变 Redis 数据。

### 升级与验收

1. 更新 Runtime 子模块并保留 cgroup v2 委派。Compose 已为 UID 10001 的 Runtime 启用 [Seccomp 配置](../deploy/agent-runtime-seccomp.json)，保留 `cap_drop: [ALL]` 和 `no-new-privileges:true`。外层允许助手创建命名空间、挂载并切换根目录，保留 PRoot 所需的 `ptrace`；`namespace` 在执行命令前再次用 Seccomp 禁止跟踪、跨进程内存访问和挂载。
2. Ubuntu 24.04+ 若 AppArmor 限制非特权用户命名空间，先执行 `sudo apparmor_parser -r deploy/apparmor/agent-runtime`，再向 `agent-runtime.security_opt` 追加 `apparmor=agent-runtime`。该[策略](../deploy/apparmor/agent-runtime)按默认挂载路径限制沙箱初始化；持久部署需将策略放入 `/etc/apparmor.d/` 随主机加载。
3. 执行 `docker compose up -d --build agent-runtime`，通过控制网络鉴权请求 `GET /v1/status`，确认 `ok`、`bash_ready` 为真，再用 `POST /v1/bash` 执行 `pwd`，应返回 `/workspace`。后端不可用时 `bash_sandbox=unavailable`，检查 `readiness_error`。

`bash_sandbox` 是实际后端；新增的 `bash_sandbox_configured` 是配置值，`bash_sandbox_fallback_reason` 说明回退原因。`bash_sandbox_landlock_policy`、`bash_sandbox_landlock_abi`（大于 0 表示启用）、`bash_sandbox_landlock_error` 报告 Landlock 探测结果。`bash_sandbox_ptrace_blocked` 在 `namespace` 下为真，在 `proot` 下为假。无回退或错误时省略相应原因字段；严格 JSON 客户端应允许未知字段。

### 回滚到 PRoot

默认策略下执行 `AGENT_RUNTIME_BASH_SANDBOX=proot docker compose up -d --force-recreate agent-runtime`，再验证状态和 `pwd`。若曾强制 Landlock，需同时设 `AGENT_RUNTIME_BASH_LANDLOCK=auto`；若 Bot 强制 `namespace`，先清空 `required_bash_sandbox` 并重启 Bot。启用 Fetch 的部署沿用原有 Compose 覆盖文件和 profile。

## PR 作者：改了部署面要做什么

1. 在对应 `docs/<feature>.md` 增加或更新「部署与配置」段，使用下方模板。
2. 同步更新仓库内的 `config.yaml` 示例（新键带默认值或注释）。
3. 若涉及挂载 / 环境变量，同步更新 `docker-compose.yml`（必要时 `Dockerfile`）。
4. 在 PR 描述勾选模板里的部署检查项，并在「部署影响」段写明升级前要做什么、怎么回滚。
5. 改键名或删键时，在本地用旧 `config.yaml` 启动一次，确认 warning 日志指向正确的键。

## 「部署与配置」段模板

复制到 `docs/<feature>.md`。每一行一个键 / 挂载 / 变量；没有的列写「无」，不要留空。

```markdown
## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `feature.enabled` | 配置项 | `false` | 功能关闭，不注册 handler | 无 |
| `feature.directory` | 配置项 | `./data/feature` | 使用默认目录 | 需要挂载：多实例须为同一共享卷 |
| `/app/data/feature` | 挂载 | 无 | 数据写入容器可写层，重建即丢 | 需要挂载 |
| `FEATURE_TOKEN` | 环境变量 | 无（必填） | 启动失败 | 需要环境变量 |

Redis key：`<prefix>:feature:c<chatID>`，TTL `24h`；无 TTL 的 key 请注明依赖 `maxmemory-policy`。

时区：是否依赖 `TZ`，依赖的话影响哪些行为。

### 对已有部署的迁移步骤

1. 升级前：
2. 升级后：

### 回滚方式

- 回滚到 `<版本>` 后，新 key / 新目录内的数据如何处理（可忽略 / 需手动清理 / 旧版本会误读）。
```
