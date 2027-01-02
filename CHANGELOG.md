# Changelog

## Unreleased

- **Plan 模式对齐 Codex 并下沉至 SDK / 共享引擎（#290–#296）**：
  - 将 Plan/Goal 状态机、`sparrow.plan_state` 分支持久化、`submit_plan` 结构化草案、`ApprovePlan`（`KeepContext` / `FreshSession` / `Goal`）与双阶段 `[plan]` 模型配置自动切换下沉至 `internal/plan` 与 `agent.Session`（纯内存切换、不写回 `config.toml`、逐维度保留手动覆盖）。
  - 新增受控只读内置工具 `git_inspect`（`status` / `diff` / `log` / `show` / `branches`，无 shell、禁 hooks/ext-diff/textconv/fsmonitor/filter/gpg、plumbing diff 不改写 `.git/index`）并纳入 Plan 模式白名单。
  - 新增通用交互式澄清工具 `ask_user`（对标 Codex `request_user_input`，串行执行、严格 schema、按具体 `*agenttool.AskUserTool` 类型在 Plan 白名单放行、不向子 Agent/swarm worker 下放、可通过 `--disallowed-tools ask_user` 移除）；SDK 新增 `WithUserInputHandler`、`WithUserInputTimeout`、`UserInputRequestEvent` / `UserInputResolvedEvent` 及 `RespondUserInput` / `CancelUserInput`（无人值守快速返回 `unavailable`）；TUI 弹窗支持多题顺序作答、`allow_other` 自由输入、数字键/鼠标点击与 `Esc`/Ctrl+C 取消并恢复焦点；REPL 复用 `pauseFn`/`cancelreader`/`askRemote` 同步机制支持多题、校验重问与远端路由。
  - `internal/cli/goal` 迁移至共享 `internal/plan` 引擎；TUI 新增 4 选项批准菜单与状态栏实时同步；REPL 与 TUI 支持 `/plan proceed fresh`（`/plan fresh`）、`[plan]` 自动切换及分支持久化恢复，保留远程 `/plan`/`/goal` fail-closed 与 Plan 期禁用操作。

## v0.5.2 - 2027-01-02

- **评审独立验收引擎与 pigo v0.5.45–v0.5.47 验收能力移植（#283、#284、#285、#306、#308、#309）**：移植独立验收引擎与行为契约对比；新增整数示例检查、失败基线竞态证据与交互式验收命令；识别 pigo v0.5.47 中文验收指令（补丁精简、历史回放、检查点保存/恢复）并提示未移植命令及替代方案。
- **SDK 会话内提醒原语（#305、#307）**：为公开 `agent.Session` 暴露会话内提醒空闲唤醒原语与控制边界。

## v0.5.1 - 2027-01-01

- **插件 `ui/ask` 交互问答（#282、#301）**：移植 pigo v0.5.44 插件 `ui/ask` 反向交互问答能力，补齐 REPL 写入串行化、可取消读取本地中断、折行显示以及仅在远程回合期间向浏览器路由问答。
- **会话定时提醒空闲自动唤醒与安全加固（#300、#302、#303、#304）**：TUI 与 REPL 在交互式会话空闲时自动按最近到期时间唤醒投递 `schedule_create` 提醒；提醒按纯文本用户消息投递（跳过 `/`、`!` 命令解析及 `@path`/`@image:` 展开与 `AllowReadRoots` 扩容）；TUI 待投递提醒与用户输入队列隔离并在存在草稿、补全菜单、modal 或排队输入时延后重试；REPL 补齐无提醒短路、非可取消流降级与取消读取时的终端草稿清理。
- **Provider 与工具调用增强（#273、#279、#297、#298）**：显式请求并行工具调用并在系统提示词中引导批量调用；所有模型请求统一携带 `sparrow/<version>` User-Agent；跳过无正文无工具调用的空 assistant 消息避免上游 400。
- **TUI 与交互体验优化（#274、#275、#278、#280、#281、#289、#299）**：支持静置自动生成 `recap` 与可配延迟并复用 digest；优化工具卡片渲染，同批工具按源序合并展示并统一 diff/OneLine 处理；`/config` 支持选择 `tool_profile` 并在 inline 模式挂起启动横幅避免重绘闪跳；启动横幅支持按字形独立着色并适配深浅主题；对齐 pigo v0.5.42 本地 shell 逃逸语义（`!` 注入上下文、`!!` 纯本地执行）。
- **CI 与发版门禁（#267）**：优化日常 CI、新增每日 Windows 回归快照并补齐发版前 Ubuntu + Windows 全量验证门禁。

## v0.5.0 - 2026-12-29

- **多 Agent 编排与子 Agent 增强（#222、#230、#233、#238）**：新增多模型 `swarm` worker 编排、共享留言板 `swarm_board` 与 TUI 全屏看板；`task` 子 Agent 支持多模型/连接覆盖与会话隔离状态快照（`sparrow subagents`）；子 Agent 与 swarm worker 继承实时网关/显式路由与采样参数、补收后台结果并拦截只读启动。
- **隔离工作区、Go 语义工具与交付验证门（#224、#227、#229、#234、#236、#244、#245、#247）**：新增基于不可变基线的 git worktree 候选隔离、可恢复日志与显式补丁应用（含权限保留、冲突恢复与忽略文件提示）；按需启用 Go 语义工具与经 A3 校验的 `semantic_edit`（支持接口动态分派与按声明区分同名方法/局部引用）；新增受信目录自动交付验证门（Go build/test 版本绑定证据）。
- **工具策略预设、Responses 原生 `web_search` 与 `bash-only` 全链路支持（#166、#249、#251、#252、#258、#263、#265）**：新增 `--tool-profile` / `tool_profile`（`full`/`coding`/`minimal`/`bash-only`）预设、精简提示词与 Schema 并移除 `todo` 工具；缺少 `bash_output`/`kill_bash` 时隐藏并拒绝 `bash` 后台执行；为 `rewind`（git shadow-index，含 `core.autocrlf`/clean-filter 快照链连续性校验）、`swarm`、`memory`、`review`、`plan`、`compaction` 与 diff 完整支持 `bash-only`；新增 OpenAI Responses 原生 `web_search`（默认按 OpenAI / Azure 端点能力门控并跳过 `deepseek` 与未验证自定义网关）、`grep` 优先使用 `ripgrep` 预筛已授权文件以及单行 `<available_skills>` 索引压缩。
- **TUI 交互与原生滚动模式（#173、#174、#175、#211、#212、#214、#254、#256、#261、#263）**：新增可选主屏原生滚动 `inline_scroll` 模式（含超高活动组已结束前缀自动溢出到滚动回溯、活动组关闭时输出准确最终摘要）；工具输出改为默认折叠且活动组始终保持展开合并，`Ctrl+O` 限定当前轮次且支持粘性偏好、新增 `Alt+O` / `Ctrl+Shift+O` 展开全部历史轮次；新增主题切换、可搜索 `/config` 面板、会话 `recap`、`/btw` 侧线面板、OSC 7501 终端状态与外部 `status_line` 状态栏、可选下一轮输入预测与历史风格参考。
- **计划、目标、记忆整理与会话管理（#164、#165、#167、#169、#170、#206、#216、#217）**：双端支持只读 `/plan`、显式执行与有界 `/goal` 复核；支持工具轮次边界接收本地/远程 `/steer` 引导；接通 TUI `/dream` 记忆整理、召回统计与实时模型/CLI 覆盖继承；支持会话命名、按项目恢复、指定 ID 与独立派生，增强部分回滚与外部编辑保护。
- **Hooks、配置诊断与稳定性修复（#168、#172、#215、#219、#220、#235）**：支持分层 TOML Hook 配置、模型评估 Hook 与 `/hooks` 查询（观察型模型 Hook 响应运行取消）；支持命名连接、输出参数与离线配置诊断；修复配置写回、Anthropic `input_tokens` 换算、状态栏会话切换与发布监听边界等问题。

## v0.4.1 - 2026-12-26

本次更新修复了恢复、派生和重置会话时工具权限可能变化的问题，写入中断后仍可读取此前保存完整的会话记录。模型流式响应长时间停滞时会超时退出，输出截断后的重试次数也有了上限。我们还加强了网络请求和安装包解压时的安全检查，修复了远程审批、终端输入和 Windows 安装路径相关的问题。

## v0.4.0 - 2026-12-24

- **公开 `config/` SDK、模型目录、发现与凭据管理（Stage 3A，#85）**：新增纯标准库友好的公开 `config/` 包，暴露配置读写存储、模型目录（catalog）、Provider/模型自动发现、凭据解析与图片缩放等能力；CLI 内部配置与内存实现复用公开 `config` 包。
- **每模型运行时参数：`thinking_level`、采样参数、压缩与图片限制（#80、#83、#84、#86、#96、#97）**：支持在 `config.toml` 的 `[[models]]` 中按模型配置 `thinking_level`、采样参数、压缩参数与图片尺寸/大小限制；在 `provider`、`runtime`、`agent` 与 CLI（含 `headless`、`btw`、`goal`、`github-review` webhook）及 `task` 子 Agent 中统一接通并保持切换模型时 `/think` 基线与端点路由一致性；将 `/think` 的旧别名 `/effect` 重命名为 `/effort`（#81、#82）。
- **懒加载 Skills、模板、插件管理与公开 `schedule/` SDK（Stage 3B，#88、#89、#90）**：`config` / `runtime` / `plugin` 新增懒加载 Skills、Templates 与 Plugins 管理 API；新增纯标准库 `schedule/` SDK 并将定时任务工具委派至统一实现，补齐评审跟进修复。
- **子 Agent 增强与会话模型别名保真（#91–#94）**：锚定子 Agent `WorkingDir` 并聚合真实 `Usage` 消耗，中断时正确传播 ctx cancel 并在交互式 `/think` 时同步更新子 Agent 思考等级；跨 `Resume`、`SwitchLeaf` 与 `Import` 保留原始 `ModelAlias`（显式覆盖 provider/protocol 时自动清除别名）。
- **文档与示例（#96）**：更新 `README.md`、`config.toml.example` 与 `examples/sdk/README.md`，新增 `11-config-and-model-catalog` 与 `12-schedule-runner` 两个可运行 SDK 示例。

## v0.3.1 - 2026-12-22

- **交互命令补齐：`/clear`、`/new`、`/resume`、`/rename` 与 TUI 命令对齐（#55、#75）**：TUI 与 REPL 双端新增 `/clear`（及别名 `/new`）重置会话并自动持久化旧会话、重绑 Hook 与重置遥测/文件回滚快照/定时提醒/一次性 reminder；新增 `/resume [id|n|query|--all]`（TUI 提供支持目录/全局作用域切换、实时过滤与 UTF-8 退格的交互式会话选择器，REPL 支持按实际展示列表编号及 ID/前缀/`last`/关键字恢复并回放历史）；新增 `/rename <title>`（落盘成功后更新内存，并在 `/session` 中展示标题）；补齐 TUI 中 `/compact`（异步压缩）、`/copy`、`/export` 拦截，并在 `/help` 与补全菜单注册 `/clear`、`/new`、`/resume`、`/rename`、`/memory`、`/rebuild`。
- **`@` 引用支持绝对路径、`~/` 家目录与跨组件传递（#54、#73、#74）**：TUI `@` 补全支持绝对路径与 `~/` 目录按需非递归列举和缓存（支持符号链接目录、macOS `/tmp` 等）；`BuildUserContentWithRefs` 扩展 `~` 并在提交 Hook 通过后向只读工具（`Read`/`Grep`/`Find`/`Ls`）动态授予读取根目录（排除根目录 `/` 与 `C:\`，不放开写/改工具）；`/btw` 同步接入 `@` 文件引用，子 Agent 继承父会话的动态读取根目录。
- **Prompt Cache 友好化与热路径性能优化（#56、#58、#60、#63）**：优化 LLM 请求结构以提升 Prompt Cache 命中率；优化 `runtime`、`provider`、`tui` 热路径内存分配并批量处理 TUI 流式渲染更新。
- **安全、并发、流式与工具可靠性修复（#57、#59、#61、#62、#64–#72）**：加固核心安全、并发、流式与工具可靠性；跳过裸有序列表标记的 Markdown 渲染避免解析异常；修复 `provider` 流式错误事件先于 `TryEmit` 回退发送（#65）；集中修复 PR #60–#65 评审跟进问题（#66–#71）；统一 `resolveWithin` 返回 POSIX 规范化路径（#72）。

## v0.3.0 - 2026-12-19

- **运行时状态机、`Steer`/`FollowUp` 排队与中断修复（Spec 2A，#48）**：`agent.Session` 新增并发安全控制操作（`IsRunning`、`Abort`、`WaitForIdle`、`Steer`、`SteerContent`、`FollowUp`、`FollowUpContent`、`Close` 等待收尾）与哨兵错误（`ErrSessionBusy`、`ErrSessionIdle`、`ErrSessionClosed`）；在 `Abort` 与 `Resume` 路径统一修复未闭合 `tool_use` 防止续聊协议 400 错误，并对齐 `leafID` / `entryID` 映射。
- **公开目录信任包、Go Hooks 与工具权限审批（Spec 2B，#49）**：新增纯标准库 `trust/` 包（原子持久化兼容 `~/.sparrow/trust.json`、`NewMemoryManager`、`List`）；新增 6 个进程内 Go 生命周期 Hooks（`BeforeAgentStart`、`OnContext`、`OnToolCall`、`OnToolResult`、`BeforeCompact`、`OnProjectTrust`）与 `Extension` 注册器；支持 `WithTrustManager` + `WithApprovalHandler` + `WithApprovalTools`（`Once`/`Session`/`Directory` 三档作用域，严格按 `Session` 隔离并响应 `ctx.Done()`，自动透传至 `task` 子 Agent）。
- **Events v2、`Subscribe`、动态控制与多模态（Spec 2C，#50、#51）**：升级 `agent` 事件体系（补充 `TurnID`/`MessageID` 与缓存/上下文 `Usage` 指标，新增 `AgentStart/End/Settled`、`QueueUpdate`、`ApprovalRequired/Resolved`、`CompactionStart/End`、`SubagentUpdate`、`Error`）；新增并发安全、panic 隔离的 `Session.Subscribe`；新增 `SetModel`（含 Clean Model Switching 跨模型自动清洗不兼容 thinking 块且磁盘无损）、`SetThinkingLevel`、`SetTools`（`*`/`name`/`+name`/`-name` 增量语法并持久化至 Schema v4）、`StreamContent` 多模态入口、`Compact` 手动压缩与 `AppendUsage` 独立记账。
- **SDK 文档、示例与 CLI 修复（#52）**：更新 `agent/doc.go`、`README.md` 与 `examples/sdk/README.md`，新增 `08-session-persistence`、`09-approval-and-hooks`、`10-interactive-runtime` 三个可运行示例；修复 `sparrow update -h` / `--help` 直接触发自更新而不打印帮助的问题。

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
