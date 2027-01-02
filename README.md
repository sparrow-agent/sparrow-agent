# sparrow-agent

[![CI](https://github.com/sparrow-agent/sparrow-agent/actions/workflows/ci.yml/badge.svg)](https://github.com/sparrow-agent/sparrow-agent/actions/workflows/ci.yml)
[![Release](https://github.com/sparrow-agent/sparrow-agent/actions/workflows/release.yml/badge.svg)](https://github.com/sparrow-agent/sparrow-agent/actions/workflows/release.yml)

纯 Go Coding Agent 引擎、公开 SDK 与 CLI 应用（`sparrow` / `spw`），核心概念与语义对标 [`earendil-works/pi`](https://github.com/earendil-works/pi)，同时作为 `sparrow`（Web UI 与跨平台桌面端）的底层底座。

CLI 同时支持**无头（headless）脚本模式**与**交互式界面（默认全屏 TUI，可选行式 REPL）**，可以读写文件、执行命令、检索代码、抓取网页，并兼容 OpenAI / Anthropic 等多种协议网关，支持会话续跑、项目信任、技能（Skills）、插件与包管理。

> 模块路径：`github.com/sparrow-agent/sparrow-agent` · Go 1.27+

---

## 目录

- [特性一览](#特性一览)
- [架构总览](#架构总览)
- [安装与构建](#安装与构建)
- [快速开始](#快速开始)
- [命令行参数](#命令行参数)
- [模型与 Provider](#模型与-provider)
- [内置工具](#内置工具)
- [运行模式](#运行模式)
- [作为 SDK 嵌入](#作为-sdk-嵌入)
- [系统提示词组装](#系统提示词组装)
- [项目信任](#项目信任)
- [技能 Skills](#技能-skills)
- [提示词模板](#提示词模板)
- [插件](#插件)
- [隔离工作区](#隔离工作区)
- [Go 语义工具](#go-语义工具)
- [多 Agent 编排与看板](#多-agent-编排与看板)
- [自动交付验证](#自动交付验证)
- [Hooks](#hooks)
- [包管理](#包管理)
- [自更新](#自更新)
- [发布release](#发布release)
- [目录与环境变量](#目录与环境变量)
- [常见问题 FAQ](docs/faq.md)
- [安全说明](#安全说明)
- [致谢与来源](#致谢与来源)
- [许可证](#许可证)

---

## 特性一览

- **两种模式**：无头 `-p` 一次性执行（适合脚本 / CI），或进入交互式界面（终端默认全屏 TUI，`--no-tui` 为行式 REPL）。
- **多 Provider**：内置 38 个 Provider（OpenRouter 默认、Anthropic、OpenAI、DeepSeek、智谱、Moonshot、MiniMax、本地 Ollama 等），也支持任意 OpenAI / Anthropic 兼容端点。
- **内置工具集**：`read` / `write` / `edit` / `grep` / `find` / `git_inspect` / `ask_user` / `bash`（支持 `run_in_background` 后台执行，配套 `bash_output` / `kill_bash`）/ `webfetch` / `websearch` / `memory_search` / `task` / `schedule_*`（完整清单见[内置工具](#内置工具)）。
- **会话续跑与导出**：`--list-sessions` / `--resume` / `--continue`，以及 `sparrow session export` 导出 Markdown / JSONL / HTML。
- **stream-json 输出**：逐行 JSON 事件，首个 `agent_start` 事件携带 `sessionId`，便于调用方关联。
- **系统提示词分层组装**：base 指令 + 环境块 + `AGENTS.md`（general→specific）+ `--append-system-prompt`。
- **项目信任**：副作用工具（bash/write/edit）在未信任目录需确认，`--approve` 一次性授权。
- **工具级准入**：`--tool-profile` / `--allowed-tools` / `--disallowed-tools` 划定工具边界（预设裁剪 schema token、黑名单优先、子 Agent 继承、`--approve` 不可绕过）。
- **技能与插件**：`~/.agents/skills` 下的 `/slash` 命令、`~/.sparrow/plugins` 下的外部插件。
- **提示词模板**：`~/.sparrow/prompts`、项目 `.sparrow/prompts`（受信任时）、config `prompts`、`--prompt-template` 下的可复用 `/name` 模板，支持 `$1`/`$@`/`${1:-default}`/`${@:N}` 等参数语法。
- **上下文自动压缩**：接近上下文窗口上限时自动摘要，亦可 `/compact` 手动触发。
- **包管理**：`sparrow install npm:<pkg>` 安装 pi 生态的 extension / skill / prompt / theme。
- **自更新**：无参 `sparrow update` 将 sparrow 二进制升级到最新 GitHub Release；进入 TUI 时后台检查新版本并在横幅提示。

---

## 架构总览

sparrow 的运行时分层架构：请求路径从用户经 CLI、Agent 循环、Provider 层直达 LLM 网关；工具路径从循环经工具执行器与信任闸门抵达本地环境；辅以会话存储与上下文压缩，并标注信任边界与外部网络边界。

### Agent 两层循环

运行时的核心是 `internal/runtime/loop.go` 的两层循环：**内层** turn 循环反复「流式回复 → 停止原因分派 → 执行工具 → 回填」，直到某次助手消息不再发起工具调用；**外层**在内层收敛后消费 `GetFollowUpMessages`，有后续消息则重跑内层，否则结束。所有终止路径（自然结束 / error / aborted / 停止钩子 / 无后续消息）都汇于唯一出口 `finish()`。

---

## 安装与构建

需要 Go 1.27 或更高版本。CLI 同时提供 **`sparrow`** 与简写 **`spw`** 两个命令（`spw` 为 `sparrow` 的等价别名/软链）。

```bash
# 克隆仓库
git clone https://github.com/sparrow-agent/sparrow-agent.git
cd sparrow-agent

# 本地构建（生成 bin/sparrow 与软链 bin/spw）
make build

# 或直接使用 go build（生成 ./sparrow）
go build ./cmd/sparrow

# 或安装到 $GOBIN（若未设置则使用 $GOPATH/bin），并自动创建 spw 软链
make install

# 也可以不构建，直接运行
go run ./cmd/sparrow -p "1+1=?"
```

构建后可查看版本信息（版本号在正式发布时由 goreleaser 注入，源码构建显示 `dev`）：

```bash
sparrow --version
spw --version
# sparrow dev (commit none, built unknown)
```

### 一键安装脚本（Linux / macOS）

`install.sh` 会自动检测操作系统 / 架构（依赖 `curl` 或 `wget`、`tar`、`uname`、`awk`、`sha256sum` 或 `shasum`），从 GitHub Releases 下载最新的预编译二进制，校验 SHA256 后安装到常用的 PATH 目录（同时创建 `spw` 软链）：

```bash
curl -fsSL https://raw.githubusercontent.com/sparrow-agent/sparrow-agent/main/install.sh | sh
```

可用环境变量覆盖默认行为：

| 变量 | 说明 |
|------|------|
| `SPARROW_VERSION` | 指定安装版本（形如 `v0.2.0`），默认取最新 release |
| `SPARROW_INSTALL_DIR` | 安装目录，默认 `/usr/local/bin`（无写权限时回退到 `~/.local/bin`） |
| `GITHUB_TOKEN` | 可选，用于提高 GitHub API 速率限制 |

```bash
# 仅指定版本（环境变量放在 sh 前面，才能传给安装脚本子进程）
curl -fsSL https://raw.githubusercontent.com/sparrow-agent/sparrow-agent/main/install.sh | SPARROW_VERSION=v0.1.0 sh

# 指定版本与安装目录
curl -fsSL https://raw.githubusercontent.com/sparrow-agent/sparrow-agent/main/install.sh | \
  SPARROW_VERSION=v0.1.0 SPARROW_INSTALL_DIR="$HOME/bin" sh
```

> Windows 请使用下方 PowerShell 一键安装脚本，或从 Releases 页面下载 `.zip`。

### 一键安装脚本（Windows PowerShell）

`install.ps1` 会自动检测架构，从 GitHub Releases 下载最新的预编译二进制并校验 SHA256，安装到 `%LOCALAPPDATA%\Programs\sparrow`、创建 `spw.cmd` 快捷命令并加入用户级 `PATH`（全程通过 HTTP 客户端下载与 `Expand-Archive` 解压，不写入 `Zone.Identifier` / Mark-of-the-Web，不会触发 SmartScreen 拦截，且 `irm | iex` 不受 `ExecutionPolicy` 限制）：

```powershell
powershell -c "irm https://raw.githubusercontent.com/sparrow-agent/sparrow-agent/main/install.ps1 | iex"
```

可用环境变量覆盖默认行为（与 `install.sh` 对齐）：

| 变量 | 说明 |
|------|------|
| `SPARROW_VERSION` | 指定安装版本（形如 `v0.2.0`），默认取最新 release |
| `SPARROW_INSTALL_DIR` | 安装目录，默认 `%LOCALAPPDATA%\Programs\sparrow` |
| `GITHUB_TOKEN` | 可选，用于提高 GitHub API 速率限制 |

```powershell
# 仅指定版本
powershell -c "$env:SPARROW_VERSION='v0.1.0'; irm https://raw.githubusercontent.com/sparrow-agent/sparrow-agent/main/install.ps1 | iex"

# 指定版本与安装目录
$env:SPARROW_VERSION="v0.1.0"; $env:SPARROW_INSTALL_DIR="$HOME\bin"
powershell -c "irm https://raw.githubusercontent.com/sparrow-agent/sparrow-agent/main/install.ps1 | iex"
```

### 下载预编译二进制

[Releases](https://github.com/sparrow-agent/sparrow-agent/releases) 页面提供 Linux / macOS / Windows 的 amd64 与 arm64 预编译包（由 goreleaser 构建）。下载对应平台的压缩包解压即可使用。

---

## 快速开始

```bash
# 1. 配置默认 Provider（OpenRouter）的 API Key
export OPENROUTER_API_KEY=sk-or-...

# 2. 无头模式跑一个 prompt，打印最终回答
sparrow -p "读取 README 并用三句话总结"

# 3. 进入交互式全屏 TUI（不带 -p 且 stdout 是终端时自动进入；加 --no-tui 用行式 REPL）
sparrow

# 4. 用本地 Ollama 模型，无需联网
sparrow -m ollama/qwen2.5-coder -u http://localhost:11434/v1 -p "解释 main.go 做了什么"
```

---

## 命令行参数

| 长参数 | 短参数 | 默认值 | 说明 |
|--------|--------|--------|------|
| `--print` | `-p` | `""` | 无头打印模式的 prompt（也可用位置参数传入） |
| `--model` | `-m` | `openrouter/free` | 使用的模型 id |
| `--base-url` | `-u` | `""` | 覆盖 Provider 的 base URL（如本地 Ollama） |
| `--api-key` | `-k` | `""` | 指定 Provider 的 API Key（覆盖 env/config，否则读 `<PROVIDER>_API_KEY`） |
| `--provider` | | `""` | 直接选中内置 Provider（如 `deepseek`、`zai`），使用其默认 base URL、协议与 API Key 环境变量；完整清单见 `--help` |
| `--protocol` | `-P` | `""` | 强制线路协议：`openai`（别名 `openai/chat`）\| `openai/resp_api` \| `anthropic`（默认由 model id 推断；`openai` / `openai/resp_api` 需配合 `--base-url`） |
| `--thinking-level` | | `""` | 推理强度：`off` \| `minimal` \| `low` \| `medium` \| `high` \| `xhigh` \| `max`（覆盖 `SPARROW_THINKING_LEVEL` 与配置文件，默认 `medium`） |
| `--context-window` | | `""` | 覆盖模型上下文窗口大小（如 `200000`、`200K`、`1M`；优先级高于 `config.toml` 与内置预置） |
| `--cwd` | `-C` | `""` | 在指定目录下运行（类似 `git -C`）：工具文件根、项目信任、Hooks 与项目配置均相对该目录解析 |
| `--workspace` | — | 配置值或 `direct` | 候选工作区模式：`direct`（直接在项目目录执行）或 `worktree`（从不可变基线派生独立 git worktree，覆盖 `[workspace].mode`） |
| `--workspace-apply` | — | `false` | 配合 `-p` 与 `--workspace=worktree`：运行结束后自动把候选改动应用回原目录（冲突则不覆盖、保留恢复包并返回非零退出码） |
| `--semantic` / `--no-semantic` | — | 配置值（默认 `false`） | 单次运行开启 / 关闭 Go 语义工具（覆盖 `[semantic].enabled`；两者同传报错） |
| `--review` | — | 配置值（默认 `false`） | 开启运行结束时的自动交付验证（Go build/test；覆盖 `[review].enabled`，显式传 `--review=false` 可关闭配置中的 `true`） |
| `--review-level` | — | 配置值或 `standard` | 交付验证级别：`minimal` \| `standard` \| `thorough`（覆盖 `[review].level`） |
| `--output-format` | `-o` | `text` | 输出格式：`text` \| `stream-json` |
| `--no-tools` | `-n` | `false` | 禁用内置文件/shell 工具（同时跳过插件发现） |
| `--tool-profile` | | `full` | 工具预设：`full` \| `coding` \| `minimal`（别名 `four-tools`）\| `bash-only`（别名 `bash`）；覆盖 `config.toml` 的 `tool_profile` 与 `allowed_tools`，`--allowed-tools` 覆盖预设白名单，`--disallowed-tools` 始终生效 |
| `--allowed-tools` | | `nil` | 工具白名单：只把这些工具交给模型；可重复、可逗号分隔、大小写不敏感；为空表示不限制 |
| `--disallowed-tools` | | `nil` | 工具黑名单：从模型的工具集中移除这些工具；同名冲突时**优先于** `--allowed-tools` |
| `--list-sessions` | `-l` | `false` | 列出已存储的会话并退出 |
| `--name` | | `""` | 命名新会话或派生会话 |
| `--session-id` | | `""` | 为新会话指定唯一 ID，适用于全屏 TUI、REPL 和无头模式 |
| `--fork-session` | | `false` | 从 `--resume` 或 `--continue` 的活动分支派生新会话 |
| `--resume` | `-r` | `""` | 按 ID、名称或 JSONL 路径续聊，省略参数时按序号选择 |
| `--continue` | `-c` | `false` | 续跑当前工作目录最近更新的会话 |
| `--approve` | `-a` | `false` | 为本次运行信任工作目录：跳过首次信任提示，副作用工具免逐次确认 |
| `--no-skills` | | `false` | 禁用技能发现（不加载 `~/.agents/skills` 为 `/skill-name` 命令） |
| `--no-tui` | | `false` | 使用行式 REPL 而非全屏 TUI（非 TTY stdout 时自动回退到行式 REPL） |
| `--no-prompt-templates` | | `false` | 禁用提示词模板发现（不加载 `~/.sparrow/{commands,prompts}`、`.sparrow/prompts`、config `prompts`、`--prompt-template`）；内置斜杠命令不受影响 |
| `--prompt-template` | | `nil` | 从文件或目录（非递归）加载提示词模板；可重复（对标 pi `--prompt-template`） |
| `--system-prompt` | | `""` | 用自定义系统提示词替换默认的 coding-assistant 提示词 |
| `--append-system-prompt` | | `nil` | 向系统提示词末尾追加文本或文件内容；可重复 |
| `--version` | `-v` | `false` | 打印版本信息并退出 |

> `--subagent-rpc`、`--dream` / `--dream-dry-run` 为内部参数（分别用于进程隔离子 Agent 的 JSON-RPC 服务端与记忆整合子进程），不用于直接调用。

**使用例子：**

```bash
# 位置参数等价于 -p
sparrow "把 utils.go 里的 getUserName 重命名为 getUsername"

# 指定模型
sparrow -m claude-sonnet-5-5 -p "审查 foo.go 的并发安全性"

# 自定义系统提示词（替换默认）
sparrow --system-prompt "你是一个只用中文回答的 Go 专家" -p "什么是 goroutine 泄漏"

# 追加系统提示词：可多次，值为文件路径则读取文件内容，否则作字面文本
sparrow --append-system-prompt ./CONVENTIONS.md \
     --append-system-prompt "回答尽量简洁" \
     -p "为这个包补充单元测试"

# 一次性授权工作目录，让 bash/write/edit 免逐次确认
sparrow -a -p "运行 go test ./... 并修复失败的用例"
```

---

## 模型与 Provider

模型 id 通过启发式规则映射到具体 Provider（`--protocol` 显式指定时优先级最高）：

1. **`--protocol`** 显式选择 → `openai` / `openai/resp_api`（需配合 `--base-url`）或 `anthropic`（默认公有 Anthropic API）。注意 `--provider` 与 `--protocol` 同时显式指定且协议不一致时会报错。
2. **裸 Provider 名** → 视为该 Provider 的默认模型（取预置目录中该 Provider 的第一个预置 id，如 `zai` → `glm-5.4`、`deepseek` → `deepseek-flash`）。`/model zai`、`sparrow --model zai`、config.toml 的 `model = "zai"` 三种写法等价。
3. **预置目录命中** → 使用预置声明的 Provider（REPL 中可用 `/models` 查看、`/model <id>` 切换；同名模型按已配置 Key 环境变量自动消歧）。
4. **`<provider>/<model>` 前缀** → 显式指定内置 Provider（如 `minimax-cn/MiniMax-M3.1-Flash`、`moonshotai-cn/kimi-k3.1-pro`、`zai-coding-cn/glm-5.4`）；OpenRouter 的 `vendor/model` 及 `openrouter/free`、`openrouter/auto` 保持原样路由。
5. **`ollama/` 前缀** 或 base URL 含 `11434` → 本地 Ollama。
6. **`nvidia/` 前缀** → NVIDIA NIM。
7. **按模型名推断** → 未设 `--provider`/`--protocol`/`--base-url` 时，从模型名的知名前缀推断其第一方内置 Provider（如 `-m claude-opus-4-8` 直连 Anthropic，无需再写 `--provider`）。
8. **其余** → OpenRouter（默认）。例外：裸 id 恰是内置 Provider 名但该 Provider 没有预置模型（如特殊认证网关）时，直接报错说明原因，而不是静默发往 OpenRouter。

> **优先级**：显式 flag（`--provider` > `--protocol`）> 裸 Provider 名 > 预置目录 > `<provider>/<model>` 前缀 > `ollama/`/`nvidia/` 前缀 > 模型名推断 > OpenRouter 默认。显式 `--provider` 始终胜出；给了 `--base-url` 会被视为自定义端点信号，跳过第 7 步推断。

**凭证引用**：config.toml 可以只写凭据的**名字**而非明文——`credential = "deepseek-main"`，真实 key 存放在 `~/.sparrow/.credentials.yaml`（权限应为 0600）：

```yaml
deepseek-main: sk-xxx
```

解析优先级：`--api-key` > config `api_key` > config `credential` 引用 > 环境变量。子进程（进程隔离子 Agent）默认继承**已清洗**的环境：凭证形态的变量（`*_API_KEY`/`*_TOKEN`/`*_SECRET` 等）与 `SPARROW_*` 内部变量不会传给子进程。

### 初始化和诊断

- `sparrow init` 创建私有配置，已有文件保持原样。`sparrow init --model ID` 在更新默认模型前备份原文件，保留注释与其他字段。
- `sparrow doctor` 离线检查配置、命名凭据和文件权限。`--fix` 只创建缺失的默认配置，或在 Unix 上收紧配置和凭据文件权限。错误字段需手工修改。
- `sparrow provider list` 列出内置 Provider 和命名连接。`provider status` 和 `provider models` 离线显示凭据状态和本地模型目录。`status`、`models` 和 `check` 使用相同的选择规则。
  - 不加选择参数时沿用启动配置。用 `--connection east` 单独选择命名连接。
  - 直接指定内置 Provider（例如 `sparrow provider status deepseek`）时，跳过命名连接和模型专属路由。仅当顶层 `provider` 同名且未指定顶层 `connection` 时，才沿用该 Provider 的顶层端点、协议和凭据。没有适用的默认模型时显示 `model=""`。`models` 列出该 Provider 的内置模型。
- `sparrow provider check --connection east` 会解析对应凭据（可能执行已配置的凭据命令），携带凭据请求远端模型目录，不发送对话。目录可访问不保证模型有推理权限。

**命名连接**　可在配置文件顶层指定 `connection = "east"`，在 `[connections.east]` 中填写 `base_url`、`protocol`、`credential` 和可选的 `model`，完整例子见 [config.toml.example](config.toml.example)。使用 `sparrow --connection east --model shared` 启动，`/model west:shared` 切换。TUI 用 Ctrl+S 保存带连接名的默认模型时会同步更新顶层 `connection`，手工配置的两个连接名冲突时启动会报错。请给每个网关单独配置命名凭据，连接不会继承顶层密钥。会话只记录连接选择和路由，恢复时重新解析凭据。

`[[models]]` 可用 `connection` 为同一模型分别指定窗口、思考等级、`max_output_tokens` 和 `service_tier`。前者限制单次生成，后者只传给 OpenAI Chat 和 Responses，优先服务可能改变计费。Anthropic 开启思考时输出上限须大于 1024，思考占用该额度。SDK 可通过 `WithModelConfig` 设置输出参数。`[[models]]` 还可选填 `input_price_per_million` / `output_price_per_million`（美元/百万 token 估算单价），供 swarm `max_cost_usd` 预算估算成本使用（校验为非负有限数）。

**默认模型与模型清单**：在 `~/.config/sparrow/config.toml` 写 `model = "zai"`（裸 Provider 名，取其默认模型）或具体 id 如 `model = "glm-5.4"`，启动即生效；命令行 `--model` 仍可临时覆盖。也可以通过 `[[models]]` 表数组声明常用模型清单（支持可选 `label`、`badge`、`rank`、`tags`、`provider`、`base_url`、`protocol`、`credential`、`thinking_level`、`context_window`、`sampling_params_by_thinking_level`、`compaction`、`image_limits` 字段；未配置顶层 `model` 时取第一条作为默认模型）。顶层与 `[[models]]` 均支持配置 `thinking_level`（`off|minimal|low|medium|high|xhigh|max`），解析优先级为 `--thinking-level` > `[[models]].thinking_level` > 顶层 `thinking_level` > 默认（`medium`）。顶层与 `[[models]]` 均支持配置 `context_window`（整数或 `"200K"` / `"1M"`），解析优先级为 `--context-window` > `[[models]].context_window` > 内置预置窗口 > 顶层 `context_window` > 默认 `128000`；另可通过 `[compaction].max_context` / `[checkpoint].reserved` 以及模型级 `[[models]].compaction`（`max_context` / `reserved`）收紧自动压缩触发与预留预算（压缩预算优先级：`[[models]].compaction > 全局 [compaction]/[checkpoint] > 内置默认`，并受当前生效上下文窗口含 `--context-window` 约束与换算）。模型级 `sampling_params_by_thinking_level`（按思考等级透传 `temperature` / `top_p`，在 `/model` 与 `/think` 切换时同步更新，并在推理关闭时由驱动下发）与 `image_limits`（`max_width_px` / `max_height_px` / `max_bytes`，纯 Go 对发往 Provider 的内存副本按上限缩放，不修改落盘 `.jsonl`）在 SDK（`agent.WithConfig` / `agent.WithModelConfig`）与 CLI（TUI / REPL / Headless）三条路径行为一致。`/model <id>` 与启动解析优先命中 `[[models]]`，无参 `/model` 在 TUI 中弹出方向键选择器（`Enter` 切换当前会话，`Ctrl+S` 将高亮项写入顶层 `model` 作为启动默认模型，并在列表中以 `default` 标记），在 `--no-tui` REPL 中打印同一份清单文本。对应 Provider 的 API Key 环境变量需提前设好（如智谱 `ZAI_API_KEY`、DeepSeek `DEEPSEEK_API_KEY`）。缺 Key 的报错会指明应设置的环境变量名。

TUI 支持 `theme`（或 `--theme`）选择七套内置主题，`show_thinking` 与 `show_tool_calls` 控制思考和工具卡片可见性；可用 `/theme` 和 `/config` 搜索、预览并即时保存。

`/recap` 可在 TUI 与 `--no-tui` REPL 中生成不写入主会话的一行回顾。TUI 默认在至少完成一轮且该轮结束后静置达到 `[recap] idle_seconds`（默认 60 秒）后后台生成回顾并直接展示，无需终端失焦；可在 `[recap]` 中设置 `enabled = false` 或通过 `/config` 关闭。

**状态栏与终端状态（OSC 7501 / `[status_line]`）**：内置底部状态栏为 Powerline 布局并保留现有字段。在真实终端运行时，TUI 还会通过 OSC 7501 向终端报告程序状态（就绪 idle、运行中/手动 `/recap` working、完成 done、失败 error、用户中断/退出清理），非终端输出或测试管道不会收到任何 OSC 序列。可选 `[status_line]` 配置外部状态栏命令（`type` 留空或 `"command"` 且 `command` 非空时启用）：命令经 shell 执行，stdin 收到 Claude Code 兼容 JSON（`session_id`、`model`、`workspace`、`context_window`、`cost`、`thinking`、`terminal_width` 等），stdout 可返回最多 6 行（上限 64KB），仅保留颜色/样式 SGR 转义序列（剥离 OSC 52 剪贴板、光标移动及 C0/C1 控制序列）。默认刷新间隔 2 秒、单次超时 5 秒（`refresh_ms` 最低 250ms，`timeout_ms` 范围 100ms–60s），超时按进程组终止整棵子进程树，非零退出或失败自动回退内置状态栏，并发在途请求最多一个，非终端输出不受影响。`[status_line].mirror_transcript` 默认 `false`（不生成镜像文件、不改 `CLAUDE_CONFIG_DIR`）；显式设为 `true` 才会把当前会话的 Claude Code 格式 JSONL 副本以 0600 权限写到 `$SPARROW_HOME/statusline-claude/projects/sparrow/<session-id>.jsonl`（默认 `~/.sparrow/...`），在 payload 传入 `transcript_path` 并在用户未设置 `CLAUDE_CONFIG_DIR` 时指向镜像目录，供 `claude-powerline` 等工具读取；切会话和正常退出只清理当前会话自己的镜像文件。子进程环境变量经 `provider.ScrubEnv` 清洗（剥离 `*_API_KEY`、`*_TOKEN`、`*_SECRET` 与内部 `SPARROW_*` 变量），只额外注入会话 ID/项目目录（镜像开启且用户未设 `CLAUDE_CONFIG_DIR` 时注入镜像目录）。外部命令拥有与当前 shell 相同的执行权限，其配置由本机用户显式提供，请勿使用来源不明的状态栏脚本。

**原生滚动 inline 模式（可选，默认关闭）**：TUI 默认仍是全屏 AltScreen + 内置 viewport + 鼠标拖选复制模式。设置顶层 `inline_scroll = true` 或执行 `/config inline_scroll on` 后**重启 TUI**（重启生效），TUI 切换到主屏 inline 模式：已定稿的消息块会推入终端原生回滚区，历史滚动、原生选择复制与滚动条交给终端自身处理（鼠标模式为 `MouseModeNone`，PgUp/PgDn 不拦截），输入框、spinner、子任务面板、`/btw` 底部面板与状态栏保留在主屏底部活动帧内。`/theme` 与 `/config` 全屏弹窗打开时临时切回 AltScreen，关闭后恢复 inline 活动帧；`/clear`、`/new`、`/resume`、`/branch` 切换会话时会清空当前主屏可见区再重新输出新会话内容（已在上方终端回滚区的历史按终端特性保留，不在当前屏幕重复堆叠）。Ctrl+O 折叠切换、`/theme` 换主题、`show_thinking`/`show_tool_calls` 切换以及自动深色/浅色背景切换时，会对当前主屏做清屏重排并重新冲刷未流式块；流式输出或帧高收缩时延迟并分块执行 `tea.Println` 避免 Bubble Tea 擦帧前插入造成重复行或 chrome 泄漏；正常退出前会冲刷剩余已提交内容且不清空屏幕，保持最后一屏可读。按 `Esc`/用户中断等控制序列行为保持一致。

**下一条输入预测（可选，默认关闭）**：在 `config.toml` 设置 `predict_prompt = true` 或用 `/config predict_prompt on` 开启后，TUI 每次正常回答结束会在后台发起一次独立的模型请求，预测你最可能输入的下一条指令。它只在输入框为空时预填文本，绝不覆盖已有草稿、不自动发送，也不修改或持久化会话；失败或超时静默跳过，切换会话或开始输入后丢弃迟到的预测结果。每次预测会产生一次额外 LLM 请求成本。开启预测时默认还会从获准的 `user`/`feedback` 类型持久记忆（检索设 `NoRecordRecall`，不增加 dream 召回统计）和同项目近期历史会话中你自己的输入采样风格参考（去重、单条 240 字 / 共 8 条 / 总计 1200 字上限，过滤 `<system-reminder>`），只让模型参考措辞与语气而非照抄内容；设置 `predict_prompt_history = false`（或 `/config predict_prompt_history off`）可关闭历史读取，只根据当前对话预测。

**按模型名推断的前缀对照**（仅推断能唯一确定 Provider 的前缀；`llama-*`、`qwq-*`、`gemma-*`、`mixtral-*` 等被多家网关服务的家族，以及未命中内置 Provider 前缀的 OpenRouter 形态 `vendor/model` id，不推断，回落到 OpenRouter 默认）：

| 模型名前缀 | 推断的 Provider |
|-----------|-----------------|
| `claude-*` / `fable-*` | anthropic |
| `gpt-*` / `o1-*` / `o3-*` / `o4-*` | openai |
| `gemini-*` | google |
| `deepseek-*` | deepseek |
| `glm-*` | zai |
| `kimi-*` / `moonshot-*` | moonshotai |
| `qwen-*` | dashscope |
| `ernie-*` | qianfan |
| `doubao-*` | volcengine |
| `grok-*` | xai |
| `mistral-*` / `codestral-*` / `devstral-*` | mistral |
| `hunyuan-*` | hunyuan |
| `minimax-*` | minimax |
| `mimo-*` | xiaomi |

匹配大小写不敏感。推断命中后走与显式 `--provider` 相同的解析路径，使用该 Provider 的默认 base URL、协议与注册表声明的 API Key 环境变量（无声明时回退 `<PROVIDER>_API_KEY`）。


| Provider | 线路格式 | 默认 base URL | API Key 环境变量 |
|----------|----------|---------------|------------------|
| OpenRouter（默认） | OpenAI Chat Completions | `https://openrouter.ai/api/v1` | `OPENROUTER_API_KEY` |
| Ollama（本地） | OpenAI 兼容 | `http://localhost:11434/v1` | 无需（本地） |
| NVIDIA NIM | OpenAI 兼容 | `https://integrate.api.nvidia.com/v1` | `NVIDIA_API_KEY` / `NVIDIA_NIM_API_KEY` |
| OpenAI（`--provider openai`） | OpenAI Chat Completions | `https://api.openai.com/v1` | `OPENAI_API_KEY` |
| Anthropic | Anthropic Messages | `https://api.anthropic.com/v1` | `ANTHROPIC_OAUTH_TOKEN` / `ANTHROPIC_API_KEY` / `CLAUDE_API_KEY` |

Key 解析顺序（与凭证引用一节一致）：OAuth token → `--api-key` → `[[models]]` 条目 `credential` → config `api_key` → config `credential` → 环境变量（优先 Provider 专有变量，如 `GEMINI_API_KEY`、`ARK_API_KEY`、`MOONSHOT_API_KEY`；未声明时回退 `<PROVIDER>_API_KEY`）。此外 `--protocol openai` / `openai/resp_api` 自定义端点需显式提供 `--base-url`；`deepseek` 默认走 `openai/resp_api`。

**使用例子：**

```bash
# 默认 OpenRouter
export OPENROUTER_API_KEY=sk-or-...
sparrow -p "写一个快排"

# 任意 OpenAI 兼容端点，强制 openai 协议
sparrow -P openai -u https://my-gateway.example.com/v1 -m my-model -k $MY_KEY -p "..."

# 公有 Anthropic API
export ANTHROPIC_API_KEY=sk-ant-...
sparrow -P anthropic -m claude-sonnet-5-5 -p "..."
```

---

## 内置工具

工具集根植于当前工作目录，`--no-tools` 可整体禁用，`--allowed-tools` / `--disallowed-tools` 可做工具级准入（见下方[工具级准入](#工具级准入)）。

| 工具 | 说明 |
|------|------|
| `read` | 按路径读取文本文件，支持行 offset/limit，输出带行号，超大文件截断 |
| `write` | 创建或覆盖文件，按需创建父目录 |
| `edit` | 精确字符串替换（`old_string` 需唯一，除非 `replace_all`），返回 diff |
| `grep` | 正则检索文件内容，支持 glob 过滤，跳过 `.gitignore` 路径。有固定前缀时优先调用 PATH 中的 `rg` 筛选已授权文件，Go 复核匹配。缺失、失败或不兼容时使用 Go，最多返回 1000 条 |
| `find` | 按文件名 glob 查找文件，跳过 `.gitignore` 路径 |
| `git_inspect` | 只读 Git 检查（`status` / `diff` / `log` / `show` / `branches`，支持 `diff` 的 `staged`、`path`、`base_ref`/`head_ref`、`max_count`）。不经 shell，禁用外部 diff/textconv/fsmonitor/hooks 与可选索引写锁（`GIT_OPTIONAL_LOCKS=0`），Plan 模式默认放行，可通过 `--disallowed-tools git_inspect` 移除 |
| `ask_user` | 通用交互式澄清工具（对标 Codex `request_user_input`）：一次向用户提出 1–3 个结构化选择题（每题 2–4 个选项，可选 `allow_other` 自由输入）。串行执行，Plan 模式按具体类型白名单特许放行（不放行同名自定义插件），不向子 Agent/swarm worker 下放；SDK 支持 `WithUserInputHandler` 直连回调或事件驱动 `UserInputRequestEvent` / `RespondUserInput` / `CancelUserInput`（无人应答快速降级为 `unavailable`，默认 5 分钟超时）；可通过 `--disallowed-tools ask_user` 完全移除 |
| `bash` | 执行 shell 命令，流式 stdout/stderr，支持超时与取消；`run_in_background` 可转入后台 |
| `bash_output` | 读取后台 bash 任务的增量输出 |
| `kill_bash` | 终止后台 bash 任务 |
| `webfetch` | 抓取 URL 并转为精简 Markdown 正文，HTTP 自动升级 HTTPS；支持可选 `prompt` 提取指令，跨域重定向会被拦截并返回目标 URL 供二次抓取 |
| `websearch` | 联网搜索并返回标题/URL/摘要，按凭证自动选后端（`TAVILY_API_KEY`→Tavily，`BRAVE_API_KEY`→Brave，否则回落无 key 的 DuckDuckGo），支持 `count`（默认 5，上限 10）与 `allowed_domains`/`blocked_domains` 过滤 |
| `web_search` | OpenAI Responses 原生服务端联网搜索（`web_search_preview`），默认仅对 OpenAI / Azure Responses 端点下发；其他协议与未验证的兼容网关（如 `deepseek`）默认跳过；可通过 `--disallowed-tools web_search` 关闭（暂未提供配置文件字段；内部 `provider.Model.SupportsNativeWebSearch` 可显式启用） |
| `memory_search` | 检索持久化记忆（`memory.enabled = false` 或 `--no-tools` 时不注册） |
| `task` | 派发通用子 Agent，继承父级工具边界（仅含内置文件/shell 工具，不含 `memory_search` / `schedule_*` / 插件工具），不能再次派发；并发上限由 `SPARROW_MAX_SUBAGENTS` > `[swarm].max_workers` > 默认 4 决定。可选参数 `model`（模型 id、`[swarm.models]` 别名、`connection:model` 或 `模型 @effort` 后缀）、`connection`、`provider`、`thinking_level`；省略或 `model="inherit"` 继承父级实时模型与思考等级。跨 provider/连接切换凭据独立解析，不借用父级网关密钥；切模型会产生额外模型调用成本 |
| `swarm` | 多 Agent 编排协调工具（副作用工具，已加入 `trust.SideEffectTools`）：`add`/`send`/`status`/`models`/`model`/`wait`/`kill`/`title`/`board`；worker 可独立指定 `model`/`models`/`provider`/`connection`/`thinking_level` 与 `workspace`（`inherit` 默认 \| `worktree` 隔离 git worktree），支持 `n`/`tasks`/`models` 扇出（单次最多 32 个）与 `wait=false` 后台运行。worker 不含 `task`/`swarm` 嵌套工具、继承父级审批与 Hook 与工具策略，硬并发由共享信号量 `[swarm].max_workers`（`SPARROW_MAX_SUBAGENTS` 优先）约束；默认模型可用 `[swarm].default_model`。会产生多路并行模型请求成本 |
| `swarm_board` | 共享留言板读写（纯内存消息，不直接产生文件/进程副作用）：主会话与 worker 均可 `read`/`post`；受 `--allowed-tools`/`--disallowed-tools swarm_board` 约束，Plan 模式不放行 |
| `schedule_create` / `schedule_list` / `schedule_delete` | 会话内提醒：三选一指定触发方式——RFC 3339 `at`、`date`+`time`+`time_zone`（IANA 时区墙钟时间）或固定间隔 `every_seconds`（>= 300）；在交互式会话（TUI / REPL）进程存活期间到点且空闲时自动作为用户轮次投递（运行中到期则在当前轮次收尾时投递）；仅存活于当前会话，不持久化（headless 单次执行结束退出后不触发；SDK 默认 `SessionRemindersActiveRunOnly` 不在后台静默调用模型，交互式宿主可通过 `WithSessionReminders(SessionRemindersHostWakeup)` 与 `NextReminderFire` / `ClaimDueReminders` / `ReminderUpdateEvent` 接入空闲唤醒，或用 `SessionRemindersDisabled` 禁用） |
| `goal_complete` / `goal_blocked` | 仅在 `/goal` 自主目标运行期间注入，用于上报目标完成或受阻并结束本轮运行 |

> `bash` / `write` / `edit` 属于"副作用工具"，在未信任目录下需确认（见[项目信任](#项目信任)）。

### 工具级准入

`--no-tools` 是全有或全无，`--tool-profile`（或 `config.toml` 顶层 `tool_profile`）提供预设工具集以降低每轮 schema token 开销，`--allowed-tools` / `--disallowed-tools` 提供细粒度准入：

- **预设（`--tool-profile` / `tool_profile`）**：`full`（默认，全部内置与运行时工具）、`coding`（`read,write,edit,grep,find,bash,bash_output,kill_bash`）、`minimal`（别名 `four-tools`，`read,write,edit,bash`）、`bash-only`（别名 `bash`，仅 `bash`）。
- **优先级**：CLI `--tool-profile` 覆盖文件级 `tool_profile` 与 `allowed_tools`；显式 `--allowed-tools` 覆盖预设白名单；`--disallowed-tools` 始终叠在最上层生效（fail-closed）。系统提示词也会按活跃工具自动裁剪 `task` 指南。当 `bash_output` 或 `kill_bash` 被预设或黑名单移除时（如 `minimal`、`bash-only`），`bash` 会自动隐藏并拒绝 `run_in_background`，避免引导调用不可用的后台控制工具。

```bash
# 使用预设工具集（减少每轮 schema token）
sparrow --tool-profile coding -p "修复测试失败"
sparrow --tool-profile minimal -p "重构 foo.go"
sparrow --tool-profile bash-only -p "运行 go test ./..."

# 只准读：白名单
sparrow --allowed-tools read,grep -p "这个仓库的架构是什么"

# 什么都行，就是别碰 shell：黑名单
sparrow --disallowed-tools bash,bash_output,kill_bash -p "帮我改下 README"

# 大小写不敏感，Claude Code 的写法直接可用
sparrow --allowed-tools Read,Grep -p "..."

# 也可重复传参
sparrow --allowed-tools read --allowed-tools grep -p "..."
```

语义要点：

- **黑名单优先。** 同一工具同时出现在两侧时被移除（fail-closed）。
- **白名单是硬边界，`--approve` 不能绕过。** 过滤发生在工具注册层，早于副作用确认门，所以边界外的工具从未被宣传给模型、也无法被调用。`--approve` 只免掉逐次确认，不放行边界外工具。
- **子 Agent 继承边界。** `task` 派发的子 Agent 同样受约束，否则"让子 Agent 去跑 bash"就是一条现成的逃逸路径。
- **拼错立即报错。** 未知工具名会打印全部可用名并以退出码 2 终止，绝不静默忽略——静默忽略会让你以为限制住了而其实没有。（注：`--no-tools` 已禁用全部工具，此时工具策略不生效也不校验，sparrow 会打印一行提示。）
- **暂不支持参数级匹配。** `Bash(git log:*)`、`Read(src/**)` 这类 Claude Code 语法本期不支持，写成该形式会被当作未知工具名报错。
- 同时屏蔽 `read` 与 `bash` 时系统提示不再注入 `<available_skills>`（只有 `bash` 时改用 `bash` 读取技能正文）。

也可在 `config.toml` 中声明默认边界。命令行传入时**按 flag 整体替换**对应的文件值（而非合并）：`--allowed-tools` 覆盖 `allowed_tools`、`--disallowed-tools` 覆盖 `disallowed_tools`，彼此独立。因此 CLI `--allowed-tools` 能放宽文件里 `allowed_tools` 收窄的范围；但由于两个列表相互独立且**黑名单始终优先**，文件级 `disallowed_tools` 不会被 CLI `--allowed-tools` 解除——要重新放行被文件拉黑的工具，需在命令行覆盖 `--disallowed-tools`。

```toml
allowed_tools = ["read", "grep"]
disallowed_tools = ["bash"]
```

---

## 运行模式

```bash
# 无头打印模式：只输出最终回答文本
sparrow -p "总结这个仓库的架构"

# stream-json：逐行 JSON 事件，首个 agent_start 事件带 sessionId
sparrow -p "列出所有 Go 文件" --output-format stream-json

# 交互式全屏 TUI：不带 -p 且 stdout 为终端时进入（--no-tui 进入行式 REPL）
sparrow

# 会话管理
sparrow --list-sessions              # 列出会话
sparrow --resume 20260720-1530-abcd  # 续跑指定会话（无头/REPL 均可）
sparrow --continue                   # 续跑当前项目最近更新的会话
```

`sparrow session list --project` 只列当前目录，`--all` 列全部（默认）。`--resume` 与 `session export` 都接受 ID、完整名称或 JSONL 路径。同名时优先当前目录，仍有歧义请用 ID。恢复外部 JSONL 会导入独立副本，请只打开可信记录。`--session-id` 不能与恢复选项同用，重复 ID 会被拒绝。

例如 `sparrow --resume weekly --fork-session --name draft` 从 weekly 派生 draft。TUI 和 REPL 都可用 `/branch [名称]` 从当前位置派生，用 `/clear [旧会话名]` 命名旧会话后开启新会话。

`--continue` 只匹配当前工作目录（包括 `-C` 指定的目录），找不到时会提示并退出。没有目录信息的旧会话仍可用 `--resume ID` 打开。全屏 TUI、行式 REPL 和无头模式会恢复活动分支、模型、连接、协议、端点、思考等级和系统提示。显式命令行参数优先，其次是会话、配置文件和默认值。

会话通过 `[[models]]` 条目的 ID 找回连接，凭据从本机重新解析。会话不会保存 API 密钥或带用户信息、查询参数、片段的端点。如果保存的地址与当前配置不符，请核对后显式传入 `--base-url` 和对应的 `--api-key`。

### GitHub PR Review Webhook

```
export SPARROW_GITHUB_WEBHOOK_SECRET="$(openssl rand -hex 32)"
sparrow --github-review --github-webhook-repo sparrow-agent/sparrow-agent
```

Opt-in 模式：GitHub webhook 收到 PR `ready_for_review` 事件后，自动创建一个**只读 review 会话**（仅 read/grep/find 工具，不能写文件、不能执行命令）并运行 review。部署前置条件：

- 监听地址默认 `127.0.0.1:3081`，端点是**纯 HTTP**，必须放在 TLS 反向代理或隧道（如 ngrok、cloudflared、Caddy）之后才能暴露公网；
- webhook secret 通过**环境变量名间接引用**（`--github-webhook-secret-env`），高熵值（`openssl rand -hex 32`），与 GitHub webhook 配置中的 secret 一致；
- 事件验签（HMAC-SHA256）、按 delivery id 去重防重放；只处理 `pull_request` 的 `ready_for_review` action，其余事件 202 忽略。

### 子 Agent 状态查询子命令

```bash
# 文本查看子任务状态快照；默认按当前 pane 过滤（若设置了 SPARROW_PANE）
sparrow subagents

# JSON 输出（顶层 {"read": <毫秒时间戳>, "snapshots": [...]}）
sparrow subagents --json [--pane <pane>] [--session <id>] [--all]
```

TUI、REPL 与 headless 运行会把 `task`（含子任务所用模型、当前活动、token 与完成状态）写入 `$SPARROW_HOME/subagents`（默认 `~/.sparrow/subagents`）下的按进程+会话隔离的快照文件（目录 `0700`、文件 `0600`）。快照在进程退出时清理；切换会话时先清除旧会话快照和行记录；读取时会剔除已死亡进程遗留的快照。headless 模式还把子任务进度输出到 stderr（含模型名与 Done/Failed/Cancelled 状态），不会污染 `--output-format stream-json` 的 stdout 事件流；TUI 在运行面板中展示模型并支持完成态即时移除行。

### 会话导出子命令

```bash
# 列出会话（等价于 sparrow --list-sessions）
sparrow session list

# 导出会话：默认 Markdown（自动脱敏凭证形态的字符串，省略系统提示词）
sparrow session export <session-id> [--format md|json|html] [--output path] \
  [--no-redact] [--include-system-prompt]
```

不指定 `--output` 时输出到 stdout，便于接入管道；`--format json` 为无损 JSONL 归档（不支持脱敏，需加 `--no-redact`）。

### 交互式斜杠命令

内置斜杠命令按功能分组：

- **模型与推理**：`/model`、`/models`、`/think`（别名 `/effort`）。
- **会话管理**：`/session`、`/status`、`/export`、`/import`、`/copy`、`/fork`、`/clone`、`/tree`、`/rewind`、`/exit`（别名 `/quit`）。
- **上下文与记忆**：`/compact`、`/memory`（持久化记忆、无限上下文与 dream 状态报告，已列入 `/help` 与补全）、`/rebuild`（从 checkpoint 重建上下文，已列入 `/help` 与补全）、`/dream [status|--dry-run]`（TUI 与 REPL 均支持：手动整理、`--dry-run` 预演、`status` 查看状态与 `[dream].model`；TUI 运行中按 Esc/Ctrl+C 取消，启动时按 `[dream].enabled` 与到期时间自动后台整理）。整理会调用模型产生额外 token 消耗；`[dream].model` 指定整理模型（支持 `[[models]]` 条目与连接），留空继承当前会话实时模型（含会话内 `/model` 切换与启动 `--model`/`--base-url`/`--thinking-level` 覆盖，API Key 经环境变量而非命令行参数传给子进程）；预演不新建 `index.db`、不写状态文件。索引记录真实检索的召回次数与最近召回时间（`recall_count` / `last_recalled_at`）并作为整理保守度参考，预演、诊断和内部预测检索不增加召回次数。
- **本地 Shell 与 Shell 逃逸**：在 TUI 或 `--no-tui` REPL 输入行以 `!` 开头可在当前工作目录直接执行 shell 命令（不启动模型轮次）：`!<cmd>` 实时打印输出并把有界输出作为 `<bash-input>`/`<bash-output>` 上下文写入会话供后续模型轮次参考；`!!<cmd>` 为**纯本地 Shell 逃逸**（对标 Claude Code / Codex 的 `!` 与上游 pigo 的 `!`），实时输出只展示在终端/TUI 卡片中，**不进入对话上下文、不持久化到会话文件**。单独输入 `!` 或 `!!` 打印用法提示；`![alt](path)` 仍按 Markdown 图片处理。支持进程组取消（REPL Ctrl-C、TUI Esc/Ctrl+C）、只读计划模式禁用及远程输入拒绝。Unix 下优先使用 `$SHELL`（回退 `bash` / `sh`），Windows 优先 `bash`（回退 PowerShell / `cmd`）。
- **只读计划**　TUI 和终端 REPL 空闲时按 Shift+Tab 或使用 `/plan [on|off]` 切换，`/plan 任务` 开始规划。Plan 与 Goal 共用 `internal/plan` 核心状态机并通过 `sparrow.plan_state` 随分支持久化，`/resume` 与 `/tree` 切回分支时会自动恢复模式与草案。规划期只向模型展示并允许执行 `read`、`grep`、`find`、`git_inspect`、`ask_user`（如有注册也允许 `ls`）与 `submit_plan`（遇到关键歧义优先调用 `ask_user` 澄清，方案就绪后结构化提交草案，纯文本澄清问答不会覆盖已有结构化草案），仍拒绝裸 `bash`、写入、编辑、调度、子任务及未识别的扩展工具（包括同名自定义 `ask_user` 插件）。用户配置的钩子仍会运行。`/plan off` 保留当前会话草案，`/plan status` 查看。TUI 规划轮产出新草案且会话空闲时弹出 4 选项批准菜单（`1` 当前上下文实现、`2` 清空上下文并在新会话实现且保留旧会话在 `/resume` 列表、`3` 转为自主 `/goal`、`4`/`Esc` 继续规划，菜单打开期间保留输入框草稿）；REPL 保持命令式直达并在草稿更新后提示下一步命令：`/plan proceed`（当前上下文）、`/plan proceed fresh` 或 `/plan fresh`（新会话并记录 `parentSession`）、`/plan goal`（自主目标）。配置 `[plan]`（`model` / `thinking_level` / `exec_model` / `exec_thinking_level`）后，SDK、TUI 与 REPL 都会在进入 Plan/批准执行/退出 Plan 时按维度自动切换或恢复模型与思考力度，切换仅作用于会话内存态，不写回 `config.toml`、不持久化 `model_change`/`thinking_level_change`；Plan 期间手动 `/model` 或 `/think` 的维度退出时予以保留。远程 `/remote-control` 提交的 `/plan`/`/goal` 命令保持 fail-closed 需在本地终端操作，Plan 模式下 `!`、`/btw`、`/rewind`、`/dream`、`/swarm` launch 继续禁用。
- **自主任务与侧线**　两端用 `/goal [--tokens N] 目标` 开始，`/goal` 查看，`/goal pause|resume|cancel|clear` 暂停、续跑、取消或清空。每次启动或恢复最多 25 轮，连续 3 轮无成功工具调用自动暂停。每轮后核算输出 token 软预算，续跑重置预算，可能产生额外请求。完成时须单独调用 `goal_complete`，并引用上一轮成功检查输出的至少 4 个字符。程序核对引文来源，任务是否达标仍需判断。`/btw [question]` 基于主上下文副本回答侧线问题，不写入主会话。
- **验收**：`/verify [--deep [--agent CONNECTION] | --diff | --last | --status]`、`/behavior diff|bisect|shrink BASE TARGET`（在隔离 worktree 中运行项目检查，不启动模型轮次；也接受“验收刚才的改动”等中文独立指令，见「独立验收」一节）。
- **信任与远程**：`/trust`、`/remote-control [stop|status]`（启动局域网 HTTP+WebSocket 镜像，手机/浏览器可配对查看输出、提交 prompt 与处理工具确认）。
- **帮助**：`/help`。

> 全屏 TUI 支持 `/resume`、`/rename`、`/new`、`/clear`、`/compact`、`/copy`、`/export`、`/btw`、`/dream` 等。使用 `/tree`、`/rewind`、`/fork`、`/clone`、`/import` 时请加 `--no-tui` 进入行式 REPL。

`read`、`write`、`edit` 共享文件版本。发现外部修改后，先重新读取文件，再决定如何修改。行式 REPL 的 `/rewind` 列出本次运行中的还原点，`/rewind N` 恢复该轮之前的文件和对话。只记录 `write` 和 `edit`，不记录 Bash。原文件超过 16 MiB、发生冲突或恢复失败时会逐项提示，已恢复的文件保留，对话位置不变。确认后可用 `/rewind N --force` 移动对话，跳过的文件仍受保护。`/tree N` 和回滚后的对话位置会立即保存，包括空根节点。

其中 `/model` 无参数时（在配置了 `[[models]]` 时）会在 TUI 中打开交互式选择器（`Enter` 切换当前会话、`Ctrl+S` 设为启动默认并写回 config.toml、`Esc` 取消）、在 `--no-tui` 中打印同一份清单（均会标记当前激活 `*` 与默认模型 `· default`）；`/model <id>` 直接切换（优先命中 `[[models]]` 配置清单，其次为 `/models fetch` 缓存与内置预置/启发式，并同步更新 `task` 子 Agent 使用的模型与上下文窗口）。`/models` 默认列出各内置 Provider 的模型与凭据就绪标记（`[set]` / `[not set]`），`/models -v` 或 `/models <provider>` 会展开解析后的真实 base URL、协议与凭据来源及末 4 位掩码，`/models fetch` 从当前端点拉取在线模型列表。`/think [off|minimal|low|medium|high|xhigh|max]` 可在运行时查看或切换推理强度（reasoning effort），空参展示当前级别，切换后自下一轮生效。`/status` 一次性展示运行时模型配置（含解析后的真实 base URL 与协议）、上下文占用与压缩、项目环境（信任 / 技能 / 插件）、凭据来源与连通性，以及遥测数据（累计与最近一次 run 的轮次、工具耗时、上下文利用率）。

在交互终端输入时，sparrow 会用灰色文字提示最近匹配的输入或斜杠命令；
输入 `/model ` 时还会从最近使用的模型和内置模型目录中匹配。按 `Tab`
或右方向键接受当前提示；当有多个匹配时，按上/下方向键可在候选提示之间
循环选择上一个或下一个，继续输入则会实时缩小匹配范围。

在全屏 TUI 中：

- **运行中引导**　TUI、终端 REPL 和配对浏览器可在运行时提交 `/steer 指令`。工具批次完成或回复结束后按顺序消费一次，可能增加模型请求。`/steer` 查询待处理数量，`/steer clear` 清空引导。普通排队、Tab 中断重定向、定时提醒相互独立。中断或结束后丢弃尚未消费的引导，REPL 在等待授权时只读取确认答案，脚本输入不预读。
- **退出与中断**：`Esc` 仅用于关闭弹窗、取消选区或中断当前运行中的任务（若有排队输入则恢复回输入框），不会退出程序；`Ctrl+C` 在存在鼠标选区时复制文本，关闭打开的 `/model` 选择器（并恢复队列），空闲且输入非空时清空草稿，空闲且输入为空时首次按下显示 `Press Ctrl+C again to exit` 提示、2 秒内再按一次确认退出（运行中首次按下中断当前任务并进入同一 2 秒退出确认窗口）；`Ctrl+D` 仅在空闲、无弹窗且输入框与队列均为空时退出；`/exit` 与 `/quit` 仍立即退出。退出已持久化过对话的会话后，TUI 会在恢复的终端中打印 `sparrow --resume <session-id>` 续跑提示（未持久化任何消息的空会话不打印）。
- **选区与剪贴板复制**：鼠标左键拖选文本松手后自动通过系统原生剪贴板与 OSC 52 双通道复制，并在状态栏短暂提示 `Copied`（选区高亮保持到下次点击/滚动/输入）；也可按 `Cmd+C`（macOS）或 `Ctrl+Shift+C`（Linux/Windows）复制当前选区或输入框内容。
- **运行中输入排队与中断重定向**：Agent 运行或 `/rebuild` 期间输入框保持可用（可继续输入、粘贴、使用命令补全）：按 `Enter` 将当前内容加入待发队列（输入框上方展示 `↳ Queued` 预览，当前 run 结束后按 FIFO 自动发送）；按 `Tab` 或 `Ctrl+Enter`（非 `/rebuild` 期间）立即中断当前运行并优先切换到新输入/排队内容；输入框为空时按 `↑` 可召回最后一条排队输入继续编辑。
- **启动告警展示**：启动期非致命配置/命令与技能诊断（如非法 `context_window`、被遮蔽的斜杠命令、格式不规范的 skill）会在横幅下方以 `[Startup warnings]` / `[Skill warnings]` 区块直接展示在对话记录顶部，不泄漏到退出后的终端。

常用 TUI 快捷键：

| 按键 | 作用 |
|------|------|
| `Shift+Enter` / `Ctrl+J` / `Alt+Enter` | 在输入框中插入换行 |
| `Tab` / `Ctrl+Enter` | 自动补全命令（斜杠菜单打开时）；运行中中断当前轮次并立即发送新输入/排队消息 |
| `Cmd+C` / `Ctrl+Shift+C` | 复制鼠标选区（若存在）或整个输入框内容 |
| `Ctrl+V` / `Cmd+V` | 粘贴剪贴板图片（插入 `[Image #N]` 占位）；无图片时回退为文本粘贴 |
| `Ctrl+O` | 展开 / 收起当前轮次（最新含可折叠项的 prompt）的工具输出与独立思考块；活动组头与思考内容保持可见 |
| `Alt+O` / `Ctrl+Shift+O` | 展开 / 收起全部历史轮次的工具输出与独立思考块（支持在 `inline_scroll` 模式下展开已滚入历史的工具输出） |
| `Ctrl+Y` | 复制整个输入框内容 |
| `Ctrl+S` | 在 `/model` 选择器中将高亮模型设为启动默认并写回 `config.toml` |
| `PgUp` / `PgDn` | 滚动对话记录 |
| `↑` / `↓` | 输入为空且有排队消息时按 `↑` 召回队列末尾项；否则光标位于首/末行时回溯已提交历史；有子 Agent 运行时选择子 Agent 行，`Enter` 展开输出 |

---

## 作为 SDK 嵌入

除命令行外，`sparrow-agent` 也提供一个公共、可导入的 SDK 包，方便把编码智能体嵌入到你自己的 Go 程序中。

sparrow 的实现代码全部位于 `internal/` 下，Go 禁止外部模块导入；`agent` 包是官方支持的接口层，所有导出类型（基本类型以及 `agent.Tool`、`agent.Event`、`agent.Usage` 等）均为 SDK 自有类型，不包含任何 `internal/` 类型，因此你的代码不会依赖任何 sparrow 内部实现。

```go
import "github.com/sparrow-agent/sparrow-agent/agent"

sess, err := agent.New(
    agent.WithModel("claude-sonnet-5-5"),
    agent.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
)
if err != nil {
    log.Fatal(err)
}
defer sess.Close()

reply, err := sess.Prompt(context.Background(), "用一句话介绍什么是编码智能体")
fmt.Println(reply)
```

- **公开包分层**：
  - `agent`：核心嵌入式 Agent 会话（`New` / `Resume`、`Prompt` / `Stream` / `StreamEvents` / `StreamContent`、并发运行时控制、审批、Go Hooks / Extension、Events v2 与动态配置）。
  - `config`：公开配置、模型目录、在线发现、脱敏凭证管理、纯 Go 图片缩放以及 Skills/Templates/Plugins 管理 API（`Store`：`NewStore` / `NewMemoryStore`、`Load` / `Save` / `Update` / `SetDefaultModel`；`Catalog`：`NewCatalog`、`List` / `Lookup` / `Default` / `MergeDiscovered`；`DiscoverModels`；`CredentialManager`：`NewCredentialManager` / `NewMemoryCredentialManager`、`Set` / `Delete` / `Status` / `List` / `ProviderStatuses` / `Resolve`；`ScaleImage`；以及 `ListSkills` / `LoadSkillBody`、`ListTemplates` / `LoadTemplateBody` / `ExpandTemplate`、`ListPlugins` / `ProbePlugin`）。
  - `schedule`：纯标准库定时任务 SDK（`MemoryStore` / `FileStore`、`ParseCron` 5 段 Cron + IANA 时区、`Runner` 含 `OverlapSkip`、`MisfireSkip` / `MisfireCatchUpOnce` 与有界 `RunRecord` 历史）。
  - `session`：纯标准库 Schema v4 树状 JSONL 会话存储（`FileStore` / `MemStore`），与 CLI（TUI / REPL / Headless / `session export`）100% 双向互通。
  - `trust`：纯标准库、并发安全的目录信任存储（兼容 `~/.sparrow/trust.json`），与 `agent.WithTrustManager` / `agent.WithApprovalHandler` 配合实现交互式工具审批。
- **默认启用工具且自动执行**：会话默认拥有全部内置工具，并且不经确认即执行（等价于 CLI 的 `--approve`）。可用 `WithToolProfile`（`full` / `coding` / `minimal` / `bash-only` 预设，支持 `config.Config.ToolProfile`）、`WithTools`（白名单，覆盖预设）、`WithDisallowedTools`（黑名单，始终优先）或 `WithoutTools`（不启用内置工具）加以约束；`WithCustomTools` 可注册调用方自有工具（配合 `WithoutTools` 得到「仅自定义工具」会话）。如需对副作用工具（默认 `bash`/`write`/`edit`，可用 `WithApprovalTools` 自定义）做交互式确认，接入 `WithTrustManager` + `WithApprovalHandler`（支持 `Once` / `Session` / `Directory` 三档授权范围，并自动透传至 `task` 子 Agent）。
- **进程内 Go Hooks 与扩展**：通过 `WithHooks` 或 `WithExtensions` 挂载 6 个生命周期钩子（`BeforeAgentStart` / `OnContext` / `OnToolCall` / `OnToolResult` / `BeforeCompact` / `OnProjectTrust`），可在进程内拦截工具、改写参数或结果、调整出站上下文或取消压缩，无需启动外部子进程。
- **技能与记忆默认关闭，外部插件仍会加载**：`WithSkills` / `WithMemory` 默认关闭，不读写本机共享技能与记忆；但只要未使用 `WithoutTools`，`agent.New` 仍会按 `$SPARROW_HOME/plugins` 发现并启动外部插件进程。如需完全隔离，请将 `SPARROW_HOME` 指向空目录。
- **会话持久化与树状分支**：通过 `WithSessionStore` / `WithSessionID` 持久化会话，用 `agent.Resume` 恢复历史会话，`SwitchLeaf` 在树状历史任意节点间跳转（可选生成分支摘要）。
- **并发控制与运行时队列**：同一 `Session` 的并发控制操作是并发安全的——可在运行期间从其他 goroutine 调用 `IsRunning` / `Abort` / `WaitForIdle` / `Steer` / `SteerContent` / `FollowUp` / `FollowUpContent` / `Subscribe` / `Close`；并发重复发起运行会立即返回 `ErrSessionBusy`（空闲时调用队列操作返回 `ErrSessionIdle`，关闭后返回 `ErrSessionClosed`）。
- **Events v2 与动态热切换**：支持 `Subscribe` 注册多路并发安全、panic 隔离的事件监听器（含 `AgentStart/End/Settled`、`QueueUpdate`、`ApprovalRequired/Resolved`、`CompactionStart/End`、`SubagentUpdate`、`ReminderUpdate`、`Error` 以及带 `TurnID`/`MessageID` 与缓存 token 统计的 `UsageEvent`）；空闲时可动态调用 `SetModel`（内置 Clean Model Switching，跨模型切换自动清洗不兼容 thinking 块且磁盘无损）、`SetThinkingLevel`、`SetTools`（支持 `*` / `name` / `+name` / `-name` 增量语法并持久化到 Schema v4）、`Compact`（手动压缩）与 `AppendUsage`。
- **会话内提醒与空闲唤醒控制**：`agent.Session` 默认不后台静默调用模型扣费（`SessionRemindersActiveRunOnly`，工具描述诚实告知模型无空闲唤醒）；交互式宿主可传 `WithSessionReminders(SessionRemindersHostWakeup)` 并结合 `Subscribe`（`ReminderUpdateEvent`）、`NextReminderFire()`（定时与防止 idle reaper 误回收）、`ClaimDueReminders(now)`（仅空闲态原子认领，与活跃 run 严格去重）、`ResetReminders()` 实现空闲唤醒，且认领文本必须绕过宿主 `/` `!` `@path` `@image:` 预处理并按纯文本投递；单次执行、批处理或已有 `schedule.Runner` 的宿主推荐使用 `WithSessionReminders(SessionRemindersDisabled)` 结构性移除三个 `schedule_*` 工具。
- **常用 Option**：`WithConfig(cfg, catalog)`、`WithModelConfig(entry)`、`WithModel` / `WithProvider` / `WithBaseURL` / `WithProtocol` / `WithAPIKey`、`WithContextWindow`（覆盖上下文窗口大小；未设时按内置模型预置窗口或默认 128K，`0` 禁用自动压缩）、`WithThinkingLevel`、`WithSystemPrompt` / `WithAppendSystemPrompt`、`WithWorkingDir`（限定文件工具根目录、bash 起始目录与 `AGENTS.md` 发现位置；bash 本身不做沙箱隔离）。

完整的可运行示例（01~12：最小调用、流式输出、模型与推理强度、系统提示词、工具策略、多轮对话、自定义 Provider、会话持久化与分支切换、信任审批与 Go Hooks、交互式运行时队列与动态控制、`config` 配置/模型目录与 `agent.WithConfig`、`schedule` 定时任务 `FileStore`/Cron/`Runner`）见 [`examples/sdk/`](examples/sdk/)，API 文档见 `go doc github.com/sparrow-agent/sparrow-agent/agent`、`go doc github.com/sparrow-agent/sparrow-agent/config` 与 `go doc github.com/sparrow-agent/sparrow-agent/schedule`。

---

## 系统提示词组装

系统提示词按三层顺序拼装（`internal/runtime/prompt.go`）：

1. **base 指令**：默认的 coding-assistant 提示词，可用 `--system-prompt` 整体替换。
2. **环境块**：工作目录、OS/架构、当前日期。
3. **`AGENTS.md` 注入**：从仓库根目录到当前工作目录，**由通用到具体**依次拼接——越靠近工作目录（越具体）的 `AGENTS.md` 排在越后，优先级更高。

`--append-system-prompt` 的内容追加在最后，按参数顺序排列；每个值若为存在的普通文件则读取文件内容，否则作为字面文本，空条目跳过。

---

## 多 Agent 编排与看板

Sparrow 提供 `swarm` 工具、TUI/REPL 的 `/swarm` 命令以及 TUI 全屏实时看板 `/swarm board`，支持把目标拆成多个独立模型 / 独立连接的 worker 并行执行或对比：

- **`/swarm` 子命令**（TUI、REPL 与 headless `-p "/swarm …"` 均支持）：
  - `/swarm` 或 `/swarm status`：查看当前 worker 列表与默认 worker 模型。
  - `/swarm models`：列出主模型、当前 `[swarm.models]` 别名、`[connections]` 连接及凭据是否已配置（只显示状态、绝不显示密钥）、可用的内置 Provider。
  - `/swarm model [spec|inherit]`：查看或设置默认 worker 模型（模型 id、别名、连接名、`connection:model` 或 `@effort` 后缀；`inherit` 恢复跟随主模型）。
  - `/swarm board [N] [--from <name>] [--kind <kind>]`、`/swarm board post [--to <t>|@t] <msg>`、`/swarm board clear`：查看/过滤、发帖、清空共享看板（文本路径）。TUI 中**裸 `/swarm board`**（不带其它参数）打开全屏实时 modal，其它 `/swarm board …` 子命令走文本输出。
  - `/swarm kill [name|all]`（默认 `all`）终止 worker；`/swarm reset` 终止全部 worker 并清空名单与看板；`/swarm help` 查看帮助。
  - `/swarm [flags] <goal>`：进入多 Agent 协调器。flags 包括 `-m/--model`（单个 worker 模型）、`--models m1,m2,...`（多模型面板/竞速）、`-n/--workers N`、`-w/--worktree`（每 worker 独立 worktree）、`--max-concurrency K`、`--thinking <level>`。**`--max-concurrency` 只是写入协调提示词的软约束**；真正的硬并发上限是 `[swarm].max_workers` 信号量（优先级 `SPARROW_MAX_SUBAGENTS` 环境变量 > `[swarm].max_workers` > 默认 4，与 `task` 共享同一信号量池）。
- **看板 modal（TUI）**：三个页签 **Board**（最新消息置顶、选中高亮、Enter/Space 展开全文）、**Workers**（状态、模型、活动、耗时、分支、worktree、错误与输出）、**Models**（主模型、默认 worker 模型、别名、连接与就绪 Provider）。快捷键：`←`/`→` 或 Tab 切页、`↑`/`↓`/`PgUp`/`PgDn` 导航、`/` 过滤、`p` 发帖（支持 `@worker` 前缀）、`c` 清空看板、`k` 在 Workers 页异步终止选中 worker（不阻塞 UI）、`r` 刷新、`Esc`/`q`/`Ctrl+C` 关闭（有查询时第一次 `Esc` 只清查询）。500ms 定时刷新只更新内存快照，不在定时器里重算模型目录；支持 Bracketed Paste 直接粘贴到发帖框/过滤框；在主屏 inline（`inline_scroll`）模式下打开看板时会和其它全屏 modal 一样临时切到 AltScreen 展示（`View()` 的 `AltScreen` 与鼠标模式同步切换），关闭后恢复主屏 inline 并冲刷延后的 scrollback。
- **权限与嵌套边界（加固上游缺口）**：
  - `swarm` 加入 `trust.SideEffectTools`，未受信目录按 A1 门拦截；`swarm` 与主会话 `swarm_board` 都在 `ValidateToolPolicy`/`ApplyToolPolicy` 与 `AllTools` 之前注册，`--allowed-tools`/`--disallowed-tools` 与 SDK `SetTools` 对它们照常生效。Plan 只读模式按类型白名单拒绝 `swarm`/`swarm_board`，TUI 也直接拒绝 Plan 模式下的 `/swarm` launch 目标。
  - `ChildToolSet` 统一排除 `task`、`swarm`、`swarm_board`：`task` 子代理不能调用 `swarm` 扇出，worker 也不能再派生 `task`/`swarm`（防递归嵌套）。worker 额外拿到的 `BoardTool` 组装后会再过一次 `ApplyToolPolicy`，因此 `--disallowed-tools swarm_board` 不会被绕过（被禁后 `swarm` 工具本身照常可用）。
  - worker 的 `RunConfig` 继承 `subagentRuntimeConfig` 的父级 `BeforeToolCall`/`AfterToolCall`（A1 审批确认与 PreToolUse/PostToolUse Hook，TUI/REPL 每轮同步到子代理上下文，headless 在 Hook 安装后同步）、Compaction 配置、工具策略与只读根限制；**SDK `SetTools` 动态收窄的工具集对 worker 同样生效**：worker 工具按 `SetTools` 后的工具名集合与 workDir 专用子工具取交集（再用 `ApplyToolPolicy` 过滤，且 `Manager` 的 `agentCtx.Tools` 与 `RunConfig` 注册表用同一过滤函数保证一致），worker 绝不会拿回用户在 `SetTools` 中移除的 `bash`/`write` 等工具；worker 系统提示只在 `swarm_board` 实际保留在工具集中时才提示使用该工具。每个 worker 的工具与 Bash `Dir` 指向其实际工作目录，独立 worktree 内 worker 的 write/edit `ExtraRoots` 收敛为空（只能写候选 worktree）。worker 每轮结束显式执行 `RunConfig.Cleanup`（取消并回收该 worker 的后台 Bash 任务）后再发布终态并关闭 `done`。
- **worktree 与 D3 基线对齐**：`workspace="worktree"`（或 `/swarm -w`）为每个 worker 在系统临时目录（`sparrow-swarm-*`）创建 `sparrow-swarm/<swarmID>/<name>` 分支的独立 git worktree，基于 D3 `workspace.CaptureBaseline` 冻结的**含未提交已跟踪修改与选定未跟踪文件**的基线叠加快照，而不是裸 `HEAD`。**不静默丢工作**：`kill`、`Reset` 或退出 `Close` 时先取消并回收 worker 及其后台 Bash，再检查 worktree——有未提交改动的保留目录和分支并报告路径；用 `DiffAgainstBaseline`（worker 当前磁盘状态相对冻结基线的差异，包含已提交改动）与 `rev-list` 提交数判断 **worker 自身是否产生了改动**：基线 overlay 带来的未提交状态本身不算 worker 改动，因此即使仓库基线本身是脏的，只要 worker 没改任何文件也没产生新提交（净差异为 0 且提交数为 0），清理时就会正常移除 worktree 目录和临时分支，绝不残留垃圾 worktree；反之只要 worker 有净改动或额外提交（或 git/diff 检查本身失败，fail-closed），一律保留 worktree 目录与分支并在 Kill 输出或退出 stderr 的 `CloseNotes` 里报告路径供找回。`CloseNotes` / 退出 stderr 会汇总保留位置供找回。
- **真实用量、预算与用量上报链**：worker 用量从子循环的 `MessageEndEvent`/`CompactionEvent` 中按 `SubAgentUsage` 累加真实 input/output/cache token（不再用字符数估算），进度事件与状态里的 `Tokens` 为真实 token 数，`OnUsage` 携带 worker 的 `Provider`/`Model` 并经非取消 ctx 汇入会话 `SetSubagentUsageHook` 上报链。成本按估算美元累计：若 provider 在 `Usage.EstimatedCostUSD` 报告了成本则直接采用；由于当前内置 provider 只回传 token 不回传价格，缺省时会按**估算费率**计算——优先使用模型对应 `[[models]]` 条目的可选 `input_price_per_million` / `output_price_per_million`（美元/百万 token），未配置时使用默认估算费率（输入及 cache token `$3`/百万、输出 token `$15`/百万，input+output+cache 按输入费率、output 按输出费率折算）。“不静默丢工作”同样覆盖 git 检查失败：`git status` 或 `rev-list --count` 查询失败/解析失败一律按“有改动需保留”处理，绝不执行 `branch -D` 或强删目录。`[swarm].max_tokens`（按 input+output 合计）与 `[swarm].max_cost_usd`（估算美元）限制当前 swarm 会话的累计预算（`0` 表示不限）：达到上限后正在运行的 worker 被取消并标记 `budget_limited`，后续 `add`/`send` 直接报预算耗尽错误。成本估算仅用于预算控制而非账单，可在模型运行中途超限时在单次请求粒度后停止（存在一定单次超额）。
- **后台结果**：省略名称或指定 `all` 的 `wait` 等待运行中的 worker，并收取已完成但尚未领取的后台结果。按名等待也会标记为已领取，按名仍可再次查询。每个 worker 只保留最近一轮，请在下一次 `send` 前领取。
- **会话隔离与取消安全**：Manager 绑定会话生命周期而非仅进程——TUI `/clear`/`/new`、`/resume`、`/branch` 与 REPL `/clear`/`/resume`/`/fork`/`/clone` 切换会话时，先调用 `Reset()` 取消并等待全部旧 worker、清理 worktree（按上述保留规则）、清空名单与看板并重置新 `swarmID`，再重绑新会话的子代理 tracker（避免旧会话 worker 事件串入新会话状态文件），同时关闭已打开的 `/swarm board` modal 并使旧 tick 失效。`SwarmTool` 与 `/swarm` slash 闭包持有同一 Manager 指针原地 `Reset`，不会捕获过期会话指针。detached（`wait=false`）worker 绝不复制父轮次的 ProgressEmitter（父轮结束后 EventStream 已关闭，避免 `send on closed channel` panic），只携带 tracker 与独立生命周期 context。进程退出经 `env.CloseSwarm`（及 SDK `Session.Close`）幂等取消并等待所有 worker 后再做 worktree 清理并打印保留位置到 stderr。
- **非沙箱边界与成本提醒**：worktree 隔离工具根和 git 分支，但不是 OS 级容器沙箱——Bash 显式使用绝对路径仍可能触及外部文件。每个 worker 每次调用都是独立的模型请求，`models`/`n`/`tasks` 扇出或后台多 worker 并行会产生成倍的模型 token 与费用消耗；建议配合 `[swarm].max_tokens`/`max_cost_usd` 与 `max_workers` 控制规模。SDK `agent` 会话同样注册 `swarm`/`swarm_board`（受工具策略约束），并在 `Session.Close()` 时回收。

## 项目信任

交互模式会检查 `bash`、`write`、`edit`、`semantic_edit`、`task`、`swarm`、`kill_bash` 和定时提醒的创建、删除操作（`swarm_board` 仅为内存留言板消息，不列入副作用工具）。全屏 TUI 在未信任的目录中会向已配对的浏览器请求确认。没有确认渠道时会阻止操作，可用 `/trust once` 授权本次会话或 `/trust on` 保存信任。信任状态按目录三态（Trusted / Untrusted / Undecided）持久化为 JSON。

- 首次在某目录启动 REPL 时会提示是否信任。
- `--approve` / `-a` 为本次运行一次性授予会话级信任，跳过首次提示并免逐次确认。
- `--approve` **只免掉确认，不放大权限**：`--allowed-tools` / `--disallowed-tools` 划定的边界是硬边界（见[工具级准入](#工具级准入)），边界外的工具不在工具集中，`-a` 也无法调用。

---

## 技能 Skills

技能是带 YAML frontmatter（`name`、`description`，可选 `allowed-tools`、`model`、`disable-model-invocation`）的 Markdown 文件，位于 `~/.agents/skills`（可用 `SPARROW_SKILLS_DIR` 覆盖）：

- 支持扁平的 `*.md` 与嵌套的 `<name>/SKILL.md`；符号链接的技能目录和文件会被跟随加载（损坏的链接作为非致命警告跳过）。
- 每个技能在 REPL 中暴露为 `/skill-name` 斜杠命令（展开正文为 prompt，支持 `$ARGUMENTS` 替换），也可作为子 Agent 工具运行。
- `--no-skills` 禁用技能发现；格式错误的技能会被非致命地跳过。

### 模型自动调用（渐进式披露）

除了手动的 `/skill-name` 调用，技能还可被模型**自动调用**。sparrow 采用两级渐进式披露：系统提示的 `<available_skills>` 块里每个技能只占一行——`name`、截断到 80 字符的 `description` 摘要、以及 `SKILL.md` 的绝对路径；模型在任务匹配某技能的摘要时，用 `read` 工具按需加载该文件，拿到**完整描述**和技能正文，从而在技能数量增多时保持线性且较小的上下文开销。

- **当 `read` 或 `bash` 工具可用时**自动调用生效（优先引导使用 `read`；仅剩 `bash` 时引导使用 `bash` 读取技能正文；`--no-tools` 或同时屏蔽 `read` 与 `bash` 时不注入 `<available_skills>`）。
- 在 frontmatter 中设置 `disable-model-invocation: true` 可将某技能排除出 `<available_skills>`（模型不会自动调用它），但它仍可通过 `/skill-name` 斜杠命令显式调用。

---

## 提示词模板

提示词模板是可复用的 Markdown 片段，在 REPL 中输入 `/name` 即可展开为完整 prompt（对标 [pi prompt templates](https://pi.dev/docs/latest/prompt-templates)）。模板可带 YAML frontmatter，支持位置参数、默认值与切片。

### 发现来源与优先级

sparrow 从以下来源非递归加载 `*.md` 模板（文件名去掉 `.md` 即命令名）：

| 来源 | 路径 / 配置 | 优先级 tier |
|------|-------------|-------------|
| 项目级（受信任时） | `.sparrow/prompts/*.md`（仅当项目受信任） | project |
| 全局 | `~/.sparrow/prompts/*.md` 与 legacy `~/.sparrow/commands/*.md` | global |
| 包安装 | `sparrow install` 安装到 `~/.sparrow/prompts` | global（并入全局） |
| 配置 | `~/.config/sparrow/config.toml` 的 `prompts = ["./my-prompts", "/abs/x.md"]` | settings |
| CLI | `--prompt-template <path>`（可重复，文件或目录） | cli |

同名模板按 tier 解析：**project > global > settings > cli**，败者丢弃并在启动时报告；built-in 斜杠命令始终胜出。`--no-prompt-templates` 关闭全部模板发现（内置命令与技能不受影响，与 `--no-skills` 互相独立）。

### 模板格式

````markdown
---
description: Review PRs from URLs with structured issue and code analysis
argument-hint: "<PR-URL>"
---
Review the PR at $1. Focus on:
- Bugs and logic errors
- Security issues
- Error handling gaps
````

- `description`：可选；缺省时回退为正文首个非空行。
- `argument-hint`：可选；在 Tab 补全与 `/help` 中以 `name <hint> - description` 形式展示。用 `<angle>` 表示必选参数、`[square]` 表示可选。
- 正文是 prompt 模板，支持下面的参数语法。

### 参数语法

| 语法 | 含义 |
|------|------|
| `$1`、`$2`、… `$N` | 第 N 个位置参数（1-indexed；越界为空） |
| `$@` / `$ARGUMENTS` | 全部参数以单空格连接 |
| `${1:-default}` | arg1 存在且非空则用 arg1，否则用 `default` |
| `${@:-default}` / `${ARGUMENTS:-default}` | 全部参数非空则用之，否则 `default` |
| `${@:N}` | 从第 N 个起的所有参数 |
| `${@:N:L}` | 从第 N 个起的 L 个参数 |

调用示例：

```
/review https://github.com/owner/repo/pull/123
/component Button "onClick handler" "disabled support"
/summarize            # 模板用 ${1:-7} 时回退为 7 条要点
```

> 分词遵循 shell 引号规则：`Button "click handler"` 被切分为 `["Button", "click handler"]`。未闭合引号会回退为把原始串整体作为 `$ARGUMENTS`，保证可用。

## 插件

外部插件从 `$SPARROW_HOME/plugins`（默认 `~/.sparrow/plugins`）发现：

- **形态与协议**：插件是位于该目录下的**可执行普通文件**（子目录与无执行位文件会被忽略），可用任意语言编写。sparrow 将其作为子进程启动，通过 stdin/stdout 走**按行 JSON-RPC 2.0**：`initialize` 握手返回 manifest（10s 超时），`tools/call` 调用工具，`event` 单向推送事件，`shutdown` 通知退出。
- **插件反向请求（`ui/ask`）**：插件在执行 `tools/call` 期间可向宿主发送 JSON-RPC 请求 `ui/ask`（参数 `{question, header?, options?, multiSelect?}`），向用户提问并取回 `{answer, cancelled?}`：TUI 弹出模态问答框（支持 ↑/↓ 选择、Space 多选、自由输入、Enter 确认、Esc 取消），`--no-tui` REPL 在终端按编号或文本提示输入（若 REPL 回合由 `/remote-control` 远程设备触发且浏览器在线，问题同步到浏览器，回答由配对设备返回，也可在本地按 Ctrl+C 取消）；`-p` 无头模式无交互界面，返回不可用错误由插件反馈给模型。
- **可提供工具、斜杠命令与事件订阅**：manifest 中的 `tools[]` 注册额外工具（工具名不做命名空间隔离，与内置或其他插件重名时会被静默丢弃）；`commands[]` 注册 `/命令`（内建命令优先，重名会被压制并提示 shadowed）；`events[]` 声明订阅的生命周期事件（如 `agent_start`、`tool_execution_end` 等，单向 fire-and-forget，单次投递 2s 超时，不含凭证）。
- **容错发现与禁用**：启动失败或崩溃的插件会被记录并跳过；对已退出插件的工具调用返回错误结果，不影响主进程。`--no-tools` 会整体跳过插件发现；也可在 `config.toml` 顶层配置 `disabled_plugins = ["plugin-name"]`（按文件名或完整路径匹配）按需禁用特定插件。

---

## Go 语义工具

Go 语义工具默认**全部关闭**（`[semantic].enabled = false` 时不注册任何语义工具、不建索引、也不启动任何语言服务器进程）。可通过 `config.toml` 的 `[semantic] enabled = true` 或单次 CLI `--semantic`（`--no-semantic` 覆盖关闭）按需启用：

| 工具 | 层级与实现 | 作用与边界 |
|---|---|---|
| `repo_map` | L0（`go/parser`，纯标准库，无需 gopls） | 按 token 预算输出目录下非测试 `.go` 文件的顶层声明签名大纲；跳过 `.git`/`vendor`/`node_modules`/`testdata` |
| `symbol_inspect` | L0（`go/parser`） | 返回指定符号的实现源码、文档中的行为约束线索、同包相关测试文件与未验证假设、估算 token 成本 |
| `blast_radius` | L1（`go/types` 包内静态引用分析） | 按声明对象区分同名方法和局部变量，类型信息不足时回退到短名匹配并标记低置信度。给出包内调用方与优先运行的相关测试建议，并显式携带 `confidence`（low/medium/high）、`incomplete` 和 `unresolved`（包内识别到的接口动态分派、反射等）。跨包调用方不逐条扫描，仅通过 `incomplete=true` 表示可能遗漏 |

四个工具（含下方 `semantic_edit`）都在 `--allowed-tools`/`--disallowed-tools` 过滤和 SDK `SetTools` 动态工具管理之前注册，因此工具白名单/黑名单照常生效。**Plan 只读计划模式**只放行前三个带显式只读标记的工具，`semantic_edit` 与 `bash`/`write`/`edit`/`task`/`swarm` 一样被类型白名单拒绝。

- **路径根边界**：所有四个语义工具（含 `semantic_edit`）的 `file`/`dir` 都通过文件工具共享的物理路径边界（`resolveWithin`，含符号链接解析）校验，越出工作区根目录的路径和符号链接一律拒绝。在 `--workspace=worktree` 模式下根目录为候选目录，语义编辑同样发生在候选内。
- **`semantic_edit`**（副作用工具，已加入 `trust.SideEffectTools`）：按 `symbol_path`（如 `func:Add`、`func:(*Svc).Run`、`type:Config`）替换一个顶层声明。`func:Name` 只匹配顶层函数、永不误配同名方法 `(*Svc).Run`；不带前缀的裸名字若同时命中函数/方法或多个声明会 fail-closed 并报出候选精确路径供重试。**为防止静默删除同组兄弟声明，`type (...)`/`const (...)`/`var (...)` 多 spec 分组块或多名字声明（`var a, b = ...`）会明确拒绝替换（提示改用 `edit`）；replacement 必须恰好是一个声明**。写入前依次校验：文件路径与 `.go` 后缀、读取当前字节并核对可选的 `expected_digest`（SHA-256，可带 `sha256:` 前缀）、原文与替换后源码都通过 `go/parser` 语法解析；随后走 A3 统一的版本化原子写入（外部修改或并发版本不一致时拒绝并提示重新读取），保留原文件权限、写入回滚快照并触发变更监听，返回 diff/路径结果。相关测试与 `blast_radius` 的目录扫描只读取常规文件，**不跟随任何符号链接 `.go`/`_test.go` 文件**。`gopls` 启动初始化与并发 `CheckFile` 的版本递增/发送顺序均已串行化。
- **LSP 帧格式与诊断可信度**：`internal/jsonrpc` 保留默认按行分帧供 MCP/插件/子任务使用，新增可选 `Content-Length` Header 分帧、双向请求与通知分发以及请求取消通知。`semantic_edit` 在写完并经 `gopls` 检查时返回诊断状态标签：
  - `complete`：收到匹配当前文档版本（或省略版本时经过静默窗口确认）的 `publishDiagnostics`，才列出错误；版本过期的诊断直接丢弃，绝不冒充本轮 clean 结果。
  - `pending`：语言服务器在超时内未确认该版本（或取消）——**绝不表示 0 错误**。
  - `unknown`：本机无 `gopls` 或无法启动语言服务器——前三个 parser/types 工具照常工作，`semantic_edit` 仍正常完成 parser 与 A3 版本检查并明确输出 `[diagnostics: unknown (gopls unavailable...)]`。
- **资源与授权**：`gopls` 按需懒启动（子进程环境经 `provider.ScrubEnv` 去除 `*_API_KEY`/`*_TOKEN`/`SPARROW_*` 等敏感与内部变量，保留 `PATH`/`HOME` 等运行所需变量），每个工作区只使用一个长生命周期实例，在 CLI 会话退出或 SDK `Session.Close()` 时以有界超时发送 `shutdown`/`exit` 并强制回收进程。启用语义工具本身没有额外模型请求（只有工具调用本身的模型上下文成本）；`semantic_edit` 仍需通过常规工具审批（未受信目录按 A1 门拦截）。`sparrow doctor` 会在 `[semantic].enabled=true` 且未找到 `gopls` 时给出非阻塞提示。

> `blast_radius` 是 L1 静态近似：**只能用于决定优先运行哪些测试，绝不能单独作为跳过其它测试的依据**。动态接口调用、反射、`go:build` 标签与跨包调用都可能不在其覆盖内。

## 隔离工作区

默认 `workspace.mode = "direct"`，文件工具和 Bash 直接在项目目录运行。开启 `worktree` 模式（CLI `--workspace=worktree` 或 `config.toml` 的 `[workspace] mode = "worktree"`，CLI 优先，需位于至少有一个提交的 git 仓库内）后，Sparrow 会在会话装配前执行以下流程：

1. **冻结不可变基线**：记录当前 `HEAD` 提交，并叠加已被 git 跟踪的已暂存/未暂存修改（包括已跟踪的 `.env` 等文件，保持用户未提交现场一致）以及未跟踪的非忽略文件。未跟踪的 `.env*`、`*.pem`、`*.key` 和大文件（默认 >16MiB）或构建目录会被有意排除并列入 `Baseline.Skipped`（可用 `/workspace status` 查看），避免把本机私密配置或缓存带进候选区。
2. **创建独立候选 worktree**：在系统临时目录（`0700`）下基于 `HEAD` 创建 detached `git worktree` 并写入基线覆盖层（若从仓库子目录启动，候选 worktree 根与原仓库补丁应用根统一对齐到 git 仓库顶层，保证补丁路径一致）。**主会话的文件工具、`bash` 工作目录和 `task` 子代理的文件/shell 工具都以该候选目录为根**；候选 write/edit 的额外可写根（`ExtraRoots`）被清空，只写候选目录。候选拥有独立的文件快照记录器和工作区级后台任务上下文。会话的 `Cwd`、信任判断和项目配置仍归属原项目根。
3. **原目录保持不变**：模型在候选目录中的修改不会改动原仓库文件；原仓库里用户已有的其它未提交改动也不会被回滚。候选补丁计算始终是 **候选目录 − 基线**，而不是候选目录 − `HEAD`（因此不会把用户原有的未提交修改误当成候选改动回写或重复报告）。

### 交互端 `/workspace` 命令

`--workspace=worktree` 会话中（TUI 与 REPL）提供内置 `/workspace`：

- `/workspace status`：查看原仓库、候选目录、基线 ID、变更文件数、是否已应用及被排除的未跟踪基线文件。
- `/workspace diff`：查看候选相对基线的补丁预览（显示过长时截断并标注；完整补丁在退出时另存恢复文件）。
- `/workspace apply`：**显式应用**候选未应用补丁回原目录（支持多次应用：每次成功后内部“已应用基线”会更新为刚写入的状态，后续只计算相对最近应用状态的增量）。应用前执行冲突预检（目标路径摘要必须与基线一致、路径与父目录 symlink 不越出原仓库）；若用户在运行期间修改了同一文件，报冲突并**一个文件都不写、绝不覆盖用户修改**。应用过程先在 `$SPARROW_HOME/workspace-journal`（`0700`/`0600`）落盘 pre-image 备份和原子写的 write-ahead 日志，再逐文件原子替换并校验结果摘要；中途失败会自动按 pre-image 备份回滚已写文件并报告回滚情况。
- `/workspace discard`：在尚未应用前把候选目录重置回冻结基线（同时重置候选文件快照缓存）。已应用后不会用 discard 去改动原目录。
- `/workspace recover`：若进程在 apply 中途崩溃（日志存在 `completed=false` 且未回滚的记录），从磁盘 pre-image 备份逆序恢复未完成应用并标记记录，可安全重复执行。注意：跨进程崩溃时用户应先在恢复后的新会话里运行 `/workspace recover`，不要直接继续盲目 apply。

### headless 行为与退出清理

- Git 忽略的未跟踪文件不进入补丁或恢复包，清理候选时会删除。交互式会话可在退出前用 `/workspace status` 检查并自行复制需要保留的文件。headless（`-p`）没有此命令入口，通常在清理后才输出退出警告，无法从恢复包找回这些文件。状态和退出摘要显示数量与前 20 个路径，跳过 node_modules 和 .venv 目录。扫描失败会保留候选。GitHub Review 服务使用独立的 PR 检出，启动固定为 direct。SDK 可通过 WithConfig 显式开启 worktree，关闭时不自动应用。
- `sparrow -p "..." --workspace=worktree` **默认不自动修改原目录**：运行结束后把未应用的 Git 跟踪和非忽略未跟踪变更（含文件字节、权限、符号链接目标、重命名/类型变化）无损保存为 `$SPARROW_HOME/workspace-patches/*.json`（附人类可读 `.patch` 预览），随后销毁候选 worktree，并在 stderr 打印保存路径。事后可用内置命令 **`sparrow workspace apply <bundle.json> [--root <原仓库路径>]`**（省略 `--root` 时自动解析当前目录所属 git 仓库的顶层目录，不会误写到子目录） 冲突预检后回放该 JSON 恢复包（也可在隔离会话中用 `workspace.LoadPatchBundle` + `ApplyPatchBundle` 回放）。
- 加上显式 `--workspace-apply` 时，运行结束后自动执行带冲突预检和日志回滚的应用：成功则退出码保持原运行结果；**冲突或应用失败时不覆盖用户文件**，同样保存恢复包到 `workspace-patches`、返回非零退出码，并**在磁盘上保留候选 worktree 目录**供手动恢复（stderr 打印保留路径）。若最终差异计算或恢复包写入本身失败，同样返回非零退出码并保留候选目录，绝不带着未保存改动删除候选。若基线本身不完整（非 git 仓库或无提交），`--workspace=worktree` 直接拒绝启动而不是静默退回 `direct`。
- **候选提交与冲突**：候选内的 Git 提交按相对冻结基线的最终文件差异交付，不回放提交历史。POSIX 平台冻结基线时会逐个读取干净已跟踪普通文件的权限元数据，不读取其内容。候选会恢复这些权限，即使 Git 只记录可执行位或检出时使用了不同的 umask。回写前检查原文件权限是否已变化。恢复时只回滚仍匹配日志后态的文件，遇到外部修改会保留现场并报告冲突。
- **退出清理顺序**：所有正常退出路径都会先停止接收候选新工作、取消工作区上下文并**在计算最终 diff/自动应用/保存恢复包之前**终止和回收候选后台 Bash 任务子进程（避免后台构建/格式化在快照后又写入文件），完成保存后再执行清理回调并用 `git worktree remove` 移除候选目录；若保存或自动应用失败则保留候选目录在磁盘上。持久化日志元数据保留在 `workspace-journal` 供审计。

> **隔离边界说明**：worktree 提供的是**工具根目录与工作目录隔离**和可恢复的文件补丁应用，不是操作系统级容器沙箱。文件工具通过路径边界与可写根限制在候选内；但模型若在 `bash` 命令里显式写绝对路径（如 `/原仓库/...`）或访问网络，shell 本身仍具有当前用户权限。请始终在受信/经审批的权限模式下使用。`--workspace=worktree` 不能与 `--no-tools` 同用（没有内置工具就没有候选执行载体）。

## 自动交付验证

自动交付验证（delivery gate）默认**关闭**。开启后，Sparrow 会在模型本轮自然结束（准备交还控制权）时，对**本轮改动涉及的 Go 包**自动执行编译与测试检查，未通过时把失败原因回送给模型修复，避免“模型声称已完成但代码编译不过/测试红”的假完成。它面向 **Go 模块项目**（有效工具根目录下存在 `go.mod`）。可通过 `config.toml` 的 `[review]` 或 CLI `--review` / `--review-level` 开启：

```toml
[review]
enabled = true
level = "standard" # minimal | standard | thorough（默认 standard）
```

它与 `--github-review`（GitHub PR `ready_for_review` webhook 的只读代码审查）互不相干，不提供独立的 `/review` 内置命令。

- **分级**：
  - `minimal`：对改动包经 `go list` 展开非测试包后逐包执行 `go build -o <临时目录文件>`（每次构建后立即删除临时产物并清理临时目录，不往仓库写任何二进制）+ AST 风险分析。
  - `standard`（默认）：`go build` + `go test -json -count=1`（禁用测试缓存）+ AST 风险分析。解析结构化事件区分通过、失败、包编译失败、超时/取消、零测试匹配与全部跳过，绝不把 exit 0 或缓存命中直接当通过。
  - `thorough`：在 `standard` 基础上追加 `go test -race -json -count=1`（每个检查命令独立限时 3 分钟）。GOOS/GOARCH 不在 race 支持列表（如 Windows、32 位架构）、`CGO_ENABLED=0` 或 PATH 上无 C 编译器（`cc`/`gcc`/`clang`）时不运行 race，并在摘要中明确标注 `race unavailable`（绝不假称跑过 race）。`go build` 目标（含 `go list` 展开与显式目录过滤）不会把仅含 `_test.go` 而无非测试 `.go` 文件的目录送入单包编译（这类目录仍由 `go test` 覆盖）；跨包重命名会同时把新旧路径所属包纳入验证范围。验证子进程环境统一经 `provider.ScrubEnv` 剥离 `*_API_KEY`/`TOKEN`/`SECRET`/`PASSWORD` 等凭证形态变量与 `SPARROW_*` 内部变量（保留 `PATH`/`HOME`/`GOCACHE` 等），防止测试代码把宿主密钥打印进失败摘要或会话日志。
- **改动检测与基线**：每次顶层 run 开始（`BeginRun`）用 D3 的 `workspace.CaptureBaseline` 冻结含用户未提交现场的基线，结束时用 `DiffAgainstBaseline`（候选当前状态 − 基线）识别本轮新增改动，因此**不会把用户在本次运行前就有的未提交修改算成模型改动**，也能捕捉 `bash` 命令改动的 `.go`/`go.mod`/`go.sum` 文件（`go.mod`/`go.sum` 变更扩大到 `./...`，否则按变更 `.go` 所在包验证，已删除包目录自动跳过）。非 git 目录无法做 git diff，降级为跟踪 `write`/`edit`/`semantic_edit` 经 `FileSnapshotRecorder` 记录的路径（非 git 目录中纯 Bash 绕过文件工具写入的改动不在检测范围内；非 git 目录的 AST 前后对比风险分析使用 A3 快照记录器保存的修改前内容，同样覆盖删测试/`t.Skip` 等检查）。
- **证据版本绑定与过期失效**：`CandidateSnapshotID` 由基线 ID 与全部变更文件当前内容摘要确定性计算（不使用随机时间戳）。`Evidence` 只有在 `Provenance == runtime_observed`、`Status == passed` 且 `CandidateSnapshotID` 等于当前快照（`IsEffectivePass`）时才算有效通过。文件快照记录器上的变更监听（`AddChangeListener`，与 `/rewind` 等既有 `OnChange` 并存不覆盖）会在任何写/编辑/语义编辑后调用 `EvidenceStore.InvalidateAll()` 把旧证据标记为 `stale`；若验证运行期间文件又被并发改动，本轮证据同样作废且该次验证判为未通过。验证日志只记录摘要与 digest（`ArtifactDir` 为空，不往磁盘散落日志文件）。
- **信任与授权（安全前提）**：`go build`/`go test` 会执行仓库代码，因此**只在受信目录执行**——TUI/REPL 动态查询 `trust.Manager.IsTrusted`（涵盖 `--approve` 会话信任与 `/trust`），headless 检查 `--approve` 或持久化信任库。未受信目录即使检测到 Go 变更也**绝不执行** `go build`/`go test`，而是跳过并报告“未验证（目录未受信）”，这不视为验证通过，也不改变 headless 原退出码。
- **回送上限与失败分类**：构建失败、测试失败、包编译失败，以及硬性测试削弱（**删除已有 `Test*` 函数或新增 `t.Skip` 调用**）会回送模型修复，**每次 run 最多回送 2 次**（`MaxRetries = 2`）；若回送后代码完全未变也不会重复空转回送，而是直接报告未解决。测试断言数或 `err != nil` 检查数减少只记为低严重度软提示（`test_metrics_changed`），重构测试不会被误报打回。超时/基础设施错误（非代码测试失败）**不回送模型**（避免为环境问题白烧模型轮次），直接报告 `could not complete` 并不视为通过。
- **与 steer / 定时提醒 / goal / Stop Hook / Plan 共存**：gate 挂在 `OnStop` 链上且排在 `GetFollowUpMessages` 之后，因此 `/steer` 和 `schedule_*` 到点提醒总是先被消费、不会被 gate 吞掉，消费完后的 settle 仍会执行验证；gate 阻塞时会让 steering 的 settling 状态复位。`/goal` 活跃期走 goal 的 `GetFollowUpMessages` 续跑，goal 完成或预算耗尽即正常结束，不与 gate 争抢循环。Stop Hook 在 gate 通过（或回送耗尽）后才执行；Plan 只读模式无 diff 自然跳过。gate 自身不回送 `task` 子代理（只在主会话 run 接线）。
- **展示、headless 退出码与 worktree 应用**：
  - TUI 在 `runEndMsg`（UI 线程）把回送通知与最终摘要写入 transcript 系统块；REPL 在 `streamRun` 结束打印到会话输出；headless 把通知与摘要写到 **stderr**（`stream-json` stdout 事件流保持干净 JSON）。只读或未改 Go 文件的轮次不输出验证摘要。
  - headless 只有在**实际运行了验证且最终未通过**时才在 run 本身成功的情况下返回非零退出码（`1`）；只读无变更、未信任跳过不影响原退出码。
  - 同时开启 `--workspace=worktree` 与 `--review` 时，验证在候选 worktree 内执行；若同时指定 `--workspace-apply`，**验证未通过会拒绝自动应用**候选改动（保留未应用候选并返回非零），验证通过才按原规则自动应用。退出时先停止 Swarm worker 和后台任务，再核对最终补丁。Go 改动未验证（包括跳过验证）或最终补丁与验证版本不一致时，拒绝自动应用、保存恢复包并返回非零。
- **成本**：启用 gate 本身不调用模型，但**每次验证会在本机执行真实的 `go build` / `go test`（thorough 还有 `-race`）消耗 CPU/时间**；若验证未通过触发回送，每次失败最多额外产生 **2 轮模型请求**（含失败摘要上下文）。子进程放在独立进程组，超时/取消时通过 `internal/procgroup` 杀死整棵进程树，避免遗留测试子进程。

### 独立验收（`sparrow verify` 与 `/verify`）

除自动交付门（`[review]`）外，还提供**不依赖模型会话**的独立验收入口，移植自上游 pigo v0.5.45 的证据化验收引擎：

```bash
# 在临时 git worktree 中跑项目检查（默认不调用模型、无需 API Key）
sparrow verify
sparrow verify --deep --timeout 5m
sparrow verify --base origin/main --strict --json
sparrow verify --regression --base HEAD --strict      # 要求基线失败、候选通过
sparrow verify --require '重复退款只扣一次 => TestRefundOnce'
```

- **检查发现与配置**：默认按项目清单与测试文件自动识别 Go（受影响包 `go build`/`go test`，`--deep` 追加 `-race`）、Python（`unittest`/`pytest`/`compileall`）、Node/JS/TS（`node --test`/npm 脚本）、JVM（Maven/Gradle）、Rust（`cargo test --offline`）与 `make test`。也可在项目内放置 `.sparrow/verify.toml`（`version = 1`，`[[checks]]` 支持 `name`、`command`（argv 数组，不经 shell）、`dir`、`paths`（`*`/`**` glob）、`report`（`tap`/`junit`/`json`）、`deep`、`timeout_seconds`、`requirements`）接入其他语言或业务测试，未知字段会被拒绝。配置本身按「目录 + TOML 内容摘要」单独授权：首次或内容变更后在已受信目录执行 `sparrow verify --trust-config` 保存授权，`--approve` 仅单次信任项目与配置。授权只绑定目录与 TOML 文本，不包含被调用的脚本或依赖。
- **证据与退出码**：报告按版本绑定基线/候选快照、补丁摘要、验收计划与环境；`--json` 输出单个 version 1 对象（`verdict`、`passed`、`base_commit`、`candidate`、`checks`、`gaps`，含契约时还有 `contract_id`/`requirements`/`coverage`/`baseline_checks`/`replayed_tests`）。退出码 `0` = 无阻断项，`1` = 验收失败，`2` = 参数/授权/配置/执行错误。**非严格模式下 `unknown` 也可能返回 0，CI 建议始终加 `--strict`。** 子进程环境经 `CheckEnvironment()` 白名单构造（只透传 `PATH`/`HOME`/Go 缓存等，不含任何 provider 凭据与 `GOFLAGS` 之类外部覆盖），测试日志可用 `t.Log("SPARROW_OBSERVE ...")` 或 `report = "json"` 输出有序观察值，`--diff`/`--regression` 会逐项比较。
- **交互式 `/verify`（TUI 与 `--no-tui` REPL）**：`/verify` 按最近一次代码任务的改动文件就近查找项目运行检查（一个模块失败继续检查其它模块）；`/verify --deep` 追加竞态等更全面检查；`/verify --deep --agent reviewer` 通过用户配置里的 `reviewer` 连接（`[connections.reviewer]`）做无工具单轮独立提案，运行「仅使用请求中给出的函数、参数为 bool/int/短字符串」的临时测试，仅当基线可比较且候选违反时才算失败，其散文建议绝不拼进修复提示上下文中；`/verify --diff` 比较任务开始时冻结的基线与当前候选；`/verify --last` 只读查看本会话最近报告（文件或环境变化时标记 `STALE`）；`/verify --status` 查看会话自动验收是否开启与默认检查级别，只读计划模式或权限受限时说明原因（只读计划模式下仅允许 `--last` 与 `--status`）。`/verify` 不启动模型轮次、不修改对话历史；工作区未受信或 bash 工具不可用时拒绝执行并返回 unknown。模型连接解析与验收对象绑定均在受信检查通过、输入冻结之后发生，`sensitiveReviewText` 命中的任务不会把源码片段发给模型。
- **任务描述里的整数示例**：在修复需求里直接写明输入与期望结果（例如 `修复负数价格，Price(-2) 应该返回 0，Price(1) 仍然返回 1。`），每次最多四个示例；`Price(-2)` 从失败变为通过可作为复现与修复证据，“仍然”要求新旧版本都通过。支持改动文件中可唯一定位的 Go、Python、JavaScript 或 TypeScript 顶层函数，示例只接受单个整数入参和整数返回值；目标不唯一、超出数量限制或执行结果不完整时记为 unknown（不会因此放行）。交互式 `/verify` 的报告与 `sparrow verify --require 'Price(-2) 应该返回 0' --json` 报告中的 `examples` 字段都会逐项列出示例结果。
- **交互式 `behavior` 与中文指令**：TUI 与 REPL 可直接输入 `/behavior diff|bisect|shrink BASE TARGET [flags]`（纯本地对比，不请求模型；只读计划模式不可用，路径相对会话目录，接受 `--contract`/`--out`）。独立的中文指令会翻译成对应的固定本地命令并在结果首行回显，例如“验收刚才的改动”→“/verify”、“查看上次验收报告”→“/verify --last”、“查看自动验收配置”→“/verify --status”、“比较 main 和 feature/shop 这两个分支”→“/behavior diff main feature/shop”；问句、带其它参数或未识别的表达仍按普通对话发送给模型。上游的多候选比较（`/behavior compete`）与 `/auto`、`/cause`、`/bench` 未移植：其中 `/behavior compete`、`/auto`、`/cause`、`/bench` 的上游中文指令（如“比较 fix 和 free，挑出更好的实现”“查看验收历史”“分析哪些改动修复了问题”“把 base 到 fix 的改动精简成 small.patch”“回放最近 30 组历史改动”“从检查点 price 继续修复负数价格，文件是 price.go”）只会返回未移植提示，不会执行本地操作；数量不符合 1–100 的表达（如“回放最近 0 组历史改动”）会被拦截并返回范围提示；其余参数不合规的表达（绝对路径或含 `..` 的路径、多带 `--approve` 等其它参数）以及问句、否定和其余未识别的输入仍按普通对话发送给模型。上游 v0.5.47 的“验收助手，”前缀同样被识别：先按本地规则匹配，匹配不到时直接返回未移植提示，不会为提取参数额外发起一次模型调用。
- **隔离边界**：验收始终在临时 detached worktree（`core.hooksPath=/dev/null`）中执行，只隔离文件写入，**不隔离主机与网络**（工作树仍可访问凭据文件、内网或被执行的测试副作用）。请仅对已审阅的可信项目运行，不要对外部 PR 直接使用 `--approve`。

### 行为对比与契约（`sparrow behavior`）

```bash
sparrow behavior diff HEAD~1 HEAD
sparrow behavior diff origin/main HEAD --strict --json
sparrow behavior bisect v1.0 HEAD --contract cases.json --strict
sparrow behavior shrink v1.0 HEAD --contract cases.json --out small.json
sparrow verify --json > report.json && sparrow behavior capture report.json > cases.json
sparrow behavior contract list|diff|evolve|deprecate|retire ...
```

- `diff` 把两个本地 Git 引用固定到具体提交，在临时 worktree 中用同一套检查运行（基线优先读基线的 `.sparrow/verify.toml`，否则按项目清单识别），输出 `deltas`（`regression` / `fixed` / `unchanged` / `contract_violation` / `accepted` / `unknown`）。新回归与违反显式契约退出 1；`fixed`/`unchanged`/`accepted` 退出 0；两版都失败、用例新增或缺失、观察值未获批准变化、测试定义或执行脚本被改动、缺少可比证据记为 `unknown`（`--strict` 下也退出 1）；参数/权限/引用/执行错误退出 2。
- `bisect` 沿目标提交的第一父链定位首次回归提交（基线必须是该链上更早的提交）；`shrink` 基于函数 `cases` 契约做 delta-debugging 缩减 reproducer。
- `capture` 从 `sparrow verify --json` 导出契约草案；`contract list|diff|evolve|deprecate|retire` 纯本地管理版本化契约（`contract diff OLD NEW` 检测破坏性变更并退出 1，不检查实现是否符合契约，实际回放仍用 `behavior diff`）。
- 契约与 `behavior` 命令**不请求模型**；执行历史提交代码同样需要 `--approve` 或已受信项目。

## Hooks

Hooks 让你在 Agent 生命周期的关键节点运行**自定义 shell 命令**或**模型评估**，无需写 Go 或编译插件即可拦截、注入或观察 Agent 行为（对标 Claude Code 的 hooks）。命令 Hook 以你**当前用户身份**执行，通过 stdin 收到一份 JSON、通过退出码与 stdout JSON 影响 Agent；`prompt` 与 `agent` 模型 Hook 读取同一份事件 JSON，并返回相同结构的决策 JSON。

Hook 类型：
- `command`（默认）：执行 `sh -c` 命令，按退出码和 stdout JSON 判定。
- `prompt`：不带工具、不带会话历史地发起**一次额外模型请求**（思考关闭，输出上限 512 token），适合轻量分类/审查；会产生额外模型 token 成本。
- `agent`：运行一个**只读受限子代理**（仅可使用内置 `read`/`grep`/`find`/`ls` 检查工具，不使用 `bash`/`write`/`edit`，也不会递归触发其他 Hook），可自行读取工作区证据后给出决策；会产生多轮模型请求成本。两类模型 Hook 都不安装子代理 Hook，且工具执行仍在原有权限边界内，不会绕过信任或审批门。

### Hook 点一览（9 个）

| 事件 | 触发时机 | 能否阻断 | 关键输入字段 |
|------|---------|:-------:|-------------|
| `PreToolUse` | 工具执行前 | ✅ | `tool_name`, `tool_input` |
| `PostToolUse` | 工具执行后 | 反馈 | `tool_name`, `tool_input`, `tool_response` |
| `UserPromptSubmit` | 用户提交 prompt 后、进入模型前 | ✅ | `prompt` |
| `Stop` | 主 Agent 一轮自然结束时 | ✅（要求继续） | `stop_reason` |
| `SubagentStop` | 子 Agent 结束时 | ✅（要求继续） | `stop_reason` |
| `SessionStart` | 会话开始 / 恢复 | 注入 | `source`（`startup`/`resume`） |
| `SessionEnd` | 会话结束 | 观察 | `stop_reason` |
| `PreCompact` | 上下文压缩前 | 观察 | `trigger`（`manual`/`auto`） |
| `Notification` | Agent 发出通知时（当前实现保留了该事件类型，但生产路径暂未触发） | 观察 | `message` |

### 输入 JSON（写入 hook 的 stdin）

sparrow 通过 `sh -c` 启动 hook 命令（Windows 环境需自备 `sh`），工作目录设为当前项目目录（因此 `./.sparrow/hooks/...` 相对路径可直接使用）。除了向 stdin 写入**单行 JSON**，还会注入三个环境变量：`SPARROW_SESSION_ID`、`SPARROW_PROJECT_DIR`、`SPARROW_EVENT_TYPE`。stdin JSON 只包含可观察、非敏感字段，**绝不包含 API Key 或任何凭证**。按事件类型只携带相关字段：

```json
{
  "event_type": "PreToolUse",
  "session_id": "0f9d…",
  "project_dir": "/path/to/repo",
  "tool_name": "bash",
  "tool_input": { "command": "rm -rf /" }
}
```

| 字段 | 说明 |
|------|------|
| `event_type` | 事件名（见上表） |
| `session_id` | 会话 id（子 Agent 无会话时省略） |
| `project_dir` | 当前工作目录 |
| `transcript_path` | 各事件的会话 JSONL 路径，首次保存前文件可能尚未创建，无会话时省略 |
| `last_assistant_message` | Stop 和 SubagentStop 的最近助手回复正文，不含思考和工具调用，无正文时省略 |
| `tool_name` / `tool_input` | 工具名与入参（Pre/PostToolUse） |
| `tool_response` | 工具返回（PostToolUse） |
| `prompt` | 用户输入（UserPromptSubmit） |
| `stop_reason` | 结束原因（Stop/SessionEnd） |
| `source` | `startup` 或 `resume`（SessionStart） |
| `trigger` | `manual` 或 `auto`（PreCompact） |
| `message` | 通知内容（Notification） |

PreToolUse 返回的 `additionalContext` 会随对应工具的执行结果一起传回模型。请只启用可信命令，输入与回复可能包含敏感内容。

`stream-json` 的 `turn_end.model` 标记该轮模型，`telemetry.outputTokens` 与运行汇总的 `output_tokens` 统计每次模型响应的输出用量，包括中间工具轮次。

### 输出协议（退出码 + stdout JSON）

hook 通过**退出码**给出决定：

- **`0`**：放行。若 stdout 是合法 JSON，则按下表解析；非 JSON 视为无操作。
- **`2`**：阻断。stderr 作为阻断原因（等价于 stdout 输出 `{"decision":"block"}`）。
- **其它非 0**：执行失败，记录警告并对阻断型 hook **fail-open**（不阻断 Agent）。

退出码 0 时，可选地在 stdout 打印 JSON 精细控制：

| 字段 | 类型 | 作用 |
|------|------|------|
| `decision` | string | `"block"` 阻断；`"approve"` 或空放行 |
| `reason` | string | 阻断原因 / 反馈文本 |
| `additionalContext` | string | 注入给模型的额外上下文（UserPromptSubmit / SessionStart） |
| `continue` | bool | `false` 等价于阻断 |
| `updatedInput` | object | 仅 PreToolUse：改写工具入参后再执行 |

多个 hook 命中同一事件时：任一阻断即阻断（`PreToolUse` 遇到首个阻断会立即短路，后续 hook 不再执行）；`additionalContext` 按顺序累加；`updatedInput` 以最后一个为准。每个 hook 默认 60s 超时（`timeout` 字段可覆盖），stdout/stderr 各上限 1MB，超时按失败处理。`Stop` / `SubagentStop` 连续阻断 5 次后会强制结束运行，避免死循环。

### Matcher 规则

`matcher` 仅对带工具名的事件（Pre/PostToolUse）生效，语义对标 Claude Code：

- 空或 `"*"`：匹配所有工具。
- 精确工具名（如 `bash`）：只匹配该工具。
- `"|"` 分隔列表（如 `bash|write|edit`）：匹配其中任一。
- 其它：作为 **Go 正则**对工具名求值（如 `"Notebook.*"`）。

不带工具名的事件（UserPromptSubmit、Stop、SessionStart 等）忽略 matcher，全部 hook 触发。

### 分层配置

hook 配置可写在 `config.json` 的 `hooks` 字段或 `config.toml` 的 `[hooks]` 表，结构都是 `event → [{matcher, hooks}]`。多层配置**按事件追加合并**（环境变量层目前不包含 hooks 字段），低层先执行：

1. **全局 `config.json`**：`$SPARROW_HOME/config.json`（默认 `~/.sparrow/config.json`），对所有项目生效。
2. **全局 `config.toml`**：`[hooks]` 表（`$SPARROW_HOME/config.toml` 存在时优先，否则 `$XDG_CONFIG_HOME/sparrow/config.toml` 或 `~/.config/sparrow/config.toml`），属于用户自己的全局配置文件，始终生效。
3. **项目 `config.json`**：`./.sparrow/config.json`，**仅当项目被信任时加载**（见下方安全须知）。

会话内可用 `/hooks [事件|文本]` 查看实际生效的 Hook、matcher、类型、超时、命令/prompt 摘要与来源层；参数不区分大小写，匹配事件名、matcher、Hook 类型、命令/prompt 或来源文本。项目层展示同样按当前信任状态计算。

```toml
# config.toml 中的等价写法（可出现在全局 config.toml）
[hooks]
[[hooks.PreToolUse]]
matcher = "bash"
[[hooks.PreToolUse.hooks]]
type = "command"
command = "./.sparrow/hooks/block-rm-rf.sh"
timeout = 10

[[hooks.PostToolUse]]
matcher = "write|edit"
[[hooks.PostToolUse.hooks]]
type = "prompt"
prompt = "检查这次修改是否引入明文密钥；若有只返回 {\"decision\":\"block\",\"reason\":\"...\"}，否则返回 {\"decision\":\"approve\"}。"
timeout = 30
```

```jsonc
// ~/.sparrow/config.json —— 全局：所有会话都注入 git 分支
{
  "hooks": {
    "UserPromptSubmit": [
      { "hooks": [{ "type": "command", "command": "~/.sparrow/hooks/inject-branch.sh" }] }
    ]
  }
}
```

```jsonc
// ./.sparrow/config.json —— 项目级：仅本仓库拦截危险命令、写文件后跑格式化
{
  "hooks": {
    "PreToolUse": [
      { "matcher": "bash", "hooks": [{ "type": "command", "command": "./.sparrow/hooks/block-rm-rf.sh" }] }
    ],
    "PostToolUse": [
      { "matcher": "write|edit", "hooks": [{ "type": "command", "command": "./.sparrow/hooks/gofmt.sh", "timeout": 30 }] }
    ]
  }
}
```

单个 hook 条目字段：`type`（`"command"`、`"prompt"` 或 `"agent"`，可省略默认 `"command"`）、`command`（`command` 类型必填，要执行的 shell 命令）、`prompt`（`prompt`/`agent` 类型必填的评估指令）、`timeout`（秒，默认 60，非正数忽略）。`prompt` 与 `agent` 的最终回复必须是 JSON 决策对象（允许带代码围栏或包裹说明文字，解析器会提取第一个完整 JSON 对象），字段与上方 Hook 输出协议一致（`decision`、`reason`、`additionalContext`、`updatedInput`）。

模型 Hook 使用当前会话实时解析的模型、Provider、端点与凭据；在交互会话里通过 `/model` 切换模型后，下一次 Hook 评估即使用新模型。Hook 模型调用失败、超时或返回内容无法解析为 JSON 决策时，按统一 **fail-open** 策略告警并跳过该 Hook，不会因此阻断主 Agent。模型 Hook 同样会应用到进程内 `task` 子任务（继承 PreToolUse 链与 SubagentStop），以及 `--subagent-rpc` 进程子任务（在子进程内按其模型配置评估）。

### 可运行示例

以下脚本记得 `chmod +x`。

**1. PreToolUse — 拦截 `rm -rf`**（退出码 2 阻断，stderr 作为原因）：

```bash
#!/usr/bin/env bash
# ~/.sparrow/hooks/block-rm-rf.sh
payload=$(cat)
cmd=$(printf '%s' "$payload" | jq -r '.tool_input.command // ""')
if printf '%s' "$cmd" | grep -Eq 'rm[[:space:]]+(-[a-zA-Z]*r[a-zA-Z]*[[:space:]]+)*-?[a-zA-Z]*f'; then
  echo "blocked: 'rm -rf' is not allowed by project policy" >&2
  exit 2
fi
exit 0
```

**2. UserPromptSubmit — 注入当前 git 分支**（退出码 0 + stdout JSON 的 `additionalContext`）：

```bash
#!/usr/bin/env bash
# ~/.sparrow/hooks/inject-branch.sh
branch=$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "no-git")
printf '{"additionalContext": "Current git branch: %s"}\n' "$branch"
exit 0
```

**3. PostToolUse — 写文件后跑格式化**（观察型，读 `tool_input` 里的路径）：

```bash
#!/usr/bin/env bash
# ~/.sparrow/hooks/gofmt.sh
payload=$(cat)
path=$(printf '%s' "$payload" | jq -r '.tool_input.path // .tool_input.file_path // ""')
case "$path" in
  *.go) [ -f "$path" ] && gofmt -w "$path" ;;
esac
exit 0
```

### 安全须知

- **以当前用户身份执行**：hook 就是普通 shell 命令，拥有你本人的全部权限。只配置你信任的命令，谨慎对待第三方脚本。
- **payload 不含凭证**：写入 hook stdin 的 JSON 只有可观察的非敏感字段，**绝不包含 API Key 或任何凭证**。
- **项目级 hook 仅受信任项目启用**：`./.sparrow/config.json` 里的 hook 只有当项目被信任（`--approve` 或信任存储记录）时才加载；不受信任的目录一律忽略项目级 hook，避免克隆仓库即执行任意命令（fail-closed）。全局 `config.toml` 与全局 `config.json` 位于用户自己的配置目录，不在项目目录内，因此不受项目信任门限制。
- **模型 Hook 的额外成本与工具范围**：`prompt`/`agent` Hook 会向当前模型发起额外请求（费用与延迟由所用模型和频率决定）。`agent` Hook 只暴露内置只读检查工具且不允许嵌套 Hook，但仍会把文件内容、事件输入和命令结果发送给模型提供商；敏感仓库请谨慎开启。

---

## 包管理

安装 pi 生态的包（extension / skill / prompt / theme）。`install` 需要 PATH 上有 `npm`。

```bash
# 安装（仅支持 npm: 源，支持 scoped 包与指定版本）
sparrow install npm:pi-mcp-adapter
sparrow install npm:@scope/name@1.2.3

# 列出已安装的包
sparrow list

# 更新指定包到 npm 最新版本（可多个）
sparrow update pi-mcp-adapter

# 卸载
sparrow uninstall pi-mcp-adapter
```

> 注意：不带包名的 `sparrow update`（以及 `sparrow update --check` 等仅带标志的调用）**不再更新全部已装包**，而是自更新 sparrow 二进制本身（见下文「自更新」）。注意自更新目前不解析 `--check` 等标志，`--check` 也会真实下载并替换二进制；更新全部包请逐个执行 `sparrow update <包名>`。

包类型（`extension` / `skill` / `prompt` / `theme`）会分别分发到对应目录，安装记录写入 lockfile。

---

## 自更新

`sparrow` 可以把自身二进制升级到 GitHub Release 上的最新版本。无参数的 `sparrow update`（或仅带标志的调用，如 `sparrow update --check`）会走自更新路径；带包名时才是包更新。

```bash
# 检查并自更新 sparrow 二进制到最新 Release
sparrow update
```

- 与包更新的路由区分完全由参数决定：任一不以 `-` 开头的参数视为包名 → 包更新；否则（无参数或仅标志）→ 自更新。
- 进入交互式 TUI 时，sparrow 会在后台异步检查最新 Release（24h 缓存于 `$SPARROW_HOME/update-check.json`），有新版本时在启动横幅提示 `Run sparrow update to upgrade`；横幅自动检查会跳过 `dev` 构建，但显式执行 `sparrow update` 时 `dev` 构建会直接安装最新 Release。
- 自更新会下载对应平台的最新二进制，校验 SHA256（可用 `GITHUB_TOKEN` 提高 GitHub API 限额），解析符号链接后原地替换真实可执行文件（Windows 上通过 rename-then-replace 绕开运行中 exe 的文件锁，并在下次启动时清理 `.old` 残留）；若目标路径需要更高权限，macOS/Linux 会提示改用 `sudo` 重试，Windows 会提示使用管理员终端或安装到用户可写目录。退出码 0 表示成功或已是最新，1 表示失败。

---

## 发布（Release）

使用 [goreleaser](https://goreleaser.com) 构建跨平台二进制并发布到 GitHub Release。

```bash
# 校验配置
goreleaser check

# 本地试跑（快照，不发布）
goreleaser release --snapshot --clean

# 正式发布：打 tag 并推送，GitHub Actions 自动触发
git tag -a v0.2.0 -m "v0.2.0"
git push origin v0.2.0
```

推送 `v*` tag 会触发 `.github/workflows/release.yml`，由 goreleaser 构建 Linux/macOS/Windows × amd64/arm64 的归档包、生成 checksums 并创建 Release。版本号 / commit / 构建时间通过 `-ldflags` 注入 `main` 包，可用 `sparrow --version` 查看。

---

## 目录与环境变量

数据目录全新从 `~/.sparrow`（可通过环境变量 `SPARROW_HOME` 覆盖）起步，**不兼容**旧的 `~/.pigo` 目录迁移。

| 变量 / 路径 | 用途 |
|-------------|------|
| `SPARROW_HOME` | 覆盖 `~/.sparrow` 基础目录（影响 sessions、plugins、commands、prompts、trust 等） |
| `SPARROW_SKILLS_DIR` | 覆盖技能目录（默认 `~/.agents/skills`） |
| `SPARROW_THINKING_LEVEL` | 默认推理强度（`--thinking-level` 优先级更高，内置默认 `medium`） |
| `SPARROW_MODEL` / `SPARROW_PROVIDER` | 环境变量层的默认模型 / Provider |
| `SPARROW_TOOL_EXECUTION_MODE` | 环境变量层的工具执行模式 |
| `SPARROW_MAX_SUBAGENTS` | `task` / 子任务并发上限（优先于 `[swarm].max_workers`，默认 4） |
| `SPARROW_STREAM_IDLE_TIMEOUT` | 流式响应空闲超时（Go duration，默认 `5m`） |
| `SPARROW_DEBUG` | 开启内置技能 bootstrap 调试日志 |
| `XDG_CONFIG_HOME` | 覆盖配置目录（默认 `~/.config`，配置文件为 `$XDG_CONFIG_HOME/sparrow/config.toml`） |
| `GITHUB_TOKEN` | 可选，提高安装 / 自更新时 GitHub API 速率限制 |
| `NO_COLOR` | 设置即禁用终端颜色输出（遵循 no-color.org，含空值） |
| `~/.sparrow/sessions` | 会话存储（JSONL） |
| `~/.sparrow/plugins` | 外部插件可执行文件 |
| `~/.sparrow/prompts` | 提示词模板（pi 对齐；`sparrow install` 的安装目标） |
| `~/.sparrow/commands` | 用户自定义命令模板（legacy，仍加载） |
| `.sparrow/prompts` | 项目级提示词模板（仅当项目受信任时加载） |
| `~/.sparrow/themes` | 安装的主题包 |
| `~/.sparrow/memory` | 持久化记忆索引（`index.db`） |
| `~/.sparrow/.credentials.yaml` | 命名凭证存储（建议权限 `0600`） |
| `~/.sparrow/trust.json` | 目录信任状态持久化 |
| `~/.sparrow/packages.json` | 包管理 lockfile |
| `~/.sparrow/config.json` / `config.toml` `[hooks]` / `.sparrow/config.json` | 全局 / 项目级 Hooks 配置（项目级仅受信任时加载） |
| `~/.config/sparrow/config.toml` 的 `prompts` | 配置追加的模板来源（settings tier） |
| `--prompt-template <path>` | CLI 追加的模板来源（cli tier，可重复） |
| `<PROVIDER>_API_KEY` | 各 Provider 的 API Key 回退约定（见[模型与 Provider](#模型与-provider)） |

### 内置 Provider 一览（`--provider`）

`--provider <name>` 直接选中某个内置 Provider，使用其默认 base URL、协议与 API Key 环境变量（可用 `--base-url` 或 `<PROVIDER>_BASE_URL` 覆盖，`--api-key` 或对应环境变量提供 Key）。下表与注册表 `internal/provider/registry.go` 保持一致，`sparrow --help` 也会列出同样的清单。

| provider | 环境变量（按优先级） | 默认 base_url | 协议 |
|----------|----------------------|---------------|------|
| `anthropic` | `ANTHROPIC_OAUTH_TOKEN` / `ANTHROPIC_API_KEY` / `CLAUDE_API_KEY` | `https://api.anthropic.com/v1` | anthropic |
| `openai` | `OPENAI_API_KEY` | `https://api.openai.com/v1` | openai |
| `ant-ling` | `ANT_LING_API_KEY` | `https://api.ant-ling.com/v1` | openai |
| `deepseek` | `DEEPSEEK_API_KEY` | `https://api.deepseek.com` | openai/resp_api |
| `nvidia` | `NVIDIA_API_KEY` / `NVIDIA_NIM_API_KEY` | `https://integrate.api.nvidia.com/v1` | openai |
| `google` | `GEMINI_API_KEY` / `GOOGLE_API_KEY` | `https://generativelanguage.googleapis.com/v1beta/openai` | openai |
| `groq` | `GROQ_API_KEY` | `https://api.groq.com/openai/v1` | openai |
| `cerebras` | `CEREBRAS_API_KEY` | `https://api.cerebras.ai/v1` | openai |
| `xai` | `XAI_API_KEY` | `https://api.x.ai/v1` | openai |
| `openrouter` | `OPENROUTER_API_KEY` | `https://openrouter.ai/api/v1` | openai |
| `vercel-ai-gateway` | `AI_GATEWAY_API_KEY` | `https://ai-gateway.vercel.sh/v1` | openai |
| `zai` | `ZAI_API_KEY` | `https://api.z.ai/api/coding/paas/v4` | openai |
| `zai-coding-cn` | `ZAI_CODING_CN_API_KEY` | `https://open.bigmodel.cn/api/coding/paas/v4` | openai |
| `mistral` | `MISTRAL_API_KEY` | `https://api.mistral.ai/v1` | openai |
| `minimax` | `MINIMAX_API_KEY` | `https://api.minimax.io/anthropic/v1` | anthropic |
| `minimax-cn` | `MINIMAX_CN_API_KEY` | `https://api.minimaxi.com/anthropic/v1` | anthropic |
| `moonshotai` | `MOONSHOT_API_KEY` | `https://api.moonshot.ai/v1` | openai |
| `moonshotai-cn` | `MOONSHOT_API_KEY` | `https://api.moonshot.cn/v1` | openai |
| `huggingface` | `HF_TOKEN` | `https://router.huggingface.co/v1` | openai |
| `fireworks` | `FIREWORKS_API_KEY` | `https://api.fireworks.ai/inference/v1` | openai |
| `together` | `TOGETHER_API_KEY` | `https://api.together.ai/v1` | openai |
| `novita` | `NOVITA_API_KEY` | `https://api.novita.ai/openai/v1` | openai |
| `opencode` | `OPENCODE_API_KEY` | `https://opencode.ai/zen/v1` | openai |
| `opencode-go` | `OPENCODE_API_KEY` | `https://opencode.ai/zen/go` | openai |
| `kimi-coding` | `KIMI_API_KEY` | `https://api.kimi.com/coding/v1` | openai |
| `xiaomi` | `XIAOMI_API_KEY` | `https://api.xiaomimimo.com/v1` | openai |
| `xiaomi-token-plan-cn` | `XIAOMI_TOKEN_PLAN_CN_API_KEY` | `https://token-plan-cn.xiaomimimo.com/v1` | openai |
| `xiaomi-token-plan-ams` | `XIAOMI_TOKEN_PLAN_AMS_API_KEY` | `https://token-plan-ams.xiaomimimo.com/v1` | openai |
| `xiaomi-token-plan-sgp` | `XIAOMI_TOKEN_PLAN_SGP_API_KEY` | `https://token-plan-sgp.xiaomimimo.com/v1` | openai |
| `qianfan` | `QIANFAN_API_KEY` | `https://qianfan.baidubce.com/v2` | openai |
| `volcengine` | `ARK_API_KEY` / `VOLCENGINE_API_KEY` | `https://ark.cn-beijing.volces.com/api/v3` | openai |
| `dashscope` | `DASHSCOPE_API_KEY` | `https://dashscope.aliyuncs.com/compatible-mode/v1` | openai |
| `hunyuan` | `HUNYUAN_API_KEY` | `https://api.hunyuan.cloud.tencent.com/v1` | openai |
| `azure-openai-responses` | `AZURE_OPENAI_API_KEY`（+ `AZURE_OPENAI_BASE_URL` / `AZURE_OPENAI_RESOURCE_NAME`；可选 `AZURE_OPENAI_API_VERSION` 默认 `v1`、`AZURE_OPENAI_DEPLOYMENT_NAME_MAP`） | 由环境变量拼接 | openai（Azure） |
| `amazon-bedrock` | `AWS_BEARER_TOKEN_BEDROCK`（`AWS_REGION` 默认 `us-east-1`；检测到 `AWS_PROFILE` / 静态 AK/SK 会报错，SigV4 签名暂未支持） | `https://bedrock-runtime.{AWS_REGION}.amazonaws.com` | anthropic |
| `google-vertex` | `GOOGLE_CLOUD_API_KEY`（或 ADC）+ `GOOGLE_CLOUD_PROJECT` + `GOOGLE_CLOUD_LOCATION` | `https://{location}-aiplatform.googleapis.com/v1beta1/projects/{project}/locations/{location}/endpoints/openapi` | openai |
| `cloudflare-workers-ai` | `CLOUDFLARE_API_KEY` + `CLOUDFLARE_ACCOUNT_ID` | `https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1` | openai |
| `cloudflare-ai-gateway` | `CLOUDFLARE_API_KEY` + `CLOUDFLARE_ACCOUNT_ID` + `CLOUDFLARE_GATEWAY_ID` | `https://gateway.ai.cloudflare.com/v1/{account_id}/{gateway_id}/anthropic` | anthropic |

> base_url 覆盖优先级：`--base-url` > provider 专有 `*_BASE_URL` 环境变量 > 泛化 `<PROVIDER>_BASE_URL`（provider 名大写、`-` 转 `_`）> 注册表默认值。任意 Provider 也支持泛化的 `<PROVIDER>_API_KEY` 约定作为 Key 回退。

> 火山方舟（`volcengine`）部分模型需以「推理接入点 ID（endpoint id）」而非模型名调用，此时用 `-m <endpoint-id>` 指定即可；本仓库预置的 `doubao-seed-2-1-pro-260628` 等走模型名方式。

---

## 安全说明

- sparrow 会向解析出的 Provider 端点发起外部网络请求。
- `bash` / `write` / `edit` 会在本地产生副作用，仅由项目信任机制把关；`--approve` 会跳过逐次确认，请在受信任的目录中使用，权衡便利与安全。
- 处理来自文件、命令输出、网页等外部来源的内容时应视为不可信数据。

---

## 致谢与来源

`sparrow-agent` 基于 [`smallnest/pigo`](https://github.com/smallnest/pigo)（经由 [`flyhigher139/pigo`](https://github.com/flyhigher139/pigo)）演进而来，核心领域模型与功能设计对标 [`earendil-works/pi`](https://github.com/earendil-works/pi)。感谢原作者与社区贡献者的工作。

---

## 许可证

本项目采用 **Apache License 2.0** 协议开源，详见根目录的 [LICENSE](LICENSE)；源自 `pigo` 的代码继续保留原 MIT 版权声明与许可全文，详见 [NOTICE](NOTICE)。
