#!/bin/sh
# Runs the safe-mode Playwright test against the app inside a built package: a macOS .dmg
# (mounted read-only), a macOS .zip (extracted), or a Linux AppImage (run through
# APPIMAGE_EXTRACT_AND_RUN, so FUSE is not needed). Under Linux without a display the
# test runs under xvfb-run.
#
# Usage: sh scripts/test-package.sh <package>...
set -eu

gui=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
mnt=""
cleanup() {
  if [ -n "$mnt" ]; then hdiutil detach -quiet "$mnt" || true; fi
  rm -rf "$tmp"
}
trap cleanup EXIT

run_test() {
  echo "safe-mode test against $1"
  cd "$gui"
  if [ "$(uname -s)" = Linux ] && [ -z "${DISPLAY:-}" ]; then
    LUNS_E2E_APP="$1" xvfb-run -a npx playwright test -g "safe mode"
  else
    LUNS_E2E_APP="$1" npx playwright test -g "safe mode"
  fi
}

for pkg in "$@"; do
  pkg=$(cd "$(dirname "$pkg")" && pwd)/$(basename "$pkg")
  case "$pkg" in
    *.dmg)
      mnt="$tmp/mnt"
      mkdir -p "$mnt"
      hdiutil attach -quiet -nobrowse -readonly -mountpoint "$mnt" "$pkg"
      run_test "$mnt/luns.app/Contents/MacOS/luns"
      hdiutil detach -quiet "$mnt"
      mnt=""
      ;;
    *.zip)
      rm -rf "$tmp/zip"
      ditto -x -k "$pkg" "$tmp/zip"
      run_test "$tmp/zip/luns.app/Contents/MacOS/luns"
      ;;
    *.AppImage)
      export APPIMAGE_EXTRACT_AND_RUN=1
      run_test "$pkg"
      ;;
    *)
      echo "unknown package type: $pkg" >&2
      exit 1
      ;;
  esac
done
