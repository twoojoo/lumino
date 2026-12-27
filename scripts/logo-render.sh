#!/usr/bin/env bash
# Renders the SVGs of the logo (packaging/logo-source*.svg) and of the wordmark
# (docs/img/wordmark) to transparent PNGs. Run it after editing them, then
# `make icons`. Needs a Chromium: ImageMagick draws these SVGs wrong.
#   CHROMIUM=/path/to/chromium scripts/logo-render.sh
set -euo pipefail
cd "$(dirname "$0")/.."
chromium=${CHROMIUM:-$(command -v chromium || command -v google-chrome || true)}
[ -n "$chromium" ] || { echo "set CHROMIUM to a Chromium or Chrome binary" >&2; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# render <svg> <width>: the height follows the viewBox
render() {
  local svg=$PWD/$1 w=$2 h
  h=$(sed -n 's/.*viewBox="[^ ]* [^ ]* \([^ ]*\) \([^"]*\)".*/\1 \2/p' "$svg" | awk -v w="$w" '{printf "%d", w*$2/$1 + .5}')
  echo "<body style='margin:0'><img style='display:block' width=$w height=$h src='file://$svg'>" > "$tmp/page.html"
  "$chromium" --headless --no-sandbox --user-data-dir="$tmp/profile" --allow-file-access-from-files --hide-scrollbars \
    --default-background-color=00000000 --window-size="$w,$h" --screenshot="${svg%.svg}.png" "file://$tmp/page.html" 2>/dev/null
}

render packaging/logo-source.svg 1024
render packaging/logo-source-small.svg 1024
for f in docs/img/wordmark/lumino-*.svg; do
  case $f in *symbol*) render "$f" 1024 ;; *) render "$f" 2400 ;; esac
done
