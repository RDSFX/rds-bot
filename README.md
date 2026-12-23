# rds-bot

[使用说明](docs/使用说明.md) · [配置说明](docs/配置说明.md) · [事件树](docs/事件树.md) · [数据库结构](docs/数据库结构.md)

面向个人和小群的 Go 多 Agent 聊天 Bot，通过 NapCat 的 OneBot v11 正向 WebSocket 收发消息，对接 OpenAI 兼容协议模型接口，使用 PostgreSQL 保存会话、工具调用与发送记录。

---

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [docs/使用说明.md](docs/使用说明.md) | Windows 部署、PostgreSQL 初始化、Bot 启停、备份与常用只读查询 |
| [docs/配置说明.md](docs/配置说明.md) | `.config/` 与 `.config/.agent/` 下所有配置文件的逐字段说明与当前默认值 |
| [docs/事件树.md](docs/事件树.md) | 消息入站、多 Agent 路由、会话调度、共享能力执行与发送回执全链路 |
| [docs/数据库结构.md](docs/数据库结构.md) | PostgreSQL 九张统一业务表与字段含义（含梗库 `memes` 表） |

---

## 配置目录

运行配置统一放在 [.config](.config/)（UTF-8 编码），逐字段说明见[配置说明](docs/配置说明.md)：

- [app.json](.config/app.json)：PostgreSQL 连接、本地数据目录与实时日志面板地址。
- [onebot.json](.config/onebot.json)：NapCat 正向 WebSocket 地址与 `access_token`。
- [access.json](.config/access.json)：私聊、群、用户白名单与管理员列表。
- [tools.json](.config/tools.json)：公共工具基础设施（`web_provider` 联网/ASR 渠道与 `skills_dir` 技能目录）；具体工具与主机能力由各 Agent 的 `capabilities.json` 独立开关。
- [limits.json](.config/limits.json)：全局并发、队列、总超时、独立识图超时、输入/工具字节上限及 Agent 参数缺省值。
- [.agent/](.config/.agent/)：**多 Agent 路由与配置中心**：
  - [routing.json](.config/.agent/routing.json)：配置私聊（`private`）、群聊 `@Bot`/引用 Bot（`mention`）和群聊非 `@` 旁听（`ambient`）默认走的 Agent，并支持按群号（`groups`）单独覆盖。
  - 每个子文件夹（如 [task/](.config/.agent/task/)、[social/](.config/.agent/social/)）是一个独立设计的 Agent，包含：
    - `config.json`：基本参数配置（必填默认供应商与模型、超时、不限最高次数的步数配置、上下文预算、字数上限、限流与影子模式等）。
    - `capabilities.json`：公共能力开关配置（执行模式、引用/语音/识图、联网/萌娘/短码/时间/回溯、技能/文件/附件/Shell、梗库等）。
    - `prompt.md`：该 Agent 的专属系统提示词（决定人格与回复风格）。
    - 可选模板文件（如 `02_nightly_review_prompt.md`，用于每日 03:00 夜间复盘更新数据库 `memes` 梗库表）。
- [.provider/](.config/.provider/)：`default.json`、`no_vision_models.json`、`.chat/`（聊天渠道）、`.image/`（生图渠道配置存储区域）与 `.cache/`（模型缓存）。
- [.skills/](.config/.skills/)：skill 依赖配置文件的存储区域；标准流程 skill 存放在 [skills/](skills/) 下。
- [vision_prompt.md](.config/vision_prompt.md)：公共独立识图系统提示词。
- [listed_models_manual.yaml](.config/listed_models_manual.yaml) / [listed_models.yaml](.config/listed_models.yaml)：`/provider` 展示清单（优先读取前者，不存在时展示后者，不直接读取 `.provider/.cache/`）。

> 聊天与生图渠道均使用文件名（不含 `.json`）作为渠道名，配置中不写 `name`。默认模型取自 `default.json` 中 `chat` 指定渠道缓存的首个模型（按模型名排序）。

---

## 快速开始

Windows 部署与数据库建表步骤见[使用说明](docs/使用说明.md)。源码运行需 Go 1.26+：

```powershell
go run ./cmd/bot -config .config -check
go run ./cmd/bot -config .config
```

- `-config` 指定配置目录（默认 `.config`）；`-check` 仅校验本地配置、多 Agent 路由与全部 Agent 的能力注册后退出。
- 模型渠道基于 **OpenAI 兼容协议**：目录通过 `GET <base_url>/models` 获取，对话请求发送至 `POST <base_url>/chat/completions`（仅发送 `model`、`messages` 与存在工具时的 `tools`，不发送输出 token 上限参数）。
- 启动后提供轻量实时日志面板（默认 `127.0.0.1:18080`，可在 `app.json` 修改或设为 `"off"` 关闭），日志自动标注当前执行的 `agent`。

---

## 多 Agent 架构与公共能力

项目将所有输入预处理与工具能力抽离为公共能力层（见 [capabilities.go](internal/app/capabilities.go) 与 [agent_config.go](internal/app/agent_config.go)），任何在 `.config/.agent/` 下新增的 Agent 文件夹都只需编写 `prompt.md`、选择 `capabilities.json` 能力开关与 `config.json` 参数即可复用全部能力：

- **两种执行模式（`decision_mode`）**：
  - `false`（直接回复模式，如预置 `task`）：每次触发直接执行多步工具循环并分块发送（清理 Markdown），持久化至 `tasks` / `messages` / `deliveries`。
  - `true`（决策模式，如预置 `social`）：从统一 `messages` 表加载同会话同代历史时间线，通过 `submit_decision` 提交 `silent` / `wait` / `say`，支持单行字数限制、重复过滤、60 秒持久化限流与 `shadow_mode` 影子试运行，统一记录至 `decisions`（附 `agent` 与 `route` 字段）。
- **公共预处理能力**：引用消息还原（`quote`、`get_msg` 含卡片解析）、语音自动转写（`audio`、`get_record` + `/tools/asr`）、图片统一处理（`vision`、最多 4 张、常规 5 MiB / GIF 原样直传 20 MiB、复用 `vision_prompt.md` + `vision_cache` + `vision_seconds`）在所有 Agent 间统一复用。
- **公共工具能力**：`web_search`、`web_fetch`、`moegirl_search`、`current_time`、`short_url`、`recall_tool_result`、`transcribe_audio`、`understand_image`、`read_skill`、`list_dir`/`read_file`/`write_file`（`file_tools`）、`attach_file`、`run_command`（`run_skill` 与 `shell` 独立授权）、以及 `memes`（从 PostgreSQL `memes` 表按需命中注入、`save_meme` 工具与可选每日 03:00 离线复盘）均可按需为任意 Agent 单独开启或关闭。
- **灵活路由（`.config/.agent/routing.json`）**：
  - `private`：私聊走的 Agent（默认 `"task"`）。
  - `mention`：群聊 `@Bot` 或引用 Bot 消息走的 Agent（默认 `"task"`）。
  - `ambient`：群聊非 `@` 普通消息走的 Agent（默认 `""` 关闭；设为 `"social"` 可全局开启旁听，或设为直答 Agent 实现免 `@` 直答）。
  - `groups`：按群号覆盖 `mention` 与 `ambient`（省略字段继承全局默认，显式设为 `""` 表示该群关闭对应路由）。
- **社交旁听试运行**：在 `.config/.agent/social/config.json` 中设 `"shadow_mode": true`，并在 `.config/.agent/routing.json` 的 `ambient` 或 `groups.<群号>.ambient` 指定 `"social"`（群号需同时在 `access.json` 名单内），通过 `-check` 启动；确认决策效果后再将 `shadow_mode` 改为 `false`。

---

## 指令

| 指令 | 行为 |
| --- | --- |
| `/help` | 查看全部可用指令说明 |
| `/provider` | 查看各 Agent 当前模型（默认 / 已切换），并优先按 `listed_models_manual.yaml` 展示模型列表（不存在时展示 `listed_models.yaml`，编号 `1, 2, 3...`） |
| `/provider refresh` | 管理员逐个刷新聊天渠道缓存（单渠道超时 20 秒），同步更新 `listed_models.yaml`、刷新各 Agent 绑定渠道的密钥/地址并清理失效的会话模型覆盖 |
| `/provider [Agent名] <序号\|ID>` | 管理员按会话切换指定 Agent 的模型（支持列表编号或稳定哈希 ID；省略 Agent 名时默认切换当前聊天的主路由 Agent，持久化至 `sessions.agent_presets`） |
| `/provider <Agent名> reset` | 管理员将当前会话指定 Agent 恢复为该 Agent 在 `config.json` 中配置的默认模型（也可写 `default`） |
| `/stop` | 管理员停止当前会话执行并清空等待队列 |
| `/new` | 管理员开始新会话（保留当前模型，同步重置本群社交上下文代数） |
| `/meme list` / `/meme del <关键词>` | 管理员查看或删除当前聊天对应 Agent 在数据库 `memes` 表中的梗库条目 |

> 群聊中使用上述指令无需 `@Bot` 或引用 Bot；私聊用户可执行所有指令。

---

## 公共工具与技能

公共能力由 [capabilities.go](internal/app/capabilities.go)、[tools.go](internal/app/tools.go)、[services.go](internal/app/services.go)、[local_tools.go](internal/app/local_tools.go) 与 [interaction_moegirl.go](internal/app/interaction_moegirl.go) 提供，按各 Agent 的 `capabilities.json` 按需挂载。

| 工具 | 对应能力开关 | 使用方式 |
| --- | --- | --- |
| `recall_tool_result` | `recall_tool_result` | 按 `task_id`、`call_id` 与字节偏移 `offset` 读取历史工具输出（含归档文件，直接回复模式生效） |
| `current_time` | `current_time` | 输入 IANA 时区 `timezone`，返回当地日期时间 |
| `short_url` | `short_url` | `encode` / `decode` 单个或批量 URL 短码（持久化于 `short_urls` 表） |
| `web_search` | `web_search` | 传入 `query` 调用 `POST /tools/search`（同时开启 `short_url` 时自动附带 `[可用短码]`） |
| `web_fetch` | `web_fetch` | 传入 `url` 调用 `POST /tools/fetch` 读取网页正文 |
| `moegirl_search` | `moegirl_search` | 查询萌娘百科 ACGN/词条/热梗摘要（只读） |
| `save_meme` | `memes` | 将词条或新梗录入 PostgreSQL `memes` 表（按当前 Agent 隔离） |
| `transcribe_audio` | `audio` | 转写任务目录内音频，或省略参数读取本轮已转写的 QQ 语音 |
| `understand_image` | `vision` | 传入 `question`，调用 `default.json` 的 `vision` 渠道与 `vision_prompt.md` 解读本轮图片（直接回复模式生效） |
| `read_skill` | `read_skill` | 按 `name` 读取 `skills/` 下对应技能的 `SKILL.md` 说明，附带脚本入口提示并在启用工作区能力时自动将 `assets/` 资源复制到当前任务目录 |
| `list_dir` / `read_file` / `write_file` | `file_tools` | 在本轮临时任务目录内读写文件（`write_file` 可设 `attach: true` 作为附件发送） |
| `attach_file` | `attach_file` | 将当前任务目录内已存在的图片或文件（如技能 `assets/` 资源）作为附件发送（自动去重、最多 8 个，支持纯附件回复） |
| `run_command` | `run_skill` / `shell` | `run_skill: true` 允许执行已登记或自动发现的 Python 技能脚本；`shell: true` 额外开放 `command` 执行受独立 ≤45 秒超时保护的 PowerShell / sh 命令 |
| `submit_decision` | `decision_mode` | 决策模式内置工具，提交 `silent` / `wait` / `say` 决策（`target` 兼容整数与数字字符串） |

- **`web_provider`**：在 `tools.json` 引用 `.provider/.chat/` 下的官方 DeepSeek 渠道（如 `o_deepseek`），供 `web_search`、`web_fetch` 与语音转写共用地址与密钥轮询（单次超时 30 秒，留空则全局关闭这三项）。
- **技能与环境**：[skills/](skills/) 存放标准流程 skill，[.config/.skills/](.config/.skills/) 存放 skill 依赖配置（通过 `RDS_SKILLS_CONFIG` 传入脚本）；运行优先使用 `skills/.venv`，未创建时回退至系统 `python`。
- **回复格式**：直接回复模式在发送前自动清理 Markdown，并按 Agent 的 `reply_chunk_chars`（缺省回退至 `limits.json` 的 `500` 字符，段间间隔 300ms）分段发送，数据库保存原文。

---

## 核心能力与数据

- **会话与上下文**：同群共享会话并保留发言者身份，私聊独立；所有入站消息、模型回复与历史记录统一收纳于 `messages` 表（以 `route` 标识 `private` / `mention` / `ambient` 并记录目标 `agent`），直接回复模式按 `context_bytes` 从最近完整轮次向前裁剪，决策模式按同会话同代读取时间线，历史图片均替换为 `[历史图片]`。
- **卡片与小程序解析**：入站消息与 `get_msg` 引用消息均支持解析 QQ 小程序 / Ark JSON 卡片（`json`）、链接分享（`share`）、音乐分享（`music`）、XML 卡片（`xml`）及商城表情（`mface`），提取来源、标题、简介、作者、分享者（区分 `author` 与小程序 `host.nick`）与跳转链接供所有 Agent 读取。
- **数据库**：PostgreSQL 统一采用 **9 张业务表**（统一 `messages`、`decisions`、`tool_calls` 与 `memes` 梗库表，均记录 `agent` 归属），表结构见[数据库结构](docs/数据库结构.md)，旧库无损升级脚本见 [deploy/migrate_v2_multi_agent.sql](deploy/migrate_v2_multi_agent.sql)（迁移后自动清理不再使用的旧表；预置梗库导入见 [deploy/seed_memes.sql](deploy/seed_memes.sql)），常用查询见[使用说明](docs/使用说明.md#4-常用只读查询)。

---

## 验证

数据库测试默认连接本地 `rds_bot_test`（可通过 `RDS_TEST_DATABASE_URL` 指定），每次创建临时 schema 并自动清理：

```powershell
go test ./...
go vet ./...
go build -o bin/bot.exe ./cmd/bot
```
