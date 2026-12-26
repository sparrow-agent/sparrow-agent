#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "${script_dir}/.." && pwd)"
extractor="${script_dir}/extract-release-notes.sh"

tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/extract-release-notes-test.XXXXXX")"
trap 'rm -rf "${tmp_dir}"' EXIT

# 1. 从仓库 CHANGELOG.md 提取 v0.1.1 并验证相对链接改写与 Full Changelog
out_v011="$(PREV_TAG=v0.1.0 GITHUB_REPOSITORY=sparrow-agent/sparrow-agent bash "${extractor}" v0.1.1 "${repo_root}/CHANGELOG.md")"
echo "${out_v011}" | grep -q "https://github.com/sparrow-agent/sparrow-agent/blob/v0.1.1/docs/faq.md"
echo "${out_v011}" | grep -q "\*\*Full Changelog\*\*: https://github.com/sparrow-agent/sparrow-agent/compare/v0.1.0...v0.1.1"
! echo "${out_v011}" | grep -q "## v0.1.0"

# 2. 从仓库 CHANGELOG.md 提取 v0.1.0（无 PREV_TAG）
out_v010="$(PREV_TAG= GITHUB_REPOSITORY=sparrow-agent/sparrow-agent bash "${extractor}" v0.1.0 "${repo_root}/CHANGELOG.md")"
echo "${out_v010}" | grep -q "Stage 0"
! echo "${out_v010}" | grep -q "Full Changelog"

# 3. 验证绝对链接、锚点与自定义相对路径处理
cat >"${tmp_dir}/CHANGELOG.md" <<'EOF'
# Changelog

## v0.2.0 - 2026-12-20

- 查看 [FAQ](./docs/faq.md) 与 [外链](https://example.com/a) 和 [锚点](#top)。
- [配置](.goreleaser.yaml) 与 [CI](././.github/workflows/ci.yml) 和 [隐藏文件](./.env.example)。
EOF

out_v020="$(PREV_TAG= GITHUB_REPOSITORY=acme/demo bash "${extractor}" v0.2.0 "${tmp_dir}/CHANGELOG.md")"
echo "${out_v020}" | grep -q "https://github.com/acme/demo/blob/v0.2.0/docs/faq.md"
echo "${out_v020}" | grep -q "https://example.com/a"
echo "${out_v020}" | grep -q "(#top)"

for target in .goreleaser.yaml .github/workflows/ci.yml .env.example; do
  grep -Fq "](https://github.com/acme/demo/blob/v0.2.0/${target})" <<<"${out_v020}"
done

# 4. 缺失 tag 时应返回非 0 退出码
if bash "${extractor}" v9.9.9 "${repo_root}/CHANGELOG.md" >/dev/null 2>&1; then
  echo "expected failure for missing tag v9.9.9" >&2
  exit 1
fi

echo "extract-release-notes_test.sh: all assertions passed"
