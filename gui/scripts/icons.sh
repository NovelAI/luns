#!/bin/sh
# Regenerates the app icons from resources/icons/icon.svg (the Crescent Prompt design).
# Needs rsvg-convert (librsvg) and, for the macOS .icns, iconutil (macOS only).
#   resources/icons/icon.icns       macOS app icon
#   resources/icons/png/NxN.png     Linux icon sizes (no plate shadow)
#   public/favicon.svg              window favicon
set -eu
cd "$(dirname "$0")/.."
src=resources/icons/icon.svg
out=resources/icons
# The Linux and favicon variant drops the plate shadow group, which is drawn for the macOS Dock.
python3 - "$src" "$out/icon-linux.svg" <<'PY'
import re, sys
s = open(sys.argv[1]).read()
s = re.sub(r'<g id="plate-shadow".*?</g>', '', s, count=1, flags=re.S)
open(sys.argv[2], "w").write(s)
PY
mkdir -p "$out/png"
for n in 16 24 32 48 64 128 256 512 1024; do
  rsvg-convert -w "$n" -h "$n" "$out/icon-linux.svg" -o "$out/png/${n}x${n}.png"
done
cp "$out/icon-linux.svg" public/favicon.svg
if command -v iconutil >/dev/null 2>&1; then
  set_dir=$(mktemp -d)/icon.iconset
  mkdir -p "$set_dir"
  for n in 16 32 128 256 512; do
    rsvg-convert -w "$n" -h "$n" "$src" -o "$set_dir/icon_${n}x${n}.png"
    rsvg-convert -w $((n * 2)) -h $((n * 2)) "$src" -o "$set_dir/icon_${n}x${n}@2x.png"
  done
  iconutil -c icns "$set_dir" -o "$out/icon.icns"
  rm -rfv "$(dirname "$set_dir")" >/dev/null
fi
