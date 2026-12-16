# 常见问题（FAQ）

本文记录使用 `sparrow`（`spw`）过程中常见配置与排查问题。

---

## 1. 国内区与国际区 Provider / Key 如何区分？

部分模型厂商同时提供国内版与国际版 API，两套体系的账号、计费与鉴权完全隔离，不能混用。`sparrow` 沿用 `pi` 的命名约定将它们拆分为独立 Provider：

| 厂商 | 国际区 Provider / 环境变量 | 国内区 Provider / 环境变量 |
| --- | --- | --- |
| MiniMax | `minimax` (`MINIMAX_API_KEY`)<br>默认端点：`https://api.minimax.io/anthropic/v1` | `minimax-cn` (`MINIMAX_CN_API_KEY`)<br>默认端点：`https://api.minimaxi.com/anthropic/v1` |
| Z.AI / 智谱 | `zai` (`ZAI_API_KEY`)<br>默认端点：`https://api.z.ai/api/coding/paas/v4` | `zai-coding-cn` (`ZAI_CODING_CN_API_KEY`)<br>默认端点：`https://open.bigmodel.cn/api/coding/paas/v4` |
| Moonshot / Kimi | `moonshotai` (`MOONSHOT_API_KEY`)<br>默认端点：`https://api.moonshot.ai/v1` | `moonshotai-cn` (`MOONSHOT_API_KEY`)<br>默认端点：`https://api.moonshot.cn/v1` |

### 常见报错与解决方式

1. **为什么 `/model MiniMax-M3.1-Flash` 报错 `401 invalid api key` 或 `404`？**
   - 当环境变量中**仅配置了** `MINIMAX_CN_API_KEY`（未配置 `MINIMAX_API_KEY`）时，`/model MiniMax-M3.1-Flash` 会自动消歧并路由到 `minimax-cn`。
   - 如果你因为其他工具而**同时保留了 `MINIMAX_API_KEY`**，不写前缀直接执行 `/model MiniMax-M3.1-Flash` 会优先命中排在前面的国际区 `minimax`。此时请显式带上 provider 前缀：
     ```text
     /model minimax-cn/MiniMax-M3.1-Flash
     ```
     或启动时显式指定：
     ```sh
     sparrow --provider minimax-cn -m MiniMax-M3.1-Flash
     ```
   - `zai-coding-cn/glm-5.4` 同理。
   - **Moonshot / Kimi 注意**：由于 `moonshotai` 与 `moonshotai-cn` 共用同一个环境变量 `MOONSHOT_API_KEY`，无法通过 Key 环境变量名自动区分国内/国际区；若使用国内区 Key，**必须**显式指定前缀 `/model moonshotai-cn/kimi-k3.1-pro`（或 `--provider moonshotai-cn`），否则裸写 `kimi-k3.1-pro` 会默认路由到国际区 `moonshotai`。

2. **不确定手头的 MiniMax Key 属于国内区还是国际区怎么办？**
   - 从 `platform.minimaxi.com` 创建的是国内区 Key；从 `platform.minimax.io` 创建的是国际区 Key。
   - 也可以用 `curl` 直接验证（返回 `200` 而非 `401 invalid api key` 的即为对应区）：
     ```sh
     # 测国际区
     curl -sS -o /dev/null -w "intl=%{http_code}\n" https://api.minimax.io/anthropic/v1/messages \
       -H "x-api-key: $KEY" -H "anthropic-version: 2023-06-01" \
       -H "Content-Type: application/json" \
       -d '{"model":"MiniMax-M3.1-Flash","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}'

     # 测中国区
     curl -sS -o /dev/null -w "cn=%{http_code}\n" https://api.minimaxi.com/anthropic/v1/messages \
       -H "x-api-key: $KEY" -H "anthropic-version: 2023-06-01" \
       -H "Content-Type: application/json" \
       -d '{"model":"MiniMax-M3.1-Flash","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}'
     ```

---

## 2. 自定义 `*_BASE_URL` 后请求返回 `404 Not Found`（nginx）

`sparrow` 的 `ResolveBaseURL` 会优先读取 `--base-url` 以及 `<PROVIDER>_BASE_URL` 环境变量（例如 `MINIMAX_BASE_URL`、`ANTHROPIC_BASE_URL`），优先级高于内置默认值。

对于 **Anthropic 协议** Provider（`anthropic`、`minimax`、`minimax-cn`），驱动会在 `BaseURL` 后直接拼接 `/messages`：
- 错误示例：`MINIMAX_BASE_URL=https://api.minimaxi.com` 或 `https://api.minimaxi.com/anthropic` → 实际请求 `/messages` 或 `/anthropic/messages` → **404**
- 正确示例：`MINIMAX_BASE_URL=https://api.minimaxi.com/anthropic/v1` → 实际请求 `/anthropic/v1/messages` → **200**

如果已使用 `minimax-cn` + `MINIMAX_CN_API_KEY`，无需额外设置 `MINIMAX_BASE_URL`（`minimax-cn` 只读取 `MINIMAX_CN_BASE_URL` 或内置默认值 `https://api.minimaxi.com/anthropic/v1`）。

---

## 3. 运行 `install.sh` 提示“无法访问 GitHub API，请检查网络或用 SPARROW_VERSION 指定版本”

该提示并不一定是本地断网，常见有两种原因（均会触发 GitHub API 返回 HTTP `403`）：

1. **代理共享 IP 触发 GitHub API 未认证限流（60 次/小时）**：
   - 使用公共代理出口 IP 时，`api.github.com` 很容易耗尽未认证额度并返回 `403 API rate limit exceeded`。
2. **设置了无过期时间的 Fine-grained PAT（> 366 天）被组织策略拒绝**：
   - 如果 shell 中导出了 `GITHUB_TOKEN` 且是 **No expiration（无失效时间）** 的 Fine-grained Personal Access Token，GitHub 组织策略可能会拒绝访问并返回 `403`（提示 lifetime > 366 days）。

### 解决方式

- **方式一（最简单）：显式指定版本跳过 API 查询**
  ```sh
  curl -fsSL https://raw.githubusercontent.com/sparrow-agent/sparrow-agent/main/install.sh | SPARROW_VERSION=v0.1.0 sh
  ```
- **方式二：使用有效期内（≤ 366 天）的 `GITHUB_TOKEN`**
  确认 `~/.zshrc`（或当前 shell）中已 `export GITHUB_TOKEN=...`，且 token 过期时间不超过 366 天。
