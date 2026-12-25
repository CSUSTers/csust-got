# 单独部署 Runtime

仓库里的 `docker-compose.yml` 把 Bot 和 Runtime 放在一起。这里说明另一种做法：用 [`CSUSTers/agent-runtime`](https://github.com/CSUSTers/agent-runtime) 自己的 compose 文件部署 Runtime，再让 Bot 连过去。适合下面的情况：

- 测试用的 Bot 要先换新版本的 Runtime，正式的 Bot 不受影响。
- 几个 Bot 不共用工作区、token 和资源上限。

Runtime 的全部选项、主机的要求和排查方法见它的[部署文档](https://github.com/CSUSTers/agent-runtime/blob/v0.3.0/docs/deployment.md)。

## 部署一套 Runtime

下面以名字 `runtime-a` 和 v0.3.0 为例。每套 Runtime 用一个单独的目录，配置和密钥都在里面。

1. 取得同一版本的部署文件，检查主机：

   ```bash
   git clone --branch v0.3.0 --depth 1 https://github.com/CSUSTers/agent-runtime.git runtime-a
   cd runtime-a
   bash scripts/check-host.sh
   ```

2. 写 `.env`。它只由 compose 读取，决定项目的名字、镜像和端口：

   ```bash
   cat > .env <<'EOF'
   COMPOSE_PROJECT_NAME=runtime-a
   COMPOSE_FILE=docker-compose.yml:docker-compose.fetch.yml
   DEPLOY_RUNTIME_IMAGE=ghcr.io/csusters/agent-runtime:v0.3.0
   DEPLOY_BROKER_IMAGE=ghcr.io/csusters/agent-fetch-broker:v0.3.0
   DEPLOY_LISTEN=127.0.0.1:8081
   DEPLOY_FETCH_BRIDGE=br-fetch-a
   EOF
   ```

   不需要访问外网时，`COMPOSE_FILE` 只写 `docker-compose.yml`，并跳过第 4 步。

3. 生成 token：

   ```bash
   cp deploy/runtime.env.example deploy/runtime.env
   chmod 600 deploy/runtime.env
   sed -i "s/^AGENT_RUNTIME_TOKEN=.*/AGENT_RUNTIME_TOKEN=$(openssl rand -hex 32)/" deploy/runtime.env
   ```

4. 准备 Broker 的配置和共用的密钥：

   ```bash
   cp deploy/broker.env.example deploy/broker.env
   install -d -m 0755 deploy/fetch
   docker run --rm --user 0:0 -v "$PWD/deploy/fetch:/fetch" ghcr.io/csusters/agent-runtime:v0.3.0 sh -c \
     'umask 077; head -c 32 /dev/urandom > /fetch/hmac.key; chgrp 10001 /fetch/hmac.key; chmod 0440 /fetch/hmac.key'
   ```

   在 `deploy/broker.env` 里用 `AGENT_FETCH_DENY_CIDRS` 加上自己的公网地址，再按 [Fetch 的防火墙一节](https://github.com/CSUSTers/agent-runtime/blob/v0.3.0/docs/fetch.md#防火墙)加载规则。规则里的网桥名字要和 `DEPLOY_FETCH_BRIDGE` 相同。

5. 主机启用了 AppArmor 时（`cat /sys/module/apparmor/parameters/enabled` 输出 `Y`），加载策略并写进 `.env`。AppArmor 3 的主机见[下面](#apparmor-3-的主机)。

   ```bash
   sudo install -m 0644 deploy/apparmor/agent-runtime /etc/apparmor.d/agent-runtime
   sudo apparmor_parser -r /etc/apparmor.d/agent-runtime
   echo 'DEPLOY_APPARMOR_PROFILE=agent-runtime' >> .env
   ```

6. 启动并检查：

   ```bash
   docker compose up -d --no-build --wait
   token=$(sed -n 's/^AGENT_RUNTIME_TOKEN=//p' deploy/runtime.env)
   curl -s -H "Authorization: Bearer $token" http://127.0.0.1:8081/v1/status
   curl -s -H "Authorization: Bearer $token" -H 'Content-Type: application/json' http://127.0.0.1:8081/v1/bash \
     -d '{"namespace":"check","run_id":"1","command":"pwd; fetch --check-status https://example.com/ | wc -c"}'
   curl -s -H "Authorization: Bearer $token" -H 'Content-Type: application/json' http://127.0.0.1:8081/v1/reset \
     -d '{"namespace":"check","run_id":"1"}'
   ```

   状态里 `ok`、`bash_ready` 和 `fetch_ready` 是 `true`，`bash_sandbox` 是 `namespace`，`skills_skipped` 是空的。命令输出 `/workspace` 和一个大于 0 的数字。最后一条命令删除检查用的工作区。

skill 默认放在 `runtime-a/skills`，用 `DEPLOY_SKILLS` 可以换成别的目录。几套 Runtime 可以只读挂载同一个目录，这时修改 skill 会同时影响它们。

工作区默认在 Docker 的命名卷里。命令可以写满它所在的文件系统，正式使用时用 `DEPLOY_WORKSPACES` 指向一个大小固定的文件系统，目录属于 10001:10001。需要开机挂载时，确认它在 Docker 启动之前就绪。

### AppArmor 3 的主机

Ubuntu 22.04 和 Debian 12 的 `apparmor_parser` 不接受仓库里的策略。最简单的做法是写 `DEPLOY_APPARMOR_PROFILE=unconfined`，容器就没有 AppArmor 的保护。想保留保护，就改一份策略：

1. 把 `abi <abi/4.0>,` 改成 `abi <abi/3.0>,`。
2. 删除 `userns,` 这一行。AppArmor 3 不限制用户命名空间，也不认识它。
3. 容器用 `systempaths=unconfined` 打开了完整的 `/proc`，所以在 `profile` 里加上 Docker 平时遮盖的部分：

   ```text
   deny /proc/{kcore,keys,latency_stats,timer_list,sched_debug,interrupts} rwklx,
   deny /proc/{acpi,scsi}/** rwklx,
   deny /proc/sysrq-trigger rwklx,
   deny /proc/{bus,fs,irq,sys}/** wklx,
   ```

`systempaths=unconfined` 和这份策略要一起使用。启动之后，用上面的检查确认沙箱仍然是 `namespace`。

## 让 Bot 连过去

Bot 和 Runtime 在同一台主机时，让 Bot 加入 Runtime 的网络。下面是只有 Bot 和 Redis 的 compose 文件，网络的名字是 Runtime 的项目名加 `_default`：

```yaml
services:
  bot:
    image: ghcr.io/csusters/csust-got:latest
    restart: always
    stop_grace_period: 75s
    depends_on: [redis]
    environment:
      AGENT_RUNTIME_TOKEN: ${AGENT_RUNTIME_TOKEN:?}
    volumes:
      - ./config.yaml:/app/config.yaml
      - ./logs:/app/logs
      - ./agent-sessions:/app/data/agent-sessions
    networks: [default, runtime]
  redis:
    image: redis:alpine
    restart: always
    volumes:
      - ./redis.conf:/usr/local/etc/redis/redis.conf
      - ./data:/data
    command: /usr/local/etc/redis/redis.conf
networks:
  runtime:
    name: runtime-a_default
    external: true
```

`.env` 里的 `AGENT_RUNTIME_TOKEN` 和这套 Runtime 的 `deploy/runtime.env` 相同。`config.yaml` 里：

```yaml
agent_v3:
  runtime:
    enable: true
    endpoint: "http://agent-runtime:8080"
    auth_token_env: "AGENT_RUNTIME_TOKEN"
    command_timeout: "120s"
    request_timeout: "160s"
    fetch_enabled: true # 没有部署 Broker 时是 false
```

启动 Bot 之后，在聊天里让它执行一条命令，再让它发回一个文件，确认两个方向都正常。

## 两个 Bot 各用一套

再按上面的步骤部署 `runtime-b`。这些内容每套都要不同：

| 内容 | 位置 | 不改会怎样 |
| --- | --- | --- |
| 目录 | 整个部署目录 | 互相覆盖配置和密钥 |
| `COMPOSE_PROJECT_NAME` | Runtime 的 `.env` | 第二次启动会替换第一套的容器 |
| `DEPLOY_LISTEN` 的端口 | Runtime 的 `.env` | 端口冲突，启动失败 |
| `DEPLOY_FETCH_BRIDGE` | Runtime 的 `.env`，最多 15 个字符 | 网桥冲突，启动失败。防火墙要对每个网桥都加规则，并写在同一个文件里，因为重新加载会替换整张表 |
| `AGENT_RUNTIME_TOKEN` | `deploy/runtime.env` 和对应的 Bot | 拿到一个 token 就能访问两套 |
| `DEPLOY_WORKSPACES`（设置了的话） | Runtime 的 `.env` | 一个工作区目录只能给一个 Runtime 使用 |

- 每个 Bot 只加入自己那套 Runtime 的网络，所以两边都可以用 `http://agent-runtime:8080`。一个 Bot 同时加入两个网络时，这个名字会指向其中任意一个。
- 两套 Runtime 的上限各算各的。小主机上要保证它们加起来不超过实际的内存，用 `DEPLOY_MEMORY` 调小，或者用 `cgroup_parent` 放进同一个有总上限的 slice。
- 两套可以是不同的版本，但是同一套里的 Runtime 和 Broker 必须相同。升级到 0.3.0 之前先升级 Bot，见[部署检查清单](deployment_checklist.md#agent-runtime-030部署与配置)。

## 把已有的 Bot 换到新的 Runtime

1. 备份 Bot 的 `config.yaml`、compose 文件，以及旧 Runtime 的工作区。
2. 部署新的 Runtime，先单独做完上面的检查。
3. 停止要切换的 Bot，按 Runtime 的[备份一节](https://github.com/CSUSTers/agent-runtime/blob/v0.3.0/docs/deployment.md#备份)复制工作区，保留属主、权限和修改时间。Bot 停着的时候复制，才不会漏掉文件。不需要旧文件时可以跳过。
4. 修改 `endpoint`、token 和 `request_timeout`，让 Bot 加入新的网络，只重新创建这个 Bot。
5. 看 Bot 的启动日志，再在聊天里测试命令和发送文件。

工作区由 Bot 的用户名、平台和聊天决定，换 Runtime 之后不变，所以复制过去的文件可以直接使用。

## 部署与配置

| 键名 / 路径 | 类型 | 默认值 | 不配置时的行为 | 需要挂载 / 环境变量 / TZ |
| --- | --- | --- | --- | --- |
| `agent_v3.runtime.endpoint` | Bot 配置项 | 示例是 `http://agent-runtime:8080` | 使用同一个 compose 里的 Runtime | Bot 要在 Runtime 的网络里 |
| `agent_v3.runtime.auth_token_env` | Bot 配置项 | 示例是 `AGENT_RUNTIME_TOKEN` | 从这个环境变量读取 token | 环境变量 |
| `agent_v3.runtime.request_timeout` | Bot 配置项 | `command_timeout` 加 40 秒 | 使用默认值 | 无 |

没有新增配置项。不依赖 TZ，不改变 Redis 数据。已有部署不需要迁移，可以继续让几个 Bot 共用一套 Runtime。

### 回滚方式

- 把 Bot 的 `endpoint`、token 和网络换回旧的 Runtime，重新创建 Bot。旧的 Runtime 和工作区要保留到确认不再需要为止，切换之后写入新工作区的文件不会同步回去。
