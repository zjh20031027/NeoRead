#!/usr/bin/env bash
# 准备 NeoRead fnOS / Docker 构建上下文（bundle/）。
#
# 用法：
#   bash deploy/fnos/build-bundle.sh [输出目录，默认 deploy/fnos/bundle]
#
# 可选环境变量：
#   DOCKER_CMD="sudo docker"        Docker 命令（fnOS 等需要 sudo 的环境）
#   GO_IMAGE=golang:1.23-alpine     编译 Go 服务端所用的镜像（GOTOOLCHAIN=auto 会自动下载 go.mod 要求的工具链）
#   GOPROXY=https://goproxy.cn,direct
#   NEOREAD_VERSION=0.17.1-fnos     注入二进制的版本号
#   PDFIUM_TGZ=/path/pdfium-linux-x64.tgz   本地已有资源（离线构建）
#   LAYOUT_ONNX=/path/layout.onnx           本地已有资源（离线构建）
#   PDFIUM_URL=... / LAYOUT_MODEL_URL=...   自定义资源下载地址（镜像站）
#   GO_CACHE_DIR=...                Go 模块与构建缓存目录（默认 deploy/fnos/.gocache）
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
OUT="${1:-$HERE/bundle}"
GO_IMAGE="${GO_IMAGE:-golang:1.23-alpine}"
GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
NEOREAD_VERSION="${NEOREAD_VERSION:-0.17.1-fnos}"
GO_CACHE_DIR="${GO_CACHE_DIR:-$HERE/.gocache}"

PDFIUM_SHA256="36c4e0662cd8189e43a67632dc39ed895ff80d68d51213058f17cc2d186845d3"
LAYOUT_SHA256="8bb693ed3b5dcc1cf926b15d89dfe6abf62bc11cdd0afd33c8ffe039db6f8209"
PDFIUM_URL="${PDFIUM_URL:-https://github.com/bblanchon/pdfium-binaries/releases/download/chromium%2F8193/pdfium-linux-x64.tgz}"
LAYOUT_MODEL_URL="${LAYOUT_MODEL_URL:-https://huggingface.co/bu44er/PP-DocLayoutV3-FP16-ONNX/resolve/58dfa00ba1135e027817cbd5802f1f0df62aa5c0/PP-DocLayoutV3-fp16.onnx}"

read -r -a DOCKER <<<"${DOCKER_CMD:-docker}"

fetch() {
  echo "    下载 $1"
  if command -v curl >/dev/null 2>&1; then
    curl -fL --retry 3 --connect-timeout 20 -o "$2" "$1"
  else
    wget -O "$2" "$1"
  fi
}

verify() {
  if command -v sha256sum >/dev/null 2>&1; then
    echo "$2  $1" | sha256sum -c - >/dev/null
  elif command -v shasum >/dev/null 2>&1; then
    echo "$2  $1" | shasum -a 256 -c - >/dev/null
  fi
}

echo "==> 构建上下文：$OUT"
rm -rf "$OUT"
mkdir -p "$OUT/bin" "$OUT/assets" "$OUT/neoread" "$GO_CACHE_DIR"

echo "==> 复制源码（排除 node_modules / dist / 二进制）"
tar -C "$ROOT" -cf - \
  --exclude='./.git' \
  --exclude='./node_modules' \
  --exclude='*/node_modules' \
  --exclude='*/dist' \
  --exclude='./apps/desktop/bin' \
  --exclude='./apps/web/public/pdf-assets' \
  --exclude='./apps/processor/models' \
  --exclude='./apps/processor/pdfium' \
  --exclude='./apps/desktop/staging' \
  --exclude='./release' \
  --exclude='./coverage' \
  --exclude='./deploy/fnos/bundle' \
  --exclude='./deploy/fnos/.gocache' \
  --exclude='./deploy/fnos/.env' \
  --exclude='./deploy/fnos/assets' \
  . | tar -C "$OUT/neoread" -xf -

cp "$HERE/Dockerfile" "$HERE/docker-compose.yml" "$HERE/.env.example" "$OUT/"

echo "==> 编译 Go 服务端（linux/amd64，$GO_IMAGE）"
"${DOCKER[@]}" run --rm \
  -v "$OUT/neoread/apps/server:/src" \
  -v "$OUT/bin:/out" \
  -v "$GO_CACHE_DIR:/go" \
  -w /src \
  -e GOPROXY="$GOPROXY" -e GOTOOLCHAIN=auto \
  -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=amd64 \
  -e GOPATH=/go -e GOCACHE=/go/cache \
  "$GO_IMAGE" \
  go build -trimpath -ldflags "-s -w -X main.neoreadVersion=${NEOREAD_VERSION}" \
  -o /out/neoread-server ./cmd/neoread-server

echo "==> 准备 PDFium 与版面模型"
if [ -n "${PDFIUM_TGZ:-}" ]; then cp "$PDFIUM_TGZ" "$OUT/assets/pdfium-linux-x64.tgz"; else fetch "$PDFIUM_URL" "$OUT/assets/pdfium-linux-x64.tgz"; fi
if [ -n "${LAYOUT_ONNX:-}" ]; then cp "$LAYOUT_ONNX" "$OUT/assets/layout.onnx"; else fetch "$LAYOUT_MODEL_URL" "$OUT/assets/layout.onnx"; fi
verify "$OUT/assets/pdfium-linux-x64.tgz" "$PDFIUM_SHA256"
verify "$OUT/assets/layout.onnx" "$LAYOUT_SHA256"

echo
echo "上下文已就绪：$OUT"
echo "下一步："
echo "  cd \"$OUT\""
echo "  cp .env.example .env    # 修改 NEOREAD_PASSWORD"
echo "  ${DOCKER_CMD:-docker} compose up -d --build"
