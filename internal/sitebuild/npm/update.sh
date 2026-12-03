#!/usr/bin/env bash
# Regenerates vendor.tar.gz from package.json + package-lock.json.
#
# Run it after changing a pinned version (edit package.json, then
# `npm install --package-lock-only`). Needs node, npm and GNU tar; the archive is
# byte-reproducible (sorted entries, fixed mtime and owner, gzip -n).
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

cp "$here/package.json" "$here/package-lock.json" "$work/"
(cd "$work" && npm ci --no-audit --no-fund --ignore-scripts --silent)
node "$here/collect.mjs" "$work" "$here/../ui" >"$work/files.txt"

# Mermaid is prebuilt into one classic script: every .mmd deploy ships the same
# bytes, and the Go build only copies it.
mkdir -p "$work/dropway"
cp "$here/mermaid-entry.js" "$work/"
(cd "$work" && node_modules/.bin/esbuild mermaid-entry.js --bundle --minify \
  --format=iife --platform=browser --target=es2020 --legal-comments=eof \
  --define:process.env.NODE_ENV='"production"' --log-level=warning \
  --outfile=dropway/mermaid.js)
echo "dropway/mermaid.js" >>"$work/files.txt"

tar --sort=name --mtime='@0' --owner=0 --group=0 --numeric-owner --mode='a+r,u+w,go-w' \
  -C "$work" -cf - -T "$work/files.txt" | gzip -9n >"$here/vendor.tar.gz"

echo "wrote $here/vendor.tar.gz ($(wc -l <"$work/files.txt") files, $(wc -c <"$here/vendor.tar.gz") bytes)"
