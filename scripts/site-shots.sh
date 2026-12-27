#!/usr/bin/env bash
# Screenshots of the website: rendered headless at 2x by the TestUISite*
# tests (SQLite, and the disposable MongoDB, Redis and NATS of scripts/dbs), then cropped and
# converted to WebP in internal/site/static/img. Also the animation of the
# README and the social preview of the repository (docs/img; GitHub takes the
# latter only by hand: Settings → Social preview). Needs ImageMagick and ffmpeg.
#   site-shots.sh <go build tags>
set -euo pipefail
cd "$(dirname "$0")/.."
raw=$PWD/.dev/site-shots
out=internal/site/static/img
mkdir -p "$raw"

./scripts/dbs/dbs.sh up mongo redis nats
LUMINO_SITE_SHOTS=$raw LUMINO_REQUIRE_DBS=1 go test -tags "$1" -count=1 -run 'TestUISite' ./internal/ui/

# webp <source> <name> [magick options]
webp() {
  local src=$1 name=$2
  shift 2
  magick "$raw/$src.png" "$@" +repage -strip -define webp:method=6 -quality 88 "$out/$name.webp"
}

# whole window: 2x, and 1x for small screens
webp light light
webp stream stream
webp jetstream jetstream
webp kv-history kv-history
for s in console table review keys; do
  webp "$s" "$s"
  webp "$s" "$s-1x" -resize 50%
done
# details for the feature sections, at the same scale (pixels at 2x)
webp completion completion-detail -crop 1040x560+542+82
webp review review-detail -crop 1716x520+262+142
webp protected protected-detail -crop 914x590+662+142
webp pipeline pipeline-detail -crop 2340x1240+540+80
# link previews (og:image) don't all read WebP
magick "$raw/console.png" -resize 50% -strip -define png:compression-level=9 "$out/console.png"

# README animation
docs=docs/img
mkdir -p "$docs"
ffmpeg -v error -y -f concat -i "$raw/demo.txt" -fps_mode vfr \
  -vf "split[a][b];[a]palettegen=max_colors=128:stats_mode=full[p];[b][p]paletteuse=dither=none:diff_mode=rectangle" \
  "$docs/demo.gif"
./scripts/social-preview.sh
