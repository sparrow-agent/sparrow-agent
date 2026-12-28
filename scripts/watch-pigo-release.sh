#!/usr/bin/env bash
# 监听上游 smallnest/pigo 的 GitHub Release，为新发布的版本在当前仓库创建移植分析 issue。
#
# 幂等与基线策略（不依赖外部存储，直接用 issue 正文里的隐藏标记去重）：
#   - 每个已建 issue 的正文带 <!-- pigo-release:<tag> -->，并打 pigo-release 标签。
#   - 定时运行：尚无已登记标记的首次运行只针对当前最新 release 建 issue（作为基线，不补刷历史版本）；
#     之后每次只处理 published_at 晚于已登记版本中最新 published_at 的 release（最多检查最近 50 个），
#     按发布时间从旧到新逐个建 issue，不再补建基线之前的历史版本。
#   - 手动指定 MANUAL_TAG 时：为指定 tag 补建 issue（已存在则跳过，可用于补漏或测试）。
#
# 环境变量:
#   UPSTREAM_REPO   上游仓库（默认 smallnest/pigo）
#   TARGET_REPO     目标仓库（默认当前 GITHUB_REPOSITORY 或 gh 当前仓库）
#   MANUAL_TAG      可选，手动指定只处理某个 tag
#   DRY_RUN         可选，为 true 时只打印将要创建的 issue，不创建标签或 issue
set -euo pipefail

upstream_repo="${UPSTREAM_REPO:-smallnest/pigo}"
target_repo="${TARGET_REPO:-${GITHUB_REPOSITORY:-}}"
manual_tag="${MANUAL_TAG:-}"
dry_run="${DRY_RUN:-false}"

label="pigo-release"
marker_prefix="<!-- pigo-release:"

target_args=()
if [ -n "${target_repo}" ]; then
  target_args=(--repo "${target_repo}")
fi

# 确保标签存在（已存在时忽略报错）；预演模式不做任何写操作。
if [ "${dry_run}" != "true" ]; then
  gh label create "${label}" "${target_args[@]}" \
    --color "1d76db" \
    --description "pigo 上游发布新版本后的移植跟踪" >/dev/null 2>&1 || true
fi

# 拉取上游最近的正式 release（排除 draft 与 prerelease），按发布时间升序排列。
releases_json=$(
  gh api "repos/${upstream_repo}/releases?per_page=50" \
    --jq '[.[] | select(.draft == false and .prerelease == false)] | sort_by(.published_at)'
)

# 读取本仓库已打标签的所有 issue（open + closed），提取已处理的 tag。
existing_bodies=$(gh issue list "${target_args[@]}" \
  --label "${label}" --state all --limit 1000 --json body --jq '.[].body')

is_seen() {
  local tag="$1"
  grep -qF "${marker_prefix}${tag} -->" <<<"${existing_bodies}"
}

create_issue_for_release() {
  local release_json="$1"
  local tag name url published_at notes title body
  tag=$(jq -r '.tag_name' <<<"${release_json}")
  name=$(jq -r '.name // ""' <<<"${release_json}")
  url=$(jq -r '.html_url' <<<"${release_json}")
  published_at=$(jq -r '.published_at' <<<"${release_json}")
  notes=$(jq -r '.body // ""' <<<"${release_json}")

  if [ -z "${notes}" ]; then
    notes="_（上游未填写 Release Notes，请点击上方链接查看详情）_"
  fi

  title="pigo 有更新（${tag}）：需分析是否移植相关功能"
  body=$(cat <<BODYEOF
${marker_prefix}${tag} -->

**pigo 有更新**：上游 [${upstream_repo}](https://github.com/${upstream_repo}) 发布了新版本 **${tag}**${name:+（${name}）}。

我们需要分析是否要把相关功能移植上来（到当前项目）。

- 版本：\`${tag}\`
- 发布时间：${published_at}
- Release 地址：${url}

## Release Notes

${notes}

---
> 本 issue 由 \`.github/workflows/watch-pigo-release.yml\` 自动创建。
BODYEOF
)

  if [ "${dry_run}" = "true" ]; then
    printf '[dry-run] 将创建 issue: %s\n%s\n---\n' "${title}" "${body}"
    return 0
  fi

  local issue_url
  issue_url=$(gh issue create "${target_args[@]}" \
    --title "${title}" \
    --label "${label}" \
    --body "${body}")
  printf '已创建 issue: %s -> %s\n' "${tag}" "${issue_url}"
  existing_bodies+=$'\n'"${marker_prefix}${tag} -->"
}

if [ -n "${manual_tag}" ]; then
  release=$(jq -c --arg tag "${manual_tag}" '.[] | select(.tag_name == $tag)' <<<"${releases_json}" | head -n 1)
  if [ -z "${release}" ]; then
    # 指定 tag 可能不在最近 50 个里，单独查一次。
    release=$(gh api "repos/${upstream_repo}/releases/tags/${manual_tag}" \
      --jq 'select(.draft == false and .prerelease == false)' || true)
  fi
  if [ -z "${release}" ]; then
    printf '未找到正式 release: %s/%s\n' "${upstream_repo}" "${manual_tag}" >&2
    exit 1
  fi
  if is_seen "${manual_tag}"; then
    printf 'issue 已存在，跳过 %s\n' "${manual_tag}"
    exit 0
  fi
  create_issue_for_release "${release}"
  exit 0
fi

count=$(jq 'length' <<<"${releases_json}")
if [ "${count}" -eq 0 ]; then
  printf '上游 %s 暂无正式 release\n' "${upstream_repo}"
  exit 0
fi

known_tags=$(sed -n 's/.*<!-- pigo-release:\([^[:space:]]*\) -->.*/\1/p' <<<"${existing_bodies}" | tr '\n' ' ')

if [ -z "${known_tags//[[:space:]]/}" ]; then
  # 首次运行：只处理最新一个版本，避免一次性刷出大量历史 issue。
  latest=$(jq -c '.[-1]' <<<"${releases_json}")
  tag=$(jq -r '.tag_name' <<<"${latest}")
  printf '首次运行，以最新 release %s 为基线\n' "${tag}"
  if ! is_seen "${tag}"; then
    create_issue_for_release "${latest}"
  fi
  exit 0
fi

# 时间边界：只处理发布时间晚于已登记版本中最新 published_at 的 release。
# 若已登记 tag 都不在最近 50 个列表里（边界不可得），退回到仅按已见 tag 去重。
created=0
while IFS= read -r release; do
  [ -z "${release}" ] && continue
  tag=$(jq -r '.tag_name' <<<"${release}")
  if is_seen "${tag}"; then
    continue
  fi
  create_issue_for_release "${release}"
  created=$((created + 1))
done < <(jq -c --arg known "${known_tags}" '
  ($known | split(" ") | map(select(. != ""))) as $tags
  | ([.[] | . as $r | select($tags | index($r.tag_name)) | .published_at] | max) as $max_known
  | .[] | select($max_known == null or .published_at > $max_known)
' <<<"${releases_json}")

printf '本次共新建 %d 个 issue\n' "${created}"
