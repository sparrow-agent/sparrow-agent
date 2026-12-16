# Changelog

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
