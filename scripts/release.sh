#!/usr/bin/env bash
# 发版脚本：版本递增 -> 档位核对 -> CHANGELOG 自动生成 -> 提交 -> 附注标签。
# 用法:
#   scripts/release.sh patch|minor|major   执行发版（由 make tag 调用，门禁已前置）
#   scripts/release.sh --draft             仅预览自动生成的 CHANGELOG 草稿，不做任何修改
#
# 档位核对与 CHANGELOG 均基于 conventional commits：
#   feat -> Added（要求至少 MINOR）；fix -> Fixed；perf/docs/revert -> Changed；
#   subject 带 "!" 或 body 含 BREAKING CHANGE -> 要求 MAJOR；
#   chore/ci/style/test/refactor/build 不进 CHANGELOG。
# 标签不自动推送，人工确认后执行: git push gtkit main <版本号>
set -euo pipefail

cd "$(dirname "$0")/.."

current=$(grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' version.go | head -n1)
[ -n "$current" ] || { echo "version.go 中未找到版本号"; exit 1; }

# 提交范围：上个已发布版本到 HEAD；version.go 的版本无对应标签时取全部历史
if git rev-parse -q --verify "refs/tags/$current" >/dev/null; then
	range="$current..HEAD"
else
	range="HEAD"
fi

subjects() { git log "$range" --no-merges --format='%s'; }

# 剥掉 conventional commit 前缀，输出 "- 标题" 条目
entries() { # $1: 类型正则，如 feat 或 fix 或 perf|docs|revert
	subjects | grep -E "^($1)(\([^)]*\))?!?: " | sed -E 's/^[a-z]+(\([^)]*\))?!?: */- /' || true
}

draft_section() { # $1: 版本号  $2: 日期
	echo "## [$1] - $2"
	local added fixed changed
	added=$(entries 'feat')
	fixed=$(entries 'fix')
	changed=$(entries 'perf|docs|revert')
	[ -n "$added" ] && printf '\n### Added\n\n%s\n' "$added"
	[ -n "$changed" ] && printf '\n### Changed\n\n%s\n' "$changed"
	[ -n "$fixed" ] && printf '\n### Fixed\n\n%s\n' "$fixed"
	if [ -z "$added$fixed$changed" ]; then
		printf '\n### Changed\n\n- 内部维护性更新，无面向调用方的变更\n'
	fi
}

if [ "${1:-}" = "--draft" ]; then
	draft_section "<下个版本>" "$(date +%Y-%m-%d)"
	exit 0
fi

BUMP="${1:-patch}"
maj=$(echo "${current#v}" | cut -d. -f1)
min=$(echo "${current#v}" | cut -d. -f2)
pat=$(echo "${current#v}" | cut -d. -f3)
case "$BUMP" in
	major) new="v$((maj + 1)).0.0" ;;
	minor) new="v$maj.$((min + 1)).0" ;;
	patch) new="v$maj.$min.$((pat + 1))" ;;
	*) echo "档位必须是 major、minor 或 patch，当前: $BUMP"; exit 1 ;;
esac

git rev-parse -q --verify "refs/tags/$new" >/dev/null && {
	echo "标签 $new 已存在，请检查 version.go 与已发布标签是否脱节"; exit 1; }

# SemVer 档位核对（基于提交类型，不依赖 CHANGELOG）
breaking=$(git log "$range" --no-merges --format='%s%n%b' \
	| grep -cE '^[a-z]+(\([^)]*\))?!: |^BREAKING CHANGE' || true)
feats=$(subjects | grep -cE '^feat(\([^)]*\))?!?: ' || true)
if [ "$breaking" -gt 0 ] && [ "$BUMP" != "major" ]; then
	echo "范围 $range 内含破坏性变更提交，按 SemVer 必须发 MAJOR：make tag BUMP=major"; exit 1
fi
if [ "$feats" -gt 0 ] && [ "$BUMP" = "patch" ]; then
	echo "范围 $range 内含 feat 提交，按 SemVer 至少发 MINOR：make tag BUMP=minor"; exit 1
fi

today=$(date +%Y-%m-%d)
echo "Bump($BUMP): $current -> $new"

# CHANGELOG：目标版本区段已存在（人工写好）则跳过生成，否则按提交自动生成并插入顶部
if grep -q "^## \[$new\]" CHANGELOG.md; then
	echo "CHANGELOG 已有 [$new] 区段，跳过自动生成"
else
	section=$(mktemp)
	draft_section "$new" "$today" >"$section"
	echo >>"$section"
	lineno=$(grep -n '^## \[' CHANGELOG.md | head -1 | cut -d: -f1)
	if [ -z "$lineno" ]; then
		cat "$section" >>CHANGELOG.md
	else
		{ head -n $((lineno - 1)) CHANGELOG.md; cat "$section"; tail -n +"$lineno" CHANGELOG.md; } >CHANGELOG.md.tmp
		mv CHANGELOG.md.tmp CHANGELOG.md
	fi
	rm -f "$section"
	echo "已自动生成 CHANGELOG [$new] 区段"
fi

sed -E -i.bak 's/(const Version = ")([^"]+)(")/\1'"$new"'\3/' version.go && rm -f version.go.bak

# 附注标签 message：版本号 + 本版本 CHANGELOG 区段内容
tagmsg=$(mktemp)
{
	echo "版本 $new"
	echo
	awk -v ver="$new" '$0 ~ "^## \\[" ver "\\]" {f=1; next} /^## \[/ {f=0} f' CHANGELOG.md
} >"$tagmsg"

git add version.go CHANGELOG.md
git commit -m "chore(release): $new"
git tag -a "$new" -F "$tagmsg"
rm -f "$tagmsg"
echo "✅ 已提交发布变更并创建附注标签 $new（未推送，请人工执行: git push gtkit main $new）"
