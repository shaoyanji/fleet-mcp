#!/usr/bin/env bash
# Sanitization gate for the public fleet-mcp repository.
# Fails if personal data or fleet-private identifiers reappear in code, docs,
# skills or the README. go.mod / go.sum are excluded (the module path is public).
set -euo pipefail

cd "$(dirname "$0")/.."

bad=0
patterns=(
  '\.ts\.net'
  'bountystash'
  'cloudforest'
  '192\.168\.3\.'
  '100\.97\.61\.'
  'devji'
  'tipico-'
  'halibel'
  'mataroa'
  '\b(frieren|burgernas|eisen|delphi)\b'
  '\b(freebuff|devin-local|lumi-devin|vera-free-pi)\b'
  '\b(clanker|hoody-twin|nl-ams04)\b'
)

files=()
while IFS= read -r -d '' f; do
  files+=("$f")
done < <(find . -path ./.git -prune -o -type f \( \
  -name '*.go' -o -path './skills/*' -o -path './docs/*' -o -name 'README.md' \) \
  ! -name 'go.mod' ! -name 'go.sum' ! -name 'check-sanitize.sh' -print0)

for pat in "${patterns[@]}"; do
  if hits=$(grep -nEi -- "$pat" "${files[@]}" 2>/dev/null); then
    echo "SANITIZE_FAIL: banned pattern '$pat':" >&2
    echo "$hits" | head -20 >&2
    bad=1
  fi
done

# Personal-email regex; example domains are allowed for docs.
while IFS= read -r line; do
  [ -z "$line" ] && continue
  addr=$(printf '%s' "$line" | grep -oE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}' | head -1 || true)
  [ -z "$addr" ] && continue
  case "$(printf '%s' "$addr" | tr '[:upper:]' '[:lower:]')" in
    *@example.com|*@example.invalid|*@example.*) ;;
    *)
      echo "SANITIZE_FAIL: personal email-like string in: $line" >&2
      bad=1
      ;;
  esac
done < <(grep -nE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}' "${files[@]}" 2>/dev/null || true)

if [ "$bad" -ne 0 ]; then
  exit 1
fi
echo "SANITIZE_OK: ${#files[@]} files clean"
