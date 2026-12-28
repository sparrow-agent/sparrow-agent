#!/usr/bin/env bash
# watch-pigo-release.sh 的测试：用替身 gh 模拟上游 release 与本仓库已有 issue。
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
script="$root/scripts/watch-pigo-release.sh"
work=$(mktemp -d)
trap 'rm -rf "${work}"' EXIT

passed=0
failed=0

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  failed=$((failed + 1))
}

pass() {
  printf 'ok: %s\n' "$1"
  passed=$((passed + 1))
}

# 参数：name, releases_json, existing_bodies, extra_env_assignments...
run_case() {
  local name="$1" releases_json="$2" existing="$3"
  shift 3
  local case_dir="${work}/${name}"
  local bin_dir="${case_dir}/bin"
  mkdir -p "${bin_dir}"
  printf '%s\n' "${releases_json}" > "${case_dir}/releases.json"
  : > "${case_dir}/tag.json"
  : > "${case_dir}/created"
  : > "${case_dir}/labels"
  printf '%s' "${existing}" > "${case_dir}/existing"

  cat > "${bin_dir}/gh" <<'GH_EOF'
#!/usr/bin/env bash
set -euo pipefail
cmd="${1:-}"; sub="${2:-}"
case "${cmd}:${sub}" in
  label:create)
    printf '%s\n' "$*" >> "${LABEL_FILE}"
    exit 0 ;;
  api:*)
    for a in "$@"; do
      if [[ "$a" == *"/releases/tags/"* ]]; then
        cat "${TAG_FIXTURE_FILE}"
        exit 0
      fi
    done
    # 脚本传入 --jq，用真实的 jq 应用该过滤器以贴近真实 gh 行为
    filter=""
    prev=""
    for a in "$@"; do
      if [ "$prev" = "--jq" ]; then filter="$a"; fi
      prev="$a"
    done
    if [ -n "$filter" ]; then
      jq "$filter" < "${RELEASES_FILE}"
    else
      cat "${RELEASES_FILE}"
    fi
    exit 0 ;;
  issue:list)
    cat "${EXISTING_FILE}"
    exit 0 ;;
  issue:create)
    title=""
    body=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --title) title="$2"; shift 2 ;;
        --body) body="$2"; shift 2 ;;
        *) shift ;;
      esac
    done
    printf '%s\t%s\n' "${title}" "$(printf '%s' "${body}" | base64 | tr -d '\n')" >> "${CREATED_FILE}"
    printf 'https://example.com/issues/1\n'
    exit 0 ;;
esac
echo "unexpected gh args: $*" >&2
exit 1
GH_EOF
  chmod +x "${bin_dir}/gh"

  env PATH="${bin_dir}:$PATH" \
    TARGET_REPO="owner/repo" \
    UPSTREAM_REPO="smallnest/pigo" \
    RELEASES_FILE="${case_dir}/releases.json" \
    TAG_FIXTURE_FILE="${case_dir}/tag.json" \
    EXISTING_FILE="${case_dir}/existing" \
    CREATED_FILE="${case_dir}/created" \
    LABEL_FILE="${case_dir}/labels" \
    "$@" bash "${script}" > "${case_dir}/stdout" 2> "${case_dir}/stderr" || {
      cat "${case_dir}/stderr" >&2
      fail "${name}: 脚本退出非零"
      return 1
    }
}

releases_three=$(cat <<'JSON'
[
  {"tag_name":"v0.1.0","name":"0.1","html_url":"https://x/v0.1.0","published_at":"2026-01-01T00:00:00Z","draft":false,"prerelease":false,"body":"notes 1"},
  {"tag_name":"v0.2.0-rc1","name":"rc","html_url":"https://x/rc","published_at":"2026-01-02T00:00:00Z","draft":false,"prerelease":true,"body":"rc"},
  {"tag_name":"v0.2.0","name":"0.2","html_url":"https://x/v0.2.0","published_at":"2026-01-03T00:00:00Z","draft":false,"prerelease":false,"body":"notes 2"},
  {"tag_name":"v0.3.0","name":"0.3","html_url":"https://x/v0.3.0","published_at":"2026-01-04T00:00:00Z","draft":false,"prerelease":false,"body":""}
]
JSON
)

# 1. 首次运行只建最新正式 release 的 issue（跳过 prerelease）
run_case first_run "${releases_three}" ""
lines=$(wc -l < "${work}/first_run/created" | tr -d ' ')
if [ "${lines}" = "1" ] && grep -q 'pigo 有更新（v0.3.0）' "${work}/first_run/created" && grep -q 'pigo-release:v0.3.0' <(cut -f2 "${work}/first_run/created" | base64 -d); then
  pass "首次运行以最新正式 release 为基线"
else
  fail "首次运行结果不符: $(cat "${work}/first_run/created")"
fi

# 记录最近一次 run_case 创建的 marker 到 existing 文件（模拟下一轮运行前的持久状态）。
record_created() {
  local case_dir="${work}/$1"
  local line body markers
  markers=""
  while IFS=$'\t' read -r _ body; do
    [ -z "${body}" ] && continue
    markers+="$(printf '%s' "${body}" | base64 -d | grep -o '<!-- pigo-release:[^ ]* -->')"$'\n'
  done < "${case_dir}/created"
  printf '%s' "${markers}" >> "${case_dir}/existing"
}

# 2. 连续定时扫描：第二次无新增为 0 单（不补建基线前旧版本），新增 v0.4.0、v0.5.0 时各建一单
run_case sequential "${releases_three}" ""
lines=$(wc -l < "${work}/sequential/created" | tr -d ' ')
if [ "${lines}" = "1" ] && grep -q 'v0.3.0' "${work}/sequential/created"; then
  pass "连续运行第 1 次：基线建 v0.3.0"
else
  fail "连续运行第 1 次结果不符: $(cat "${work}/sequential/created")"
fi
record_created sequential

run_case sequential "${releases_three}" "$(cat "${work}/sequential/existing")"
if [ ! -s "${work}/sequential/created" ]; then
  pass "连续运行第 2 次：无新增建 0 单，不补建 v0.1.0/v0.2.0"
else
  fail "连续运行第 2 次仍补建旧版本: $(cat "${work}/sequential/created")"
fi

releases_four=$(jq -c '. + [{"tag_name":"v0.4.0","name":"0.4","html_url":"https://x/v0.4.0","published_at":"2026-01-05T00:00:00Z","draft":false,"prerelease":false,"body":"notes 4"}]' <<<"${releases_three}")
run_case sequential "${releases_four}" "$(cat "${work}/sequential/existing")"
if grep -q 'v0.4.0' "${work}/sequential/created" \
  && [ "$(wc -l < "${work}/sequential/created" | tr -d ' ')" = "1" ]; then
  pass "连续运行第 3 次：仅新增 v0.4.0 建一单"
else
  fail "连续运行第 3 次结果不符: $(cat "${work}/sequential/created")"
fi
record_created sequential
releases_five=$(jq -c '. + [{"tag_name":"v0.5.0","name":"0.5","html_url":"https://x/v0.5.0","published_at":"2026-01-06T00:00:00Z","draft":false,"prerelease":false,"body":"notes 5"}]' <<<"${releases_four}")
run_case sequential "${releases_five}" "$(cat "${work}/sequential/existing")"
if grep -q 'v0.5.0' "${work}/sequential/created" \
  && ! grep -q 'v0.4.0' "${work}/sequential/created" \
  && [ "$(wc -l < "${work}/sequential/created" | tr -d ' ')" = "1" ]; then
  pass "连续运行新增 v0.4.0、v0.5.0 各建一单且不重复"
else
  fail "连续运行新增版本结果不符: $(cat "${work}/sequential/created")"
fi

# 3. 无新 release 时不创建
run_case noop "${releases_three}" "<!-- pigo-release:v0.1.0 -->
<!-- pigo-release:v0.2.0 -->
<!-- pigo-release:v0.3.0 -->"
lines=$(wc -l < "${work}/noop/created" | tr -d ' ')
if [ "${lines}" = "0" ]; then
  pass "无新版本时不重复建 issue"
else
  fail "重复创建了 issue"
fi

# 4. 手动指定 tag 补建（可补建时间边界之前的历史版本）
run_case manual "${releases_three}" '<!-- pigo-release:v0.3.0 -->' MANUAL_TAG=v0.2.0
if grep -q 'v0.2.0' "${work}/manual/created" && [ "$(wc -l < "${work}/manual/created" | tr -d ' ')" = "1" ]; then
  pass "手动指定 tag 只补建该版本"
else
  fail "手动指定 tag 失败"
fi

tag_file="${work}/tag.json"
cat > "${tag_file}" <<'JSON'
{"tag_name":"v0.4.0","html_url":"https://x/v0.4.0","published_at":"2026-01-05T00:00:00Z","draft":false,"prerelease":false,"body":null}
JSON
run_case manual_old "${releases_three}" "" MANUAL_TAG=v0.4.0 TAG_FIXTURE_FILE="${tag_file}"
if grep -q 'v0.4.0' "${work}/manual_old/created" && grep -q '未填写 Release Notes' <(cut -f2 "${work}/manual_old/created" | base64 -d); then
  pass "不在最近列表内的 tag 可单独查询补建（含空 notes 兜底）"
else
  fail "单独查询 tag 补建失败"
fi

# 5. 已存在指定 tag 时跳过
run_case manual_dup "${releases_three}" '<!-- pigo-release:v0.2.0 -->' MANUAL_TAG=v0.2.0
if [ ! -s "${work}/manual_dup/created" ]; then
  pass "手动指定已存在的 tag 时幂等跳过"
else
  fail "手动指定已存在 tag 仍创建了 issue"
fi

# 6. DRY_RUN 不调用 issue create，也不调用 label create
run_case dryrun "${releases_three}" "" DRY_RUN=true
lines=$(wc -l < "${work}/dryrun/created" | tr -d ' ')
if [ "${lines}" = "0" ] && grep -q '\[dry-run\]' "${work}/dryrun/stdout"; then
  pass "DRY_RUN 只打印不创建"
else
  fail "DRY_RUN 行为不符"
fi
if [ ! -s "${work}/dryrun/labels" ]; then
  pass "DRY_RUN 不写入标签"
else
  fail "DRY_RUN 仍尝试创建标签: $(cat "${work}/dryrun/labels")"
fi

printf '\n%d passed, %d failed\n' "${passed}" "${failed}"
[ "${failed}" -eq 0 ]
