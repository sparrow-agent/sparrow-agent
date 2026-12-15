# Changelog

## v0.1.0 - 2026-12-15

- Stage 0: 基于 flyhigher139/pigo@8b5bfea（源自 smallnest/pigo）迁移为 sparrow-agent。
  模块路径 `github.com/sparrow-agent/sparrow-agent`，数据目录 `~/.sparrow`（`SPARROW_HOME`），
  CLI 命令 `sparrow` / `spw`。不兼容旧的 `~/.pigo`。
- 工程基线：CI 与 AI Code Review workflow、GoReleaser 跨平台发布（Linux/macOS/Windows × amd64/arm64）、
  `install.sh` / `install.ps1` 安装脚本与 Windows 自更新支持。
