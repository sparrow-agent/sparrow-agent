#!/usr/bin/env bash
# AI 审查工作流（.github/workflows/ai-review.yml）的行为测试。
#
# 为什么要测工作流本身：审查链路里最贵的两样东西——API key 和 PR 内容——
# 都在同一个 job 里。工作流跑歪了不会有人报错，只会在 PR 上留下一条看不懂的
# 结论，或者干脆什么都没有。例如迁移来源（igevin/mHost-go#130）曾出现过的
# 静默失效：pi 退出码 0，报告 0 字节，日志只有一句「AI review did not complete」。
#
# 这个脚本把工作流里最容易悄悄失守的几段逻辑抽出来单独跑：
#   1. Write models.json —— 端点协议、思考档位映射、上下文与输出预算。
#      协议写错（openai-completions）时，MiniMax 兼容层会把模型原生的工具
#      调用标记当正文返回，审查结果变成残骸或空。
#   2. Run AI review —— 报告加工：空输出判失败、工具调用标记判失败、
#      正常报告判成功。
#   3. Build diff with size guard —— 超限降级的核心目录白名单必须覆盖
#      guard 与审查 prompt 自身。
#
# 两段逻辑都直接写在工作流里（它们必须待在受信的工作流定义里：PR 分支上
# 的任何脚本都不能带 key 执行），所以测试用「从 YAML 里把步骤原文抠出来再
# 执行」的方式测，而不是复制一份到脚本里——复制的那份很快就跟真身对不上了。
#
# 用法: bash scripts/check-ai-review-workflow_test.sh
#
# 依赖: awk、jq、perl。timeout 由脚本自带的替身顶掉——macOS 没有 coreutils
# 的 timeout，用系统的会让这个测试在 macOS 上直接挂掉。
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

workflow=".github/workflows/ai-review.yml"

if [ ! -f "$workflow" ]; then
  printf 'check-ai-review-workflow: 找不到 %s\n' "$workflow" >&2
  exit 2
fi

failures=0
fail() {
  printf 'FAIL %s\n' "$1" >&2
  failures=$((failures + 1))
}
pass() {
  printf 'ok   %s\n' "$1"
}

tmp=$(mktemp -d "${TMPDIR:-/tmp}/check-ai-review-workflow.XXXXXX")
cleanup() { rm -rf "$tmp"; }
trap cleanup EXIT

# 从工作流里抠出某个步骤的 run 块原文。
#
# 步骤的形状固定：
#   "      - name: <名字>"
#   "        run: |"
#   "          <正文，每行 10 个空格缩进>"
# 遇到缩进少于 10 空格的行就是块的结束。
extract_step() {
  awk -v target="$1" '
    $0 == "      - name: " target { found = 1; next }
    found && $0 == "        run: |" { inrun = 1; next }
    found && inrun {
      if ($0 ~ /^          / || $0 == "") { print; next }
      exit
    }
  ' "$workflow"
}

write_step=$(extract_step "Write models.json")
run_step=$(extract_step "Run AI review")

if [ -z "$write_step" ]; then
  fail "从工作流里找不到 Write models.json 步骤"
  exit 1
fi
if [ -z "$run_step" ]; then
  fail "从工作流里找不到 Run AI review 步骤"
  exit 1
fi

# ── 1. Write models.json ────────────────────────────────────────────────

gen_models() {
  # $1: AI_REVIEW_MODEL  $2: AI_REVIEW_BASE_URL  $3: AI_REVIEW_CONTEXT_WINDOW
  # $4: AI_REVIEW_THINKING (默认 low)  $5: AI_REVIEW_MAX_TOKENS (默认空)
  # $6: AI_REVIEW_ADAPTIVE_THINKING (默认 true)
  # 输出：生成的 models.json 路径
  local out_dir="$tmp/gen-$RANDOM"
  mkdir -p "$out_dir/pi-agent"
  (
    cd "$out_dir"
    AI_REVIEW_MODEL="$1" \
    AI_REVIEW_BASE_URL="$2" \
    AI_REVIEW_CONTEXT_WINDOW="$3" \
    AI_REVIEW_THINKING="${4-low}" \
    AI_REVIEW_MAX_TOKENS="${5-}" \
    AI_REVIEW_ADAPTIVE_THINKING="${6-true}" \
    PI_CODING_AGENT_DIR="$out_dir/pi-agent" \
    bash -c "$write_step" >/dev/null 2>&1
  ) || {
    # 不在这里喊：调用方知道自己在期待什么失败（例如端点族不匹配），
    # 由它给出用例名。
    return 1
  }
  printf '%s/pi-agent/models.json' "$out_dir"
}

jq_check() {
  # $1: models.json 路径  $2: jq 表达式  $3: 期望值  $4: 用例名
  local got
  got=$(jq -r "$2" "$1" 2>/dev/null || printf '<error>')
  if [ "$got" = "$3" ]; then
    pass "$4"
  else
    fail "$4：期望 $3，实际 $got"
  fi
}

models=$(gen_models "MiniMax-M3.1-Flash" "https://api.minimaxi.com/anthropic" "")

jq_check "$models" '.providers["ai-review"].api' "anthropic-messages" \
  "端点协议是 anthropic-messages（openai-completions 会把工具调用标记当正文返回）"
jq_check "$models" '.providers["ai-review"].baseUrl' "https://api.minimaxi.com/anthropic" \
  "端点基址原样落进 models.json"
jq_check "$models" '.providers["ai-review"].models[0].id' "MiniMax-M3.1-Flash" \
  "模型 ID 落进 models.json"
jq_check "$models" '.providers["ai-review"].models[0].maxTokens' "524288" \
  "输出预算是模型真实上限（16384 是 Pi schema 的默认值，不够长审查用）"
jq_check "$models" '.providers["ai-review"].models[0].thinkingLevelMap.low' "low" \
  "思考档位有映射（没有映射时 --thinking low 到不了端点，端点按 max 思考）"
jq_check "$models" '.providers["ai-review"].models[0].compat.forceAdaptiveThinking' "true" \
  "Anthropic 兼容端点要求 adaptive thinking 格式"
jq_check "$models" '.providers["ai-review"].models[0].contextWindow' "1000000" \
  "上下文长度按模型自动推导"

# 上下文长度显式设置时以变量为准。
models=$(gen_models "MiniMax-M3.1-Flash" "https://api.minimaxi.com/anthropic" "123456")
jq_check "$models" '.providers["ai-review"].models[0].contextWindow' "123456" \
  "显式设置的上下文长度优先于自动推导"

# 配成非数字时回落到默认值，而不是让 jq 报错、生成不出 models.json。
models=$(gen_models "MiniMax-M3.1-Flash" "https://api.minimaxi.com/anthropic" "200k")
jq_check "$models" '.providers["ai-review"].models[0].contextWindow' "204800" \
  "上下文长度不是纯数字时回落到 204800"

# 任意模型默认都获得 maxTokens=524288，并按配置生成 thinkingLevelMap，不再按模型名白名单限制。
models=$(gen_models "DeepSeek-Flash" "https://api.minimaxi.com/anthropic" "" "medium")
jq_check "$models" '.providers["ai-review"].models[0].maxTokens' "524288" \
  "任意模型默认 maxTokens 均为 524288（不设模型白名单）"
jq_check "$models" '.providers["ai-review"].models[0].thinkingLevelMap.medium' "medium" \
  "任意模型配置 thinking=medium 时均生成 thinkingLevelMap"
jq_check "$models" '.providers["ai-review"].models[0].compat.forceAdaptiveThinking' "true" \
  "任意模型配置 thinking=medium 时均开启 forceAdaptiveThinking"

# 显式设置 AI_REVIEW_MAX_TOKENS 时以变量为准；非数字回落到 524288。
models=$(gen_models "DeepSeek-Flash" "https://api.minimaxi.com/anthropic" "" "medium" "65536")
jq_check "$models" '.providers["ai-review"].models[0].maxTokens' "65536" \
  "显式设置的 AI_REVIEW_MAX_TOKENS 优先于默认值"
models=$(gen_models "DeepSeek-Flash" "https://api.minimaxi.com/anthropic" "" "medium" "bad")
jq_check "$models" '.providers["ai-review"].models[0].maxTokens' "524288" \
  "AI_REVIEW_MAX_TOKENS 不是纯数字时回落到 524288"

# thinking=off 或 AI_REVIEW_ADAPTIVE_THINKING=false 时不注入 thinkingLevelMap 与 compat。
models=$(gen_models "MiniMax-M3.1-Flash" "https://api.minimaxi.com/anthropic" "" "off")
jq_check "$models" '.providers["ai-review"].models[0].thinkingLevelMap == null' "true" \
  "thinking=off 时不注入 thinkingLevelMap"
jq_check "$models" '.providers["ai-review"].models[0].compat == null' "true" \
  "thinking=off 时不注入 compat"

models=$(gen_models "MiniMax-M3" "https://api.minimaxi.com/anthropic" "" "low" "" "false")
jq_check "$models" '.providers["ai-review"].models[0].thinkingLevelMap == null' "true" \
  "AI_REVIEW_ADAPTIVE_THINKING=false 时不注入 thinkingLevelMap"
jq_check "$models" '.providers["ai-review"].models[0].compat == null' "true" \
  "AI_REVIEW_ADAPTIVE_THINKING=false 时不注入 compat"

# 端点族不匹配（baseUrl 还指着旧的 OpenAI 兼容地址）时必须当场报错：
# api=anthropic-messages 配 /v1 端点，请求会被端点拒收，而只校验 api
# 字面量的检查永远发现不了。
if models=$(gen_models "MiniMax-M3.1-Flash" "https://api.minimaxi.com/v1" ""); then
  fail "baseUrl 指向 OpenAI 兼容端点时应当报错退出"
else
  pass "baseUrl 指向 OpenAI 兼容端点时当场报错"
fi

# 工作流里的默认端点必须就是 Anthropic 兼容端点。
if grep -q "AI_REVIEW_BASE_URL || 'https://api.minimaxi.com/anthropic'" "$workflow"; then
  pass "工作流默认端点是 Anthropic 兼容端点"
else
  fail "工作流默认端点不是 Anthropic 兼容端点（grep 没匹配到 anthropic 默认值）"
fi

# ── 2. Run AI review 的报告加工 ──────────────────────────────────────────

# 用替身 pi 顶掉真实调用：审查这一步只关心「pi 的 stdout 长什么样」，
# 至于模型怎么想出来的，这里不测。
make_stub_pi() {
  # $1: 替身 stdout 的内容文件
  local bin_dir="$tmp/bin"
  mkdir -p "$bin_dir"
  cat > "$bin_dir/pi" <<STUB
#!/usr/bin/env bash
cat "$1"
exit 0
STUB
  chmod +x "$bin_dir/pi"
  # timeout 替身：丢掉时长参数，把剩下的命令原样执行。macOS 没有 coreutils
  # 的 timeout，测试不能依赖系统是否装了它。
  cat > "$bin_dir/timeout" <<'STUB'
#!/usr/bin/env bash
shift
exec "$@"
STUB
  chmod +x "$bin_dir/timeout"
  printf '%s' "$bin_dir"
}

run_review_step() {
  # $1: pi stdout 的内容文件  $2: 输出的 status
  local bin_dir fixture
  fixture="$1"
  bin_dir=$(make_stub_pi "$fixture")
  local work="$tmp/review-$RANDOM"
  mkdir -p "$work/runner-temp"
  : > "$work/runner-temp/prev-review.md"
  : > "$work/runner-temp/ai-review-guard.ts"
  : > "$work/pr.diff"
  printf '审查标准\n' > "$work/ai-review-prompt.md"
  local outputs="$work/github_output"
  : > "$outputs"
  local log="$work/step.log"
  (
    cd "$work"
    PATH="$bin_dir:$PATH" \
    RUNNER_TEMP="$work/runner-temp" \
    GITHUB_OUTPUT="$outputs" \
    AI_REVIEW_MODEL="MiniMax-M3.1-Flash" \
    AI_REVIEW_THINKING="low" \
    AI_REVIEW_API_KEY="dummy" \
    PI_CODING_AGENT_DIR="$work/pi-agent" \
    bash -c "$run_step" > "$log" 2>&1
  ) || true
  local status
  status=$(grep '^status=' "$outputs" 2>/dev/null | tail -n 1 | cut -d= -f2- || printf 'none')
  printf '%s\n%s' "$status" "$(cat "$log")"
}

# 正常报告 → 成功。
printf '✅ 可以合并\n\n没有发现问题。\n' > "$tmp/clean.md"
result=$(run_review_step "$tmp/clean.md")
status=$(printf '%s' "$result" | head -n 1)
if [ "$status" = "ok" ]; then
  pass "正常报告判成功"
else
  fail "正常报告应判成功，实际 $status"
fi

# 首行带 Markdown 标题井号的 verdict 也算约定的首行：模型确实会这么写，
# 不该因此报警。
printf '## ✅ 可以合并\n\n没有问题。\n' > "$tmp/heading.md"
result=$(run_review_step "$tmp/heading.md")
status=$(printf '%s' "$result" | head -n 1)
if [ "$status" = "ok" ]; then
  pass "带 Markdown 标题的 verdict 判成功"
else
  fail "带 Markdown 标题的 verdict 应判成功，实际 $status"
fi
if printf '%s' "$result" | grep -q '::warning::审查首行不是约定的合并决策 token'; then
  fail "带 Markdown 标题的 verdict 不该触发首行格式警告"
else
  pass "带 Markdown 标题的 verdict 不触发格式警告"
fi

# 粗体 verdict：prompt 明确要求 Markdown，模型把首行写成
# "**✅ 可以合并**" 很常见——修饰符没剥干净就会被当成「不像报告」。
printf '**✅ 可以合并**\n\n没有问题。\n' > "$tmp/bold.md"
result=$(run_review_step "$tmp/bold.md")
status=$(printf '%s' "$result" | head -n 1)
if [ "$status" = "ok" ]; then
  pass "粗体 verdict 判成功"
else
  fail "粗体 verdict 应判成功，实际 $status"
fi
if printf '%s' "$result" | grep -q '::warning::审查首行不是约定的合并决策 token'; then
  fail "粗体 verdict 不该触发首行格式警告"
else
  pass "粗体 verdict 不触发格式警告"
fi

# 空输出 → 失败（pi 退出码 0 但什么都没产出的典型静默失败现场）。
: > "$tmp/empty.md"
result=$(run_review_step "$tmp/empty.md")
status=$(printf '%s' "$result" | head -n 1)
if [ "$status" = "failed" ]; then
  pass "空输出判失败"
else
  fail "空输出应判失败，实际 $status"
fi

# 只有思考链 → 剥掉思考链后为空，同样判失败。
printf '<think>模型独白</think>\n' > "$tmp/think.md"
result=$(run_review_step "$tmp/think.md")
status=$(printf '%s' "$result" | head -n 1)
if [ "$status" = "failed" ]; then
  pass "只吐思考链判失败"
else
  fail "只吐思考链应判失败，实际 $status"
fi

# 正常报告里引用了被审 diff 的片段（片段里恰好有工具调用标记字面量）时，
# 不能被误判成泄漏——夹具必须真的含 <invoke name= 这种标记，否则这条用例
# 压根没碰到工作流里的正则，等于没测。
#
# 泄漏的判据有两条，任一成立才算：有标记，且首行不是约定的合并决策。
printf '✅ 可以合并\n\n测试夹具里有 <invoke name="ls"> 这种字面量。\n' > "$tmp/quoted.md"
result=$(run_review_step "$tmp/quoted.md")
status=$(printf '%s' "$result" | head -n 1)
if [ "$status" = "ok" ]; then
  pass "正常报告引用了标记字面量时不误判为泄漏"
else
  fail "正常报告引用了标记字面量时不该判失败，实际 $status"
fi

# 端点泄漏的工具调用标记 → 失败，绝不当成报告发出去。
printf '<invoke name="ls"><cmd>ls /tmp</cmd><tool_call>\n' > "$tmp/leak.md"
result=$(run_review_step "$tmp/leak.md")
status=$(printf '%s' "$result" | head -n 1)
if [ "$status" = "failed" ]; then
  pass "工具调用标记判失败（残骸不当报告发出去）"
else
  fail "工具调用标记应判失败，实际 $status"
fi

# 失败时必须把 stdout 尾部打进日志：最典型的现场是「pi 退出码 0、报告 0 字节」，
# 只看 stderr 只有一行 guard 的加载日志，看不出模型到底吐了什么。
result=$(run_review_step "$tmp/empty.md")
if printf '%s' "$result" | grep -q 'pi stdout (tail 20)'; then
  pass "失败时把 stdout 尾部打进日志"
else
  fail "失败时没有把 stdout 尾部打进日志"
fi

# ── 3. 超限降级的核心白名单回归检查 ─────────────────────────────────────────
# diff 超限时切到 core-only，pathspec 必须同时包含 guard 与审查 prompt 自身，
# 否则超限 PR 可以顺带修改防线或放宽审查标准而完全避开审查。
diff_step=$(extract_step "Build diff with size guard")
if printf '%s' "$diff_step" | grep -q '\.github/ai-review' &&
   printf '%s' "$diff_step" | grep -q '\.github/ai-review-prompt\.md'; then
  pass "core-only 白名单包含 .github/ai-review 与 .github/ai-review-prompt.md"
else
  fail "core-only 白名单缺少 .github/ai-review 或 .github/ai-review-prompt.md"
fi

ref_step=$(extract_step "Require trusted workflow ref")
if [[ -z "$ref_step" || "$ref_step" == *'${{'* ]] ||
   ! grep -Fq 'REF_NAME: ${{ github.ref_name }}' "$workflow" ||
   ! grep -Fq 'DEFAULT_BRANCH: ${{ github.event.repository.default_branch }}' "$workflow"; then
  fail "ref 必须经环境变量传入"
fi
check_ref() {
  GITHUB_REF_TYPE="$1" REF_NAME="$2" DEFAULT_BRANCH=main bash -eu -c "$ref_step" >/dev/null
}
if check_ref branch main && ! check_ref tag main && ! check_ref branch 'topic/"$name'; then
  pass "只允许默认分支手动复审"
else
  fail "手动复审 ref 校验"
fi
model='test"model\v2'
if models=$(gen_models "$model" "https://api.minimaxi.com/anthropic" ""); then
  jq_check "$models" '.providers["ai-review"].models[0].id' "$model" "模型名按字面值传入 jq"
else
  fail "模型名的引号和反斜杠应原样保留"
fi

# 用临时仓库执行真实的超限降级步骤，避免只匹配到了注释或横幅。
(
  export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.org
  export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.org
  unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
  git init -q "$tmp/repo"
  cd "$tmp/repo"
  mkdir .github config session trust schedule
  echo test > .github/ai-review-prompt.md
  git add .
  git commit -qm base
  for f in config/a session/b trust/c schedule/d install.ps1; do echo test > "$f"; done
  awk 'BEGIN { for (i=0; i<100; i++) print i }' > notes.txt
  git add .
  git commit -qm head
  BASE=HEAD~1 BASE_TIP=HEAD~1 HEAD=HEAD MAX_DIFF_LINES=60 GITHUB_OUTPUT=out bash -eu -c "$diff_step"
)
grep -qx mode=core-only "$tmp/repo/out" || fail "应触发 core-only"
for f in config/a session/b trust/c schedule/d install.ps1; do
  grep -Fqx "+++ b/$f" "$tmp/repo/pr.diff" || fail "core-only 遗漏 $f"
done
if grep -q notes.txt "$tmp/repo/pr.diff"; then fail "core-only 未过滤非核心路径"; fi

if [ "$failures" -gt 0 ]; then
  printf '\ncheck-ai-review-workflow: %s 项检查未通过\n' "$failures" >&2
  exit 1
fi

printf 'ok   AI 审查工作流的端点配置与报告加工全部符合预期\n'
