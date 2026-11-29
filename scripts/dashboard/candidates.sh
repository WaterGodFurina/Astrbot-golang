#!/bin/sh
# Generate per-file candidate patches (upstream -> reference dashboard) so the
# Go-only differences can be screened manually into dashboard-patches/.
#
# Only files that exist in the reference dashboard are emitted; upstream-only
# files (tests/scripts) are intentionally skipped because the official base
# already provides them.
#
# Usage:
#   scripts/dashboard/candidates.sh <upstream-dashboard> [reference-dashboard] [out-dir]
#
# Defaults: reference = ./dashboard, out = ./.dashboard-candidates
set -eu

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
base=${1:?usage: candidates.sh <upstream-dashboard> [reference-dashboard] [out-dir]}
ref=${2:-$repo_root/dashboard}
out=${3:-$repo_root/.dashboard-candidates}

[ -d "$base" ] || { echo "upstream dir not found: $base" >&2; exit 1; }
[ -d "$ref" ] || { echo "reference dir not found: $ref" >&2; exit 1; }

rm -rf "$out"
mkdir -p "$out"

emit() {
	# $1 = relative path, $2 = 0 if new in reference else 1
	rel=$1
	name=$(printf '%s' "$rel" | tr '/' '__')
	dest="$out/$name.patch"
	if [ "$2" = "0" ]; then
		diff -uN --label "a/$rel" --label "b/$rel" /dev/null "$ref/$rel" >"$dest" 2>/dev/null || true
	else
		diff -u --label "a/$rel" --label "b/$rel" "$base/$rel" "$ref/$rel" >"$dest" 2>/dev/null || true
	fi
	[ -s "$dest" ] || rm -f "$dest"
}

diff -rq --exclude=node_modules --exclude=dist --exclude=__pycache__ "$base" "$ref" 2>/dev/null |
while IFS= read -r line; do
	case "$line" in
	"Files "*)
		a=${line#Files }
		a=${a%% and *}
		rel=${a#"$base"/}
		[ -f "$ref/$rel" ] && emit "$rel" 1
		;;
	"Only in $ref"*)
		d=${line#Only in }
		d=${d%: *}
		leaf=${line##*: }
		rel=${d#"$ref"/}/$leaf
		if [ -f "$ref/$rel" ]; then
			emit "$rel" 0
		elif [ -d "$ref/$rel" ]; then
			# whole directory is Go-only: emit one patch per file
			(cd "$ref" && find "$rel" -type f) | while IFS= read -r f; do
				emit "$f" 0
			done
		fi
		;;
	esac
done

count=$(find "$out" -name '*.patch' | wc -l | tr -d ' ')
echo "Generated $count candidate patch(es) in $out"
