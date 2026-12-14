#!/usr/bin/env bash
# check-ai-review-trigger.sh 的测试。
#
# 为什么单独测：这个守卫要抓的是「pull_request_target 被平台策略静默拦下」
# 这件事。失效时的现场很干净——run 是 startup_failure，一个 job 都没有，
# 日志里也没有一行报错，PR 那边只看到一个红叉，很容易被当成「审查没发现
# 问题」。守卫自己一旦瞎报或漏报，恢复工作流的人就得从头再查一遍。
#
# 最危险的失败模式是「该报错时没报错」：运行结论已经是 startup_failure，
# 守卫却放行——那它跟没装一样，静默失效照旧。
#
# gh CLI 在 ubuntu runner 上有，本地不一定有；测试用一个替身，按
# STUB_MODE 摆出不同的运行记录。
#
# 用法: bash scripts/check-ai-review-trigger_test.sh
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
script="$root/scripts/check-ai-review-trigger.sh"
work=$(mktemp -d)
cleanup() { rm -rf "$work"; }
trap cleanup EXIT

failed=0
passed=0

# --- gh 替身 ----------------------------------------------------------------
# 替身把 GitHub 的运行记录接口摆成几种形态：
#   ok       最近一次运行成功
#   blocked  最近一次运行 startup_failure（策略拦下的典型现场）
#   running  最近一次运行仍在进行（事件已被放行，只是还没跑完）
#   none     一次都没跑过
#   apierr   接口调用失败
#   warnok   接口正常返回，但 stderr 上有 gh 的告警
#   badshape 接口返回的不是预期的运行记录结构
mkdir -p "$work/bin"
cat > "$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${GH_STUB_ARGS:-/dev/null}"
case "${STUB_MODE:-}" in
ok)
  printf '%s\n' '{"workflow_runs":[{"id":123,"conclusion":"success","html_url":"https://example.test/run/123","created_at":"2026-12-04T05:38:49Z"}]}'
  ;;
blocked)
  printf '%s\n' '{"workflow_runs":[{"id":124,"conclusion":"startup_failure","html_url":"https://example.test/run/124","created_at":"2026-12-04T05:38:49Z"}]}'
  ;;
running)
  printf '%s\n' '{"workflow_runs":[{"id":125,"conclusion":"in_progress","html_url":"https://example.test/run/125","created_at":"2026-12-04T05:38:49Z"}]}'
  ;;
none)
  printf '%s\n' '{"workflow_runs":[]}'
  ;;
apierr)
  echo 'gh: HTTP 404 Not Found' >&2
  exit 1
  ;;
warnok)
  # gh 的告警走 stderr，数据走 stdout。两者混在一起会把 JSON 弄成非法格式。
  echo 'gh: warning: token permissions are minimal' >&2
  printf '%s\n' '{"workflow_runs":[{"id":126,"conclusion":"success","html_url":"https://example.test/run/126","created_at":"2026-12-04T05:38:49Z"}]}'
  ;;
badshape)
  printf '%s\n' '{"message":"Not Found"}'
  ;;
*)
  echo "unknown STUB_MODE=${STUB_MODE:-}" >&2
  exit 2
  ;;
esac
STUB
chmod +x "$work/bin/gh"
export PATH="$work/bin:$PATH"

expect() {
  local want="$1" desc="$2" stub="$3"
  local out status
  set +e
  out=$(STUB_MODE="$stub" GITHUB_REPOSITORY="sparrow-agent/sparrow-agent" "$script" 2>&1)
  status=$?
  set -e

  if [ "$status" -eq "$want" ]; then
    passed=$((passed + 1))
    printf 'ok   %s\n' "$desc"
    return 0
  fi

  failed=$((failed + 1))
  printf 'FAIL %s：期望退出码 %s，实际 %s\n' "$desc" "$want" "$status" >&2
  printf '%s\n' "$out" >&2
}

# --- 用例 -------------------------------------------------------------------
expect 0 "最近一次运行成功 → 放行" ok
expect 1 "最近一次运行 startup_failure → 拦下" blocked
expect 0 "最近一次运行仍在进行 → 放行（事件确实被放行了）" running
expect 0 "一次都没跑过 → 放行" none
# 查不到真相 ≠ 没问题：接口调用失败必须显式失败，不能当成通过。
expect 2 "gh 调用失败 → 显式失败" apierr
# gh 的告警在 stderr 上，不能污染要解析的 JSON。
expect 0 "gh 在 stderr 上有告警 → 仍按 stdout 的 JSON 判定" warnok
# 响应结构不对时不能当成「没有运行记录」放过去——那是把「查不到」当成「没问题」。
expect 2 "响应不是预期的运行记录格式 → 显式失败" badshape

# 没给仓库名就没法定位运行记录，同样是显式失败而不是放行。
set +e
out=$(env -u GITHUB_REPOSITORY STUB_MODE=ok "$script" 2>&1)
status=$?
set -e
if [ "$status" -eq 2 ]; then
  passed=$((passed + 1))
  printf 'ok   缺少 GITHUB_REPOSITORY → 显式失败\n'
else
  failed=$((failed + 1))
  printf 'FAIL 缺少 GITHUB_REPOSITORY：期望退出码 2，实际 %s\n' "$status" >&2
  printf '%s\n' "$out" >&2
fi

# 查询必须限定在 pull_request_target 上：拿 workflow_dispatch 的运行来判定
# 等于没查——手动触发的事件本来就不受那条默认策略管。
GH_STUB_ARGS="$work/gh-args" STUB_MODE=ok GITHUB_REPOSITORY="sparrow-agent/sparrow-agent" "$script" >/dev/null
if grep -q 'event=pull_request_target' "$work/gh-args"; then
  passed=$((passed + 1))
  printf 'ok   查询限定在 pull_request_target 事件上\n'
else
  failed=$((failed + 1))
  printf 'FAIL 查询没有限定在 pull_request_target 事件上：%s\n' "$(cat "$work/gh-args")" >&2
fi

# 修复建议不能给出「allowed_events 只列 pull_request_target」的写法：照抄会建
# 出一条只许这一个事件的策略，把 push / pull_request 一起封掉，CI 与打包跟着
# 挂。提示里必须提醒白名单要保留仓库用到的其他事件。
set +e
out=$(STUB_MODE=blocked GITHUB_REPOSITORY="sparrow-agent/sparrow-agent" "$script" 2>&1)
status=$?
set -e
if [ "$status" -eq 1 ] &&
  printf '%s' "$out" | grep -q '白名单' &&
  printf '%s' "$out" | grep -q 'push'; then
  passed=$((passed + 1))
  printf 'ok   修复建议提醒了 allowed_events 白名单要保留其他事件\n'
else
  failed=$((failed + 1))
  printf 'FAIL 修复建议没有提醒 allowed_events 白名单要保留其他事件\n' >&2
  printf '%s\n' "$out" >&2
fi

if [ "$failed" -ne 0 ]; then
  printf '\n%s 个用例失败\n' "$failed" >&2
  exit 1
fi

printf '\n全部 %s 个用例通过\n' "$passed"
