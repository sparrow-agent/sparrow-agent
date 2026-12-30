#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "${script_dir}/.." && pwd)"
nightly_wf="${repo_root}/.github/workflows/nightly.yml"
ci_wf="${repo_root}/.github/workflows/ci.yml"
release_wf="${repo_root}/.github/workflows/release.yml"

tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/check-nightly-plan-test.XXXXXX")"
trap 'rm -rf "${tmp_dir}"' EXIT

extract_step_script() {
  local workflow_path="$1"
  local step_name="$2"
  local out_path="$3"
  python3 - "${workflow_path}" "${step_name}" "${out_path}" <<'PYEOF'
import sys
import textwrap
from pathlib import Path

wf_path, step_name, out_path = sys.argv[1:4]
lines = Path(wf_path).read_text(encoding="utf-8").splitlines()

target = f"- name: {step_name}"
step_idx = None
step_indent = None
for i, line in enumerate(lines):
    stripped = line.lstrip(" ")
    if stripped == target:
        step_idx = i
        step_indent = len(line) - len(stripped)
        break

if step_idx is None:
    raise SystemExit(f"step not found: {step_name!r} in {wf_path}")

run_idx = None
run_indent = None
for i in range(step_idx + 1, len(lines)):
    line = lines[i]
    if not line.strip():
        continue
    indent = len(line) - len(line.lstrip(" "))
    if indent <= step_indent:
        break
    if line.lstrip(" ") == "run: |":
        run_idx = i
        run_indent = indent
        break

if run_idx is None:
    raise SystemExit(f"'run: |' block not found for step: {step_name!r}")

body = []
for i in range(run_idx + 1, len(lines)):
    line = lines[i]
    if line.strip():
        indent = len(line) - len(line.lstrip(" "))
        if indent <= run_indent:
            break
    body.append(line)

Path(out_path).write_text(textwrap.dedent("\n".join(body)) + "\n", encoding="utf-8")
PYEOF
}

extract_step_script "${nightly_wf}" "Check previous nightly results on main" "${tmp_dir}/planner.sh"
extract_step_script "${nightly_wf}" "Report failure to repository maintainers" "${tmp_dir}/notifier.sh"

# 1. 验证 workflow 基础约束
if grep -q "windows-latest" "${ci_wf}"; then
  echo "ci.yml must not request windows-latest runners" >&2
  exit 1
fi
if ! python3 - "${nightly_wf}" "${release_wf}" <<'PYEOF'
import sys
from pathlib import Path

nightly = Path(sys.argv[1]).read_text(encoding="utf-8")
release = Path(sys.argv[2]).read_text(encoding="utf-8")

snapshot_block = nightly.split("\n  snapshot:\n", 1)[1].split("\n  notify:\n", 1)[0]
assert "fetch-depth: 0" in snapshot_block, "nightly snapshot checkout must set fetch-depth: 0"
assert "persist-credentials: false" in snapshot_block, "nightly snapshot checkout must disable persist-credentials"

goreleaser_block = release.split("\n  goreleaser:\n", 1)[1]
assert "needs: [verify-ubuntu, verify-windows]" in goreleaser_block, "release goreleaser job must depend on verify-ubuntu and verify-windows"
assert "queue:" not in nightly and "queue:" not in release, "do not use queue: max in concurrency blocks"
PYEOF
then
  exit 1
fi

# 2. 模拟 gh 验证 planner 的 9 个历史判断场景（直接执行 workflow 中的 jq 逻辑）
run_planner_case() {
  local case_name="$1"
  local want_skip="$2"
  local runs_json="$3"
  shift 3
  local case_dir="${tmp_dir}/case-${case_name}"
  mkdir -p "${case_dir}"
  printf '%s\n' "${runs_json}" > "${case_dir}/runs.json"
  local idx=1
  while [ "$#" -gt 0 ]; do
    printf '%s\n' "$1" > "${case_dir}/${idx}.json"
    idx=$((idx + 1))
    shift
  done
  local gh_out="${case_dir}/github_output"
  : > "${gh_out}"

  cat > "${case_dir}/run.sh" <<'EOF'
set -euo pipefail
gh() {
  if [[ "$1" != "api" ]]; then
    echo "unexpected gh command: $*" >&2
    return 1
  fi
  shift
  local endpoint="$1"
  shift
  local jq_expr=""
  while [[ "$#" -gt 0 ]]; do
    case "$1" in
      --paginate) shift ;;
      --jq) jq_expr="$2"; shift 2 ;;
      *) echo "unexpected gh api arg: $1" >&2; return 1 ;;
    esac
  done
  if [[ "${endpoint}" == */workflows/nightly.yml/runs* ]]; then
    jq -r "${jq_expr}" "${CASE_DIR}/runs.json"
  elif [[ "${endpoint}" =~ /runs/([0-9]+)/jobs$ ]]; then
    jq -r "${jq_expr}" "${CASE_DIR}/${BASH_REMATCH[1]}.json"
  else
    echo "unexpected endpoint: ${endpoint}" >&2
    return 1
  fi
}
EOF
  cat "${tmp_dir}/planner.sh" >> "${case_dir}/run.sh"

  CASE_DIR="${case_dir}" \
  GITHUB_OUTPUT="${gh_out}" \
  GITHUB_REPOSITORY="sparrow-agent/sparrow-agent" \
  GITHUB_SHA="0123456789abcdef0123456789abcdef01234567" \
  bash "${case_dir}/run.sh"

  local got=""
  if grep -q '^skip=true$' "${gh_out}"; then
    got="true"
  else
    got="false"
  fi
  if [[ "${got}" != "${want_skip}" ]]; then
    echo "planner case '${case_name}': got skip=${got}, want skip=${want_skip}" >&2
    exit 1
  fi
}

complete_job='{"jobs":[{"name":"windows-test","conclusion":"success","steps":[]},{"name":"snapshot","conclusion":"success","steps":[{"name":"Upload snapshot artifacts","conclusion":"success"}]}]}'
skipped_job='{"jobs":[{"name":"windows-test","conclusion":"skipped","steps":[]},{"name":"snapshot","conclusion":"skipped","steps":[]}]}'
legacy_job='{"jobs":[{"name":"windows-test","conclusion":"success","steps":[]}]}'
upload_skipped_job='{"jobs":[{"name":"windows-test","conclusion":"success","steps":[]},{"name":"snapshot","conclusion":"success","steps":[{"name":"Upload snapshot artifacts","conclusion":"skipped"}]}]}'
snapshot_fail_job='{"jobs":[{"name":"windows-test","conclusion":"success","steps":[]},{"name":"snapshot","conclusion":"failure","steps":[{"name":"Upload snapshot artifacts","conclusion":"skipped"}]}]}'
windows_fail_job='{"jobs":[{"name":"windows-test","conclusion":"failure","steps":[]},{"name":"snapshot","conclusion":"skipped","steps":[]}]}'
windows_cancel_job='{"jobs":[{"name":"windows-test","conclusion":"cancelled","steps":[]},{"name":"snapshot","conclusion":"skipped","steps":[]}]}'

# 场景 1：无历史记录
run_planner_case "empty" "false" '{"workflow_runs":[]}'

# 场景 2：单次完整成功（windows-test + snapshot + 上传全部 success）
run_planner_case "single-complete" "true" \
  '{"workflow_runs":[{"id":1,"event":"schedule"}]}' \
  "${complete_job}"

# 场景 3：最近一次为 skipped，更早一次完整成功
run_planner_case "skipped-then-complete" "true" \
  '{"workflow_runs":[{"id":1,"event":"schedule"},{"id":2,"event":"workflow_dispatch"}]}' \
  "${skipped_job}" "${complete_job}"

# 场景 4：最近一次是 PR 运行（应被过滤），更早一次为完整成功的定时运行
run_planner_case "pr-filtered-then-complete" "true" \
  '{"workflow_runs":[{"id":1,"event":"pull_request"},{"id":2,"event":"schedule"}]}' \
  "${windows_fail_job}" "${complete_job}"

# 场景 5：历史记录只有 windows-test 成功、无 snapshot job（旧版）
run_planner_case "legacy-windows-only" "false" \
  '{"workflow_runs":[{"id":1,"event":"schedule"}]}' \
  "${legacy_job}"

# 场景 6：windows-test 与 snapshot 成功，但 Upload snapshot artifacts 被跳过
run_planner_case "upload-skipped" "false" \
  '{"workflow_runs":[{"id":1,"event":"schedule"}]}' \
  "${upload_skipped_job}"

# 场景 7：较新的 snapshot 失败覆盖更早的成功记录
run_planner_case "snapshot-failure-overrides" "false" \
  '{"workflow_runs":[{"id":1,"event":"schedule"},{"id":2,"event":"schedule"}]}' \
  "${snapshot_fail_job}" "${complete_job}"

# 场景 8：较新的 windows-test 失败覆盖更早的成功记录
run_planner_case "windows-failure-overrides" "false" \
  '{"workflow_runs":[{"id":1,"event":"schedule"},{"id":2,"event":"schedule"}]}' \
  "${windows_fail_job}" "${complete_job}"

# 场景 9：较新的 windows-test 取消覆盖更早的成功记录
run_planner_case "windows-cancelled-overrides" "false" \
  '{"workflow_runs":[{"id":1,"event":"schedule"},{"id":2,"event":"schedule"}]}' \
  "${windows_cancel_job}" "${complete_job}"

# 3. 模拟 gh 验证 notifier 的新建与复用两条路径
run_notifier_case() {
  local case_name="$1"
  local existing_json="$2"
  local case_dir="${tmp_dir}/notify-${case_name}"
  mkdir -p "${case_dir}"
  printf '%s\n' "${existing_json}" > "${case_dir}/issues.json"
  : > "${case_dir}/calls.log"

  cat > "${case_dir}/run.sh" <<'EOF'
set -euo pipefail
gh() {
  if [[ "$1" == "issue" && "$2" == "list" ]]; then
    cat "${CASE_DIR}/issues.json"
  elif [[ "$1" == "issue" && ( "$2" == "create" || "$2" == "comment" ) ]]; then
    printf '%s\n' "$*" >> "${CASE_DIR}/calls.log"
  else
    echo "unexpected gh call: $*" >&2
    return 1
  fi
}
EOF
  cat "${tmp_dir}/notifier.sh" >> "${case_dir}/run.sh"

  CASE_DIR="${case_dir}" \
  GITHUB_SERVER_URL="https://github.com" \
  GITHUB_REPOSITORY="sparrow-agent/sparrow-agent" \
  GITHUB_RUN_ID="987654321" \
  GITHUB_SHA="0123456789abcdef0123456789abcdef01234567" \
  bash "${case_dir}/run.sh"

  cat "${case_dir}/calls.log"
}

create_log="$(run_notifier_case "create" '[]')"
echo "${create_log}" | grep -q '^issue create '
echo "${create_log}" | grep -Fq 'Nightly 回归/快照失败（main @ 0123456789ab）'
echo "${create_log}" | grep -Fq '0123456789abcdef0123456789abcdef01234567'
echo "${create_log}" | grep -Fq 'https://github.com/sparrow-agent/sparrow-agent/actions/runs/987654321'

comment_log="$(run_notifier_case "comment" '[{"number":42,"title":"Nightly 回归/快照失败（main @ 0123456789ab）"}]')"
echo "${comment_log}" | grep -q '^issue comment 42 '
if echo "${comment_log}" | grep -q '^issue create '; then
  echo "expected comment on existing issue #42 instead of create" >&2
  exit 1
fi

echo "check-nightly-plan_test.sh: all assertions passed"
