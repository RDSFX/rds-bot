# rds-bot

[使用说明](docs/使用说明.md) · [配置说明](docs/配置说明.md) · [事件树](docs/事件树.md) · [数据库结构](docs/数据库结构.md)

面向个人和小群的 Go 聊天 Bot，通过 NapCat 的 OneBot v11 正向 WebSocket 收发消息，对接 OpenAI 兼容协议模型接口，使用 PostgreSQL 保存会话、工具调用与发送记录。

---

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [docs/使用说明.md](docs/使用说明.md) | Windows 部署、PostgreSQL 初始化、Bot 启停、备份与常用只读查询 |
| [docs/配置说明.md](docs/配置说明.md) | `.config/` 下所有配置文件的逐字段说明与当前默认值 |
| [docs/事件树.md](docs/事件树.md) | 消息入站、会话调度、工具循环、发送回执与社交 Agent 全链路 |
| [docs/数据库结构.md](docs/数据库结构.md) | PostgreSQL 十张业务表与字段含义 |

---

## 配置目录

运行配置统一放在 [.config](.config/)（UTF-8 编码），逐字段说明见[配置说明](docs/配置说明.md)：

- [app.json](.config/app.json)：PostgreSQL 连接、本地数据目录与实时日志面板地址。
- [onebot.json](.config/onebot.json)：NapCat 正向 WebSocket 地址与 `access_token`。
- [access.json](.config/access.json)：私聊、群、用户白名单与管理员列表。
- [tools.json](.config/tools.json)：联网搜索、网页读取、语音转写、技能目录与主机工具开关。
- [limits.json](.config/limits.json)：并发、队列、超时、分块发送与本地上下文字节上限。
- [.interaction/](.config/.interaction/)：`config.json`、`prompt.md` 与 `memes.json`（群聊社交 Agent 配置、人格与梗库）。
- [.provider/](.config/.provider/)：`default.json`、`no_vision_models.json`、`.chat/`（聊天渠道）、`.image/`（生图渠道配置存储区域）与 `.cache/`（模型缓存）。
- [.skills/](.config/.skills/)：skill 依赖配置文件的存储区域；标准流程 skill 存放在 [skills/](skills/) 下。
- [system_prompt.md](.config/system_prompt.md) / [vision_prompt.md](.config/vision_prompt.md)：主对话与独立识图系统提示词。
- [listed_models_manual.yaml](.config/listed_models_manual.yaml) / [listed_models.yaml](.config/listed_models.yaml)：`/provider` 展示清单（优先读取前者，不存在时展示后者，不直接读取 `.provider/.cache/`）。

> 聊天与生图渠道均使用文件名（不含 `.json`）作为渠道名，配置中不写 `name`。默认模型取自 `default.json` 中 `chat` 指定渠道缓存的首个模型（按模型名排序）。

---

## 快速开始

Windows 部署与数据库建表步骤见[使用说明](docs/使用说明.md)。源码运行需 Go 1.26+：

```powershell
go run ./cmd/bot -config .config -check
go run ./cmd/bot -config .config
```

- `-config` 指定配置目录（默认 `.config`）；`-check` 仅校验本地配置后退出。
- 模型渠道基于 **OpenAI 兼容协议**：目录通过 `GET <base_url>/models` 获取，对话请求发送至 `POST <base_url>/chat/completions`（仅发送 `model`、`messages` 与存在工具时的 `tools`，不发送输出 token 上限参数）。
- 启动后提供轻量实时日志面板（默认 `127.0.0.1:18080`，可在 `app.json` 修改或设为 `"off"` 关闭）。

---

## 群聊社交 Agent

旁听指定群聊的普通消息并在合适时机主动接话；明确的 `@Bot` 或引用 Bot 消息仍由任务型 Agent 处理，私聊不旁听。字段与当前默认值见[配置说明](docs/配置说明.md#6-interactionconfigjson)，完整判断流程见[事件树](docs/事件树.md#e10)。

- **与任务型 Agent 同步的五项能力**：
  - **调度与去重**：普通群聊与已知群友引用消息逐条写入 PostgreSQL `social_messages` 去重，并接入同群串行会话队列即时评估（取消防抖聚合与 `superseded` 丢弃）。
  - **引用消息还原**：通过 OneBot `get_msg` 还原原发言者、文字（最多 4000 字节）、引用语音转写与引用图片（未知引用在核实归属时复用已查到的 `quote`，不重复请求），按 `[引用内容] / [当前发言]` 拼装。
  - **语音自动转写**：配置 `web_provider` 时自动通过 `get_record` + `/tools/asr` 转写当前语音与引用语音，失败或未配置时静默降级为 `[语音]` / `[引用语音]`。
  - **图片统一处理**：合并引用与当前图片（最多 4 张，常规 5 MiB / GIF 原样直传 20 MiB）；无视觉模型复用 `vision_prompt.md`、`vision_cache` 与 `vision_seconds` 写入 `[图片解读]`，视觉模型当前轮直传原图、历史轮替换为 `[历史图片]`。
  - **持久化上下文**：上下文改由 PostgreSQL `social_messages` 按同会话同代（`generation`）读取（默认最近 100 条、`context_bytes` 128 KiB），同步收录普通群聊、社交发言与任务型 Agent 对话，重启保留，`/new` 同步重置代数。
- **试运行**：在 `.config/.interaction/config.json` 中设置 `"enabled": true`、`groups`（需同时在 `access.json` 名单内）与 `"shadow_mode": true`，通过 `-check` 后启动；确认决策效果后再将 `shadow_mode` 改为 `false`。
- **梗库与工具**：推理时保持 `system` 静态不变，仅在 `user` 中按需附带裁剪后剩余上下文命中的 `memes.json` 条目（预算紧张时自动释放旧历史梗并记录 `oversize` 字节明细）；内置 `submit_decision` 与 `moegirl_search`（配置 `web_provider` 时额外挂载 `web_search`，存在 `memes.json` 时挂载 `save_meme`）；配置 `skills_dir` 时额外挂载 `read_skill`（返回附带 `submit_decision` 提交提醒，模型若误输出纯文本会自动触发一次纠偏重试），启用 `host_tools` 时再挂载 `attach_file`、`list_dir` 与**仅限已登记/自动发现技能脚本**的 `run_command`（始终禁用任意 Shell `command`），支持主动发送梗图/文件附件（含纯图回复）。在存在 `02_nightly_review_prompt.md` 与 `memes.json` 时于进程启动阶段开启单个每日 03:00 离线复盘后台协程更新梗库。

---

## 指令

| 指令 | 行为 |
| --- | --- |
| `/help` | 查看全部可用指令说明 |
| `/provider` | 优先按 `listed_models_manual.yaml` 展示模型列表，不存在时展示 `listed_models.yaml`，编号 `1, 2, 3...` |
| `/provider refresh` | 管理员逐个刷新聊天渠道缓存（单渠道超时 20 秒）并同步更新 `listed_models.yaml` |
| `/provider <ID>` | 管理员切换当前会话模型（支持列表编号或稳定哈希 ID） |
| `/stop` | 管理员停止当前会话执行并清空等待队列 |
| `/new` | 管理员开始新会话（保留当前模型，同步重置本群社交上下文代数） |
| `/meme list` / `/meme del <关键词>` | 管理员查看或删除 `.config/.interaction/memes.json` 梗库条目 |

> 群聊中使用上述指令无需 `@Bot` 或引用 Bot；私聊用户可执行所有指令。

---

## 工具与技能

工具由 [tools.go](internal/app/tools.go)、[services.go](internal/app/services.go) 和 [local_tools.go](internal/app/local_tools.go) 提供。

| 工具 | 使用方式 |
| --- | --- |
| `recall_tool_result` | 按 `task_id`、`call_id` 与字节偏移 `offset` 读取历史工具输出（含归档文件） |
| `current_time` | 输入 IANA 时区 `timezone`，返回当地日期时间 |
| `short_url` | `encode` / `decode` 单个或批量 URL 短码（持久化于 `short_urls` 表） |
| `web_search` | 传入 `query` 调用 `POST /tools/search`，自动附带 `[可用短码]` |
| `web_fetch` | 传入 `url` 调用 `POST /tools/fetch` 读取网页正文 |
| `transcribe_audio` | 转写任务目录内音频，或省略参数读取本轮已转写的 QQ 语音 |
| `understand_image` | 传入 `question`，调用 `default.json` 的 `vision` 渠道与 `vision_prompt.md` 解读本轮图片 |
| `read_skill` | 按 `name` 读取 `skills/` 下对应技能的 `SKILL.md` 说明，附带脚本入口提示并自动将技能 `assets/` 资源复制到当前任务目录 |
| `list_dir` / `read_file` / `write_file` | 在本轮临时任务目录内读写文件（`write_file` 可设 `attach: true` 作为附件发送） |
| `attach_file` | 将当前任务目录内已存在的图片或文件（如技能 `assets/` 资源）作为附件发送（自动去重、最多 8 个，支持纯附件回复） |
| `run_command` | 执行已登记或自动发现的 Python 技能脚本（优先匹配单 `.py` 或 `pipeline.py` / `main.py` / `run.py` / `<技能名>.py`；任务型 Agent 在 `allow_shell: true` 时也可通过 `command` 执行受独立 ≤45 秒超时保护的 PowerShell / sh 命令） |

- **`web_provider`**：引用 `.provider/.chat/` 下的官方 DeepSeek 渠道（如 `o_deepseek`），供 `web_search`、`web_fetch` 与 `transcribe_audio` 共用地址与密钥轮询（单次超时 30 秒，留空关闭）。
- **语音与图片**：OneBot 语音经 `get_record` 转 WAV（支持 WAV/Ogg，上限 8 MiB）后调用 `POST /tools/asr` 转写；图片最多 4 张（常规图片单张上限 5 MiB，GIF 原样直传不转码、上限放宽至 20 MiB），按 `no_vision_models.json` 与 `vision` 配置决定直传或先解读，独立识图超时由 `limits.json` 的 `vision_seconds`（默认 90 秒）统一控制，且触发识图/直传与结果均写入实时日志面板（详见[事件树](docs/事件树.md#e06)）。
- **技能与环境**：[skills/](skills/) 存放标准流程 skill，[.config/.skills/](.config/.skills/) 存放 skill 依赖配置（通过 `RDS_SKILLS_CONFIG` 传入脚本）；运行优先使用 `skills/.venv`，未创建时回退至系统 `python`。
- **回复格式**：普通模型回复在发送前自动清理 Markdown，并按 `limits.json` 的 `reply_chunk_chars`（默认 500 字符，段间间隔 300ms）分段发送，数据库保存原文。

---

## 核心能力与数据

- **会话与上下文**：同群共享会话并保留发言者身份，私聊独立；按本地 `context_bytes` 从最近完整轮次向前裁剪，历史图片替换为 `[历史图片]`，详细裁剪与引用拼接规则见[事件树](docs/事件树.md#e07)。
- **卡片与小程序解析**：入站消息与 `get_msg` 引用消息均支持解析 QQ 小程序 / Ark JSON 卡片（`json`）、链接分享（`share`）、音乐分享（`music`）、XML 卡片（`xml`）及商城表情（`mface`），提取来源、标题、简介、作者与跳转链接供任务型与社交 Agent 读取。
- **数据库**：PostgreSQL 保存 10 张业务表，表结构见[数据库结构](docs/数据库结构.md)，常用查询见[使用说明](docs/使用说明.md#4-常用只读查询)。

---

## 验证

数据库测试默认连接本地 `rds_bot_test`（可通过 `RDS_TEST_DATABASE_URL` 指定），每次创建临时 schema 并自动清理：

```powershell
go test ./...
go vet ./...
go build -o bin/bot.exe ./cmd/bot
```
