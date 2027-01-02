# sparrow SDK examples · sparrow SDK 示例

Runnable examples for embedding a **sparrow** coding agent in your own Go program
via the public [`github.com/sparrow-agent/sparrow-agent/agent`](../../agent) package.

本目录是将 **sparrow** 编码智能体嵌入到你自己的 Go 程序中的可运行示例，使用公共
[`github.com/sparrow-agent/sparrow-agent/agent`](../../agent) 包。

---

## Why a dedicated SDK package · 为什么单独提供 SDK 包

All of sparrow's implementation lives under `internal/`, which Go forbids other
modules from importing. The `agent` package is the supported, importable surface:
every exported type is a Go primitive (`string`, `[]string`, `bool`, `func`), so
your code never depends on a sparrow internal type and sparrow can evolve its internals
without breaking you.

sparrow 的实现代码全部位于 `internal/` 下，Go 禁止其他模块导入。`agent` 包是官方支持、
可被外部导入的接口层：所有导出类型都是 Go 基本类型（`string`、`[]string`、`bool`、
`func`），因此你的代码不会依赖 sparrow 的任何内部类型，sparrow 也可以在不破坏你的前提下
演进其内部实现。

## Install · 安装

```go
import "github.com/sparrow-agent/sparrow-agent/agent"
```

## Run · 运行

Set the API key for your provider, then run any example. 先为你的服务商设置 API
Key，再运行任意示例：

```sh
export ANTHROPIC_API_KEY=sk-...
go run ./examples/sdk/01-minimal
```

## Examples · 示例列表

| # | Directory · 目录 | Shows · 演示内容 |
|---|---|---|
| 01 | [`01-minimal`](01-minimal) | Smallest program: one prompt, one reply. · 最小程序：一次提问、一次回答。 |
| 02 | [`02-streaming`](02-streaming) | Stream the reply token-by-token with a callback. · 通过回调逐块流式输出回复。 |
| 03 | [`03-model-thinking`](03-model-thinking) | Choose a model and set the reasoning-effort level. · 选择模型并设置推理强度（thinking）等级。 |
| 04 | [`04-system-prompt`](04-system-prompt) | Customize behavior with a system prompt. · 用系统提示词定制智能体行为。 |
| 05 | [`05-tools`](05-tools) | Allowlist / denylist tools; inspect the set. · 工具白名单/黑名单，并查看生效的工具集。 |
| 06 | [`06-conversation`](06-conversation) | Multi-turn memory in one session; `Reset`. · 单会话内的多轮记忆；以及 `Reset`。 |
| 07 | [`07-provider`](07-provider) | Target a custom / named provider endpoint. · 指向自定义或具名的服务商端点。 |
| 08 | [`08-session-persistence`](08-session-persistence) | Persist sessions with `session.FileStore`, `Resume`, and `SwitchLeaf`. · 使用 `session.FileStore` 持久化会话、`Resume` 恢复与 `SwitchLeaf` 分支切换。 |
| 09 | [`09-approval-and-hooks`](09-approval-and-hooks) | Directory trust (`trust.Manager`), interactive `ApprovalHandler`, and in-process Go `Hooks`. · 目录信任（`trust.Manager`）、交互式 `ApprovalHandler` 审批与进程内 Go `Hooks`。 |
| 10 | [`10-interactive-runtime`](10-interactive-runtime) | `Subscribe` v2 events, `StreamContent`, concurrent `FollowUp`/`WaitForIdle`, and dynamic `SetTools`/`SetThinkingLevel`. · `Subscribe` v2 事件订阅、`StreamContent`、并发 `FollowUp`/`WaitForIdle` 与运行时热切换 `SetTools`/`SetThinkingLevel`。 |
| 11 | [`11-config-and-model-catalog`](11-config-and-model-catalog) | Public `config` package (`Store`, `Catalog`, `CredentialManager`) with `agent.WithConfig` and `agent.WithModelConfig`. · 公开 `config` 包（`Store`、`Catalog`、`CredentialManager`）结合 `agent.WithConfig` 与 `agent.WithModelConfig`。 |
| 12 | [`12-schedule-runner`](12-schedule-runner) | Pure-stdlib `schedule` SDK (`FileStore`, 5-field `ParseCron`, `Runner` with `RunRecord` history). · 纯标准库 `schedule` SDK（`FileStore`、5 段 `ParseCron`、`Runner` 与 `RunRecord` 历史）。 |
| 13 | [`13-plan-mode`](13-plan-mode) | Plan mode (`WithPlan`, `RequestPlan`, `ApprovePlan` with `ApprovalFreshSession`) and `PlanHandoff.Run`. · Plan 模式（`WithPlan`、`RequestPlan`、`ApprovePlan` + `ApprovalFreshSession`）与 `PlanHandoff.Run`。 |

## Minimal usage · 最小用法

```go
sess, err := agent.New(
    agent.WithModel("claude-opus-4-8"),
    agent.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
)
if err != nil {
    log.Fatal(err)
}
defer sess.Close()

reply, err := sess.Prompt(context.Background(), "Say hello in one word.")
fmt.Println(reply)
```

## ⚠️ Tools run automatically · 工具会自动执行

By default a session has sparrow's full built-in tool set and executes tool calls
**without any confirmation prompt** (equivalent to the CLI's `--approve`). The
agent can read, modify, and delete files under its working directory and run
shell commands. Only send prompts you trust, and run where you are willing to let
the agent make changes. Constrain it with `WithTools` (allowlist),
`WithDisallowedTools` (denylist — always wins), or `WithoutTools` (no tools).

默认情况下，会话拥有 sparrow 的全部内置工具，并且**不经任何确认**就执行工具调用
（等价于 CLI 的 `--approve`）。智能体可以读取、修改、删除其工作目录下的文件，
并执行 shell 命令。请只发送你信任的提示词，并在你允许智能体做出改动的目录下运行。
可用 `WithTools`（白名单）、`WithDisallowedTools`（黑名单，始终优先生效）或
`WithoutTools`（不启用任何工具）来加以约束。

## Defaults · 默认值

| Aspect · 方面 | Default · 默认 | Override · 覆盖方式 |
|---|---|---|
| Tools · 工具 | on, auto-executed · 开启并自动执行 | `WithTools` / `WithDisallowedTools` / `WithoutTools` |
| Skills · 技能 | off · 关闭 | `WithSkills` |
| Memory · 记忆 | off · 关闭 | `WithMemory` |
| Thinking · 推理强度 | `medium` | `WithThinkingLevel` |

Skills and memory are off by default so an embedded session is hermetic — it does
not read or write the machine's shared sparrow state unless you opt in.

技能与记忆默认关闭，从而让嵌入式会话保持“隔离”——除非你显式开启，否则不会读写本机
共享的 sparrow 状态。

## API reference · API 参考

Full docs: `go doc github.com/sparrow-agent/sparrow-agent/agent`. 完整文档见
`go doc github.com/sparrow-agent/sparrow-agent/agent`。

- `New(opts ...Option) (*Session, error)` / `Resume(ctx, store, id, opts...) (*Session, error)` — build or resume a session; validates provider, tools, and thinking level up front. Supports `WithConfig(cfg, catalog)` and `WithModelConfig(entry)` for Stage 3 per-model sampling, compaction, and image limits. · 构建或恢复会话；预先校验服务商、工具与推理等级。支持 `WithConfig(cfg, catalog)` 与 `WithModelConfig(entry)` 注入模型级采样、压缩与图片上限。
- `github.com/sparrow-agent/sparrow-agent/config` — `Store` (`NewStore` / `NewMemoryStore`), `Catalog` (`NewCatalog`, `List`, `Lookup`, `Default`, `MergeDiscovered`), `DiscoverModels`, `CredentialManager`, `ScaleImage`, and lazy Skills/Templates/Plugins management APIs. · 公开配置、模型目录、在线发现、脱敏凭证管理、纯 Go 图片缩放及 Skills/Templates/Plugins 管理 API。
- `github.com/sparrow-agent/sparrow-agent/schedule` — `MemoryStore` / `FileStore`, `ParseCron` (5-field cron + IANA timezone), and `Runner` (`NewRunner`, `Run`, `OverlapSkip`, `MisfireSkip` / `MisfireCatchUpOnce`). · 纯标准库定时任务存储、5 段 Cron 解析与调度运行器。
- `(*Session) Prompt(ctx, prompt)` / `Stream(ctx, prompt, onText)` / `StreamEvents(ctx, prompt, onEvent)` / `StreamContent(ctx, parts, onEvent)` — run a turn with text or multimodal `[]ContentPart` input. · 执行单轮对话，支持纯文本或 `[]ContentPart` 多模态输入与结构化事件流。
- `(*Session) Subscribe(fn) (unsubscribe func())` — register concurrent-safe, panic-isolated v2 event listeners across runs. · 注册跨轮次的并发安全、panic 隔离 v2 事件监听器。
- `(*Session) IsRunning()` / `Abort()` / `WaitForIdle(ctx)` / `Steer(ctx, text)` / `FollowUp(ctx, text)` — concurrency-safe runtime control while a turn is running. · 运行中的并发安全控制与消息队列注入。
- `(*Session) SetModel(model, opts...)` / `SetThinkingLevel(level)` / `SetTools(rules...)` / `Compact(ctx, opts...)` / `SwitchLeaf(ctx, entryID, opts...)` — dynamic runtime controls and tree navigation between runs. · 空闲时的模型/推理强度/工具集热切换、手动压缩与树状分支切换。
- `(*Session) Reset()` / `Close()` — clear history or gracefully abort, wait for settle, and release resources. · 清空历史，或优雅中断、等待收尾并释放资源。
- `(*Session) ID()` / `LeafID()` / `ToolNames()` / `Model()` / `Provider()` / `ThinkingLevel()` / `WorkingDir()` — introspection. · 内省查询。

A `Session` keeps conversation state across calls. Control operations
(`IsRunning`, `Abort`, `WaitForIdle`, `Steer`, `FollowUp`, `Subscribe`,
`AppendUsage`, `Close`) are safe to call concurrently from other goroutines;
concurrent prompt runs on the same `Session` fail fast with `ErrSessionBusy`.

`Session` 会跨调用保留对话状态。控制类操作（`IsRunning`、`Abort`、`WaitForIdle`、
`Steer`、`FollowUp`、`Subscribe`、`AppendUsage`、`Close`）可安全地从其他 goroutine
并发调用；对同一 `Session` 并发发起运行会立即返回 `ErrSessionBusy`。
