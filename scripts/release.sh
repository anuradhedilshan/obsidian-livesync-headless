#!/usr/bin/env bash
set -euo pipefail

VERSION="${1:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo none)"
DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
OUT_DIR="dist/${VERSION}"

rm -rf "${OUT_DIR}"
mkdir -p "${OUT_DIR}"

LDFLAGS="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}"

TARGETS=(
  "linux/amd64"
  "linux/arm64"
  "darwin/amd64"
  "darwin/arm64"
  "windows/amd64"
)

for target in "${TARGETS[@]}"; do
  GOOS="${target%/*}"
  GOARCH="${target#*/}"
  PKG_NAME="obsidian-headless-syncer_${VERSION}_${GOOS}_${GOARCH}"
  STAGE_DIR="${OUT_DIR}/${PKG_NAME}"
  BIN_NAME="obsidian-headless-syncer"
  if [ "${GOOS}" = "windows" ]; then
    BIN_NAME="obsidian-headless-syncer.exe"
  fi

  mkdir -p "${STAGE_DIR}"
  echo "Building ${GOOS}/${GOARCH}..."
  CGO_ENABLED=0 GOOS="${GOOS}" GOARCH="${GOARCH}" \
    go build -trimpath -ldflags="${LDFLAGS}" -o "${STAGE_DIR}/${BIN_NAME}" ./cmd/obsidian-headless-syncer

  cp README.md "${STAGE_DIR}/"
  cp -r docs deploy "${STAGE_DIR}/"

  if [ "${GOOS}" = "windows" ]; then
    (cd "${OUT_DIR}" && zip -qr "${PKG_NAME}.zip" "${PKG_NAME}")
  else
    (cd "${OUT_DIR}" && tar -czf "${PKG_NAME}.tar.gz" "${PKG_NAME}")
  fi
  rm -rf "${STAGE_DIR}"
done

(cd "${OUT_DIR}" && sha256sum *.tar.gz *.zip > checksums.txt)
echo "Release artifacts created in ${OUT_DIR}/:"
ls -lh "${OUT_DIR}"
