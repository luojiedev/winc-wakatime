#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

BIN_NAME="winc-wakatime"
MODE="${1:-local}"

build_local() {
  mkdir -p .winc-bin
  local ext=""
  if [[ "$(go env GOOS)" == "windows" ]]; then
    ext=".exe"
  fi
  echo "Building local binary: .winc-bin/${BIN_NAME}${ext}"
  go build -trimpath -ldflags="-s -w" -o ".winc-bin/${BIN_NAME}${ext}" ./cmd/winc-wakatime
  echo "Done: .winc-bin/${BIN_NAME}${ext}"
}

build_release() {
  rm -rf dist
  mkdir -p dist

  local targets=(
    "darwin:arm64:macos-arm64:"
    "darwin:amd64:macos-x64:"
    "linux:arm64:linux-arm64:"
    "linux:amd64:linux-x64:"
    "windows:arm64:windows-arm64:.exe"
    "windows:amd64:windows-x64:.exe"
  )

  for entry in "${targets[@]}"; do
    IFS=":" read -r goos goarch winc_plat ext <<< "$entry"
    local stage="dist/stage-${winc_plat}"
    local zip_path="dist/${BIN_NAME}-${winc_plat}.zip"
    mkdir -p "$stage"
    echo "Cross-compiling ${goos}/${goarch} -> ${zip_path}"
    GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
      go build -trimpath -ldflags="-s -w" -o "${stage}/${BIN_NAME}${ext}" ./cmd/winc-wakatime
    (cd "$stage" && zip -q -r "../${BIN_NAME}-${winc_plat}.zip" "${BIN_NAME}${ext}")
    rm -rf "$stage"

    local size sha
    size="$(wc -c < "$zip_path" | tr -d ' ')"
    if command -v shasum >/dev/null 2>&1; then
      sha="$(shasum -a 256 "$zip_path" | awk '{print $1}')"
    else
      sha="$(sha256sum "$zip_path" | awk '{print $1}')"
    fi
    printf '  "%s": { "size": %s, "sha256": "%s" }\n' "$winc_plat" "$size" "$sha"
  done
}

case "$MODE" in
  local)
    build_local
    ;;
  --release|release)
    build_release
    ;;
  *)
    echo "Usage: $0 [local|--release]" >&2
    exit 1
    ;;
esac
