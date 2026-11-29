#!/bin/sh
# Build the web dashboard from the pinned upstream AstrBot frontend plus the
# Go-only patches in dashboard-patches/.
#
# This is meant to run in CI (or another machine with node/pnpm); do NOT run it
# on the bot host, where pnpm builds are very slow. It replaces
# internal/dashboard/web/dist, which Go then embeds via //go:embed.
#
# Usage:
#   scripts/dashboard/build.sh
#
# Env overrides:
#   DASHBOARD_UPSTREAM_DIR  Use a local upstream dashboard checkout (skips download).
#   DASHBOARD_UPSTREAM_REPO Override repo (default from dashboard-patches/UPSTREAM).
#   DASHBOARD_UPSTREAM_REF  Override tag/ref (default from dashboard-patches/UPSTREAM).
#   GITHUB_PROXY            Optional proxy prefix, e.g. https://ghproxy.example/
#   DASHBOARD_SKIP_BUILD=1  Only materialize upstream + apply patches (screening).
set -eu

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
upstream_file="$repo_root/dashboard-patches/UPSTREAM"
patch_dir="$repo_root/dashboard-patches"

repo=$(sed -n 's/^repo=//p' "$upstream_file" | head -n1)
ref=$(sed -n 's/^ref=//p' "$upstream_file" | head -n1)
[ -n "${DASHBOARD_UPSTREAM_REPO:-}" ] && repo="$DASHBOARD_UPSTREAM_REPO"
[ -n "${DASHBOARD_UPSTREAM_REF:-}" ] && ref="$DASHBOARD_UPSTREAM_REF"
: "${repo:?missing repo in dashboard-patches/UPSTREAM}"
: "${ref:?missing ref in dashboard-patches/UPSTREAM}"

# Keep the upstream frontend and the reported AstrBot version in lockstep.
# CI also overrides internal/version.PythonVersion via -ldflags from this ref;
# this guard catches local drift when bumping UPSTREAM.
up_ver=$(printf '%s' "$ref" | sed 's/^v//')
case "$up_ver" in
[0-9]*)
	src_ver=$(sed -n 's/^var PythonVersion = "\(.*\)"/\1/p' "$repo_root/internal/version/version.go")
	if [ -n "$src_ver" ] && [ "$src_ver" != "$up_ver" ]; then
		echo "version mismatch: dashboard-patches/UPSTREAM ref=v$up_ver but internal/version.PythonVersion=$src_ver" >&2
		echo "bump internal/version/version.go when changing the upstream frontend" >&2
		exit 1
	fi
	;;
esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM

src=""
if [ -n "${DASHBOARD_UPSTREAM_DIR:-}" ]; then
	src="$DASHBOARD_UPSTREAM_DIR"
	if [ ! -d "$src" ]; then
		echo "DASHBOARD_UPSTREAM_DIR is not a directory: $src" >&2
		exit 1
	fi
else
	tarball="$work/upstream.tar.gz"
	url="${GITHUB_PROXY:-}https://github.com/$repo/archive/refs/tags/$ref.tar.gz"
	if [ -n "${DASHBOARD_UPSTREAM_URL:-}" ]; then
		url="$DASHBOARD_UPSTREAM_URL"
	fi
	echo "Downloading upstream dashboard: $repo@$ref"
	echo "  $url"
	curl -fsSL --retry 5 --retry-delay 3 "$url" -o "$tarball"
	mkdir -p "$work/upstream"
	tar -xzf "$tarball" -C "$work/upstream"
	top=$(find "$work/upstream" -mindepth 1 -maxdepth 1 -type d | head -n1)
	if [ -z "$top" ] || [ ! -d "$top/dashboard" ]; then
		echo "upstream archive has no dashboard/ directory" >&2
		exit 1
	fi
	src="$top/dashboard"
fi

echo "Materializing upstream dashboard from $src"
cp -a "$src" "$work/dashboard"

echo "Applying Go patches from $patch_dir"
applied=0
for p in "$patch_dir"/*.patch; do
	[ -e "$p" ] || continue
	echo "  - $(basename "$p")"
	if git -C "$work/dashboard" apply --whitespace=nowarn "$p" 2>/dev/null; then
		:
	elif (cd "$work/dashboard" && patch -p1 --forward <"$p"); then
		:
	else
		echo "failed to apply $p" >&2
		exit 1
	fi
	applied=$((applied + 1))
done
echo "Applied $applied patch file(s)"

i18n_overlay="$repo_root/dashboard-patches/i18n-go-keys.json"
if [ -f "$i18n_overlay" ]; then
	if command -v python3 >/dev/null 2>&1; then
		echo "Merging Go-only i18n keys"
		python3 "$repo_root/scripts/dashboard/apply-i18n.py" "$work/dashboard" "$i18n_overlay"
	else
		echo "python3 not found; skipping Go-only i18n merge" >&2
	fi
fi

if [ "${DASHBOARD_SKIP_BUILD:-0}" = "1" ]; then
	out="${DASHBOARD_WORK_OUT:-$repo_root/.dashboard-work}"
	rm -rf "$out"
	cp -a "$work/dashboard" "$out"
	echo "DASHBOARD_SKIP_BUILD=1: patched tree copied to $out"
	exit 0
fi

cd "$work/dashboard"
corepack enable >/dev/null 2>&1 || true
# Upstream uses pnpm-workspace.yaml (overrides/allowBuilds, no packages field);
# pnpm 9 rejects that, so use the same major the upstream project uses.
# Override with PNPM_VERSION if needed.
COREPACK_ENABLE_DOWNLOAD_PROMPT=0 corepack prepare "pnpm@${PNPM_VERSION:-11}" --activate >/dev/null 2>&1 || true
COREPACK_ENABLE_DOWNLOAD_PROMPT=0 pnpm --version || true
# Patches may change package.json scripts/overrides, so allow lockfile drift.
COREPACK_ENABLE_DOWNLOAD_PROMPT=0 pnpm install --no-frozen-lockfile
COREPACK_ENABLE_DOWNLOAD_PROMPT=0 pnpm build

dist="$repo_root/internal/dashboard/web/dist"
echo "Syncing dist to $dist"
rm -rf "$dist"
mkdir -p "$(dirname "$dist")"
cp -a "$work/dashboard/dist" "$dist"
echo "Dashboard build complete."
