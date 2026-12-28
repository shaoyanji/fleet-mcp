#!/usr/bin/env bash
# Vendor the root package of a tf2mcp checkout into internal/tf2mcp.
# Usage: scripts/sync-tf2mcp.sh /path/to/tf2mcp
# Copies *.go except tests, prepends a "vendored" header, and records the
# source commit in internal/tf2mcp/VENDORED. Nothing else is rewritten.
# fleet-mcp vendors instead of requiring the module because flake.nix sets
# vendorHash = null (no module dependencies allowed).
set -euo pipefail

src="${1:?usage: $0 /path/to/tf2mcp}"
cd "$(dirname "$0")/.."
dest=internal/tf2mcp

if [ -n "$(git -C "$src" status --porcelain)" ]; then
  echo "refusing to vendor: $src has uncommitted changes" >&2
  exit 1
fi
sha=$(git -C "$src" rev-parse HEAD)
date=$(git -C "$src" log -1 --format=%cI HEAD)

mkdir -p "$dest"
find "$dest" -maxdepth 1 -name '*.go' -delete
for f in "$src"/*.go; do
  case "$f" in *_test.go) continue ;; esac
  {
    printf '// Code vendored from tf2mcp %s by scripts/sync-tf2mcp.sh. DO NOT EDIT; re-run the script.\n\n' "$sha"
    cat "$f"
  } >"$dest/$(basename "$f")"
done
cp "$src/LICENSE" "$dest/LICENSE"
cat >"$dest/VENDORED" <<EOF
source: tf2mcp (root package only; no cmd/, tests, testdata or docs)
commit: $sha
commit_date: $date
synced_by: scripts/sync-tf2mcp.sh
EOF
gofmt -l "$dest"
echo "vendored tf2mcp $sha into $dest"
