#!/usr/bin/env bash
# Social preview of the repository (docs/img/social-preview.png, 1280x640),
# from the logo and the console screenshot of the website. Needs ImageMagick
# and the DejaVu fonts.
set -euo pipefail
cd "$(dirname "$0")/.."
magick -size 1280x640 xc:'#0b0e14' \
  \( internal/site/static/img/console.webp -resize 1000x -bordercolor '#2a2f3a' -border 1 \) -geometry +560+90 -composite \
  \( packaging/icons/lumino-256.png -resize 104x104 \) -geometry +56+84 -composite \
  -font DejaVu-Sans-Bold -fill '#ffffff' -pointsize 64 -annotate +56+276 'Lumino DB' \
  -font DejaVu-Sans -fill '#e6b450' -pointsize 29 -annotate +56+336 'Native database IDE' \
  -fill '#bfbdb6' -pointsize 24 -interline-spacing 10 \
  -annotate +56+398 'No Electron, no JVM.\nPostgreSQL, MySQL, SQLite,\nSQL Server, Oracle, MongoDB,\nClickHouse, Cassandra & more' \
  -fill '#8a919e' -pointsize 20 -annotate +56+584 'Open source · Linux · Windows · macOS' \
  -strip -define png:compression-level=9 docs/img/social-preview.png
