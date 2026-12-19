# Changelog

## v0.2.0 - 2026-12-19

- **公开树状会话 SDK（`session/`）**：新增纯标准库 Schema v4 树状 `.jsonl` 会话存储 `session.FileStore` / `session.MemStore`，兼容读取 v1/v2/v3，支持 8 类 Entry（`message`、`model_change`、`thinking_level_change`、`compaction`、`branch_summary`、`usage`、`context_edit`、`custom`）、按 `Cwd` 分组与 `mtime` 缓存、Fork、树内分支解析及 Markdown / JSON / HTML 脱敏导出（#38、#45）。
- **`agent.Session` 持久化与 CLI 双向互通**：新增 `WithSessionStore` / `WithSessionID` / `agent.Resume` / `SwitchLeaf`（含分支摘要钩子）/ `MissingCwdPolicy` / `OnCompacted`，与 CLI（TUI / Headless / REPL / Goal / `session export`）会话存储 100% 双向互通（#39）。
- **TUI & REPL `@` 文件选择与 `!`/`!!` Shell 执行**：TUI 新增 `@` 异步文件/目录模糊补全弹窗（优先 `git ls-files`、遵守 `.gitignore`、支持多行/CJK 游标就地替换与目录 `Tab` 下钻）及 `!`（输出注入上下文）/ `!!`（仅本地执行）流式输出卡片与琥珀色 Shell 模式指示；`--no-tui` REPL 同步支持 `!`/`!!` 与 `@path` 轻量引用提示（图片自动挂载为 `ImageContent`）（#16、#47）。
- **并发安全、稳定性与性能优化**：消除自动 ID 碰撞与 REPL Compaction 数据竞争，修复分支追加后的缓存失效、根配置重置与 CLI 活跃配置对齐，优化 `FileStore` 锁粒度与 `Cwd` 缓存并补齐 8 类 Entry 导出与格式校验（#43、#44、#45）。
- **CLI 与发布体验**：顶层 `--help` 补充子命令清单（#37），修复 GoReleaser v2 `--release-notes` 通道避免 Release 正文为空。

## v0.1.2 - 2026-12-17

- **模型清单与 `/model` 选择器**：支持 `config.toml` `[[models]]` 声明常用模型清单与条目级凭据/端点覆盖；TUI 无参 `/model` 打开方向键选择器，支持 `Ctrl+S` 设为启动默认并安全写回 `config.toml`（兼容多行值与引号键）、状态栏常驻操作提示，REPL `/model` 清单同步标记默认模型（#12、#27、#28、#35）。
- **凭据与端点可观测性**：`/models` 与 `/status` 展示解析后的真实 base URL、协议与凭据来源/就绪状态（#13）。
- **可配置上下文窗口与自动压缩**：新增 `--context-window` CLI 参数与顶层/`[[models]]` `context_window` 配置（支持整数及 `K`/`M` 后缀），补全内置模型预设窗口并接通 `[compaction].max_context`；运行时 `/model` 切换同步更新 `task` 子 Agent，SDK 新增 `agent.WithContextWindow`（#24、#34）。
- **TUI 选区复制与运行中输入排队**：支持鼠标拖选松手自动复制（原生剪贴板 + OSC 52 双通道，状态栏提示 `Copied`，修复 Windows UTF-8 剪贴板）及 `Cmd+C` / `Ctrl+Shift+C`；支持运行中继续编辑与 `Enter` 排队（`↳ Queued` 预览）、`Tab` / `Ctrl+Enter` 中断并立即切换新输入、`↑` 召回排队项、`Esc` 中断并恢复队列，并修复 `/model` 选择器与队列/快捷键的交互边界（#26、#33）。
- **TUI 退出保护与启动体验**：`Esc` 不再退出程序，`Ctrl+C` 改为 2 秒内双按确认退出（#14）；退出已持久化会话后打印 `sparrow --resume <id>` 续跑提示；启动期非致命配置/命令与技能告警统一在 TUI 横幅下方以 `[Startup warnings]` / `[Skill warnings]` 区块展示并消除重复初始化（#25、#35）。
- **Provider 修复**：更新 `kimi-coding` 默认 base URL 至 `https://api.kimi.com/coding/v1` 并补充 `k3.1-pro` 预设（#17）；确保 Anthropic 协议 `tool_use.input` 始终编码为 JSON 对象（#15）。
- **工程与文档**：Release Note 改为自动从 `CHANGELOG.md` 提取（#8），优化 `Makefile` 检查与构建目标（#19），同步更新 `README.md` 文档（#18、#36）。

## v0.1.1 - 2026-12-16

- TUI 启动横幅将盲文 `π` 替换为 sparrow 麻雀 ASCII logo（#6）。
- 更新 `/models` 预设 Provider 与模型目录至 2026-12 最新版本（新增 `minimax-cn`、`moonshotai-cn`、`zai-coding-cn`、`kimi-coding`、`huggingface` 及 MiniMax `DeepSeek-Flash` 等）（#7）。
- 修复 `minimax` / `minimax-cn` 默认 Anthropic 端点缺少 `/v1` 导致的 404，以及 `/models fetch` 在已含 `/v1` 的 base URL 上重复拼接路径的问题（#7）。
- 对齐 `pi` 的模型/Provider 解析与 Skill 加载行为：支持 `<provider>/<model>` 前缀、按已配置凭证消歧同名预设、保留裸国内区 Provider 身份并统一归一 CLI/SDK/子 Agent 的 wire 模型 ID；Skill 校验仅在缺失/空 `description` 时跳过，非法 `name` 或超长 `description` 改为仅告警仍完整加载（#7）。
- 新增 [docs/faq.md](docs/faq.md) 记录国内/国际区区分、`*_BASE_URL` 规则与 `install.sh` GitHub API 403 排查，并修复 `README.md` 安装命令环境变量示例（#7）。

## v0.1.0 - 2026-12-15

- Stage 0: 基于 flyhigher139/pigo@8b5bfea（源自 smallnest/pigo）迁移为 sparrow-agent。
  模块路径 `github.com/sparrow-agent/sparrow-agent`，数据目录 `~/.sparrow`（`SPARROW_HOME`），
  CLI 命令 `sparrow` / `spw`。不兼容旧的 `~/.pigo`。
- 工程基线：CI 与 AI Code Review workflow、GoReleaser 跨平台发布（Linux/macOS/Windows × amd64/arm64）、
  `install.sh` / `install.ps1` 安装脚本与 Windows 自更新支持。
