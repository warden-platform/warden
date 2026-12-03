#!/usr/bin/env bash
# 将指定版本 tag 与 GitHub Release 同步到 Gitee（tag + 发行版）。
# 供 .github/workflows/publish.yml 与 sync-gitee.yml 复用；只做普通 push，绝不 force。
#
# 用法：
#   VERSION=v0.4.4 GITEE_USERNAME=... GITEE_TOKEN=... \
#     GITHUB_REPOSITORY=warden-platform/warden GH_TOKEN=... \
#     scripts/publish-gitee-release.sh
#
# 依赖：git、gh、curl、jq、base64。
set -euo pipefail

VERSION="${VERSION:-${1:-}}"
case "$VERSION" in
  v[0-9]*) ;;
  *) echo "无效 VERSION: $VERSION" >&2; exit 2 ;;
esac

GITEE_BASE_URL="${GITEE_BASE_URL:-https://gitee.com}"
GITEE_REPO="${GITEE_REPO:-warden-platform/warden}"
GITEE_USERNAME="${GITEE_USERNAME:-}"
GITEE_TOKEN="${GITEE_TOKEN:-}"
GITHUB_REPOSITORY="${GITHUB_REPOSITORY:-}"

if [ -z "$GITEE_USERNAME" ] || [ -z "$GITEE_TOKEN" ]; then
  echo "缺少 GITEE_USERNAME / GITEE_TOKEN" >&2
  exit 2
fi
if [ -z "$GITHUB_REPOSITORY" ]; then
  echo "缺少 GITHUB_REPOSITORY" >&2
  exit 2
fi

cd "$(git rev-parse --show-toplevel)"

if ! git rev-parse --verify --quiet "refs/tags/$VERSION" >/dev/null; then
  git fetch --quiet --tags origin
fi
if ! git rev-parse --verify --quiet "refs/tags/$VERSION" >/dev/null; then
  echo "本地找不到 tag $VERSION" >&2
  exit 2
fi
TARGET_SHA="$(git rev-list -n1 "$VERSION")"

gitee_url="$GITEE_BASE_URL/$GITEE_REPO.git"
api="$GITEE_BASE_URL/api/v5/repos/$GITEE_REPO"
auth="$(printf '%s:%s' "$GITEE_USERNAME" "$GITEE_TOKEN" | base64 -w0)"
git_auth=(-c "http.extraHeader=Authorization: Basic $auth")

remote_obj="$(git "${git_auth[@]}" ls-remote "$gitee_url" "refs/tags/$VERSION" | awk '{print $1}' | head -1)"
if [ -z "$remote_obj" ]; then
  echo "推送 tag $VERSION 到 Gitee"
  if ! tag_out="$(git "${git_auth[@]}" push "$gitee_url" "refs/tags/$VERSION" 2>&1)"; then
    printf '%s\n' "$tag_out" >&2
    echo "推送 tag $VERSION 到 Gitee 失败（不 force）" >&2
    exit 1
  fi
  printf '%s\n' "$tag_out"
else
  echo "Gitee tag $VERSION 已存在，跳过推送"
fi

# Gitee 对不存在的发行版返回 200 + null，必须按响应体判断。
existing_id="$(curl -sS -H "Authorization: token $GITEE_TOKEN" "$api/releases/tags/$VERSION" | jq -r '.id // empty')"
if [ -n "$existing_id" ]; then
  echo "Gitee 发行版 ${VERSION} 已存在（id=${existing_id}），跳过"
  exit 0
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

if ! gh release view "$VERSION" --repo "$GITHUB_REPOSITORY" \
    --json tagName,name,body,isPrerelease > "$tmp/gh-release.json"; then
  echo "GitHub Release $VERSION 不存在，无法同步 Gitee 发行版" >&2
  exit 1
fi
jq --arg target "$TARGET_SHA" \
  '{tag_name: .tagName, name: .name, body: .body, target_commitish: $target, prerelease: .isPrerelease}' \
  "$tmp/gh-release.json" > "$tmp/gitee-release.json"

if ! curl -fsS -X POST \
    -H "Authorization: token $GITEE_TOKEN" \
    -H 'Content-Type: application/json' \
    --data @"$tmp/gitee-release.json" \
    "$api/releases" > "$tmp/gitee-response.json"; then
  echo "创建 Gitee 发行版 $VERSION 失败" >&2
  exit 1
fi
jq -r '"Gitee 发行版已创建: \(.tag_name) \(.html_url // "")"' "$tmp/gitee-response.json"
