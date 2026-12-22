# NeoRead for fnOS / Linux (Debian 12) — web server + built-in headless Chromium.
#
# Build context layout (prepared by deploy/fnos/build-bundle.sh):
#   neoread/                       source tree (without node_modules / release output)
#   bin/neoread-server             linux/amd64 Go server binary
#   assets/pdfium-linux-x64.tgz    pinned PDFium build (verified by SHA-256 in build)
#   assets/layout.onnx             PP-DocLayoutV3 FP16 layout model (verified by SHA-256)
#
# The build stage installs workspace dependencies, builds the processor/agent
# (Linux native modules) and the web frontend, then deploys the two runtime
# packages. The runtime stage only carries Node, Chromium and the built files.

ARG NODE_IMAGE=node:22-bookworm-slim

FROM ${NODE_IMAGE} AS runtime-build
ARG NPM_REGISTRY=https://registry.npmmirror.com
ENV npm_config_registry=${NPM_REGISTRY} \
    ELECTRON_SKIP_BINARY_DOWNLOAD=1 \
    PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 \
    COREPACK_ENABLE_DOWNLOAD_PROMPT=0 \
    ONNXRUNTIME_NODE_INSTALL=skip \
    CI=1
# ONNXRUNTIME_NODE_INSTALL=skip: the Linux CPU onnxruntime-node binaries ship inside
# the npm package; its postinstall only fetches optional CUDA packages from NuGet,
# which fails behind some networks.
WORKDIR /src
COPY neoread/ ./
COPY assets/pdfium-linux-x64.tgz /build/pdfium.tgz
COPY assets/layout.onnx /build/layout.onnx
RUN npm install -g pnpm@10.30.3 --registry=${NPM_REGISTRY} \
 && pnpm install --frozen-lockfile
RUN NODE_OPTIONS=--max-old-space-size=3584 \
    NEOREAD_BUILD_PDFIUM=/build/pdfium.tgz \
    NEOREAD_BUILD_LAYOUT_MODEL=/build/layout.onnx \
    pnpm --filter @neoread/processor build \
 && pnpm --filter @neoread/agent build \
 && NODE_OPTIONS=--max-old-space-size=3584 pnpm --filter @neoread/web build
RUN mkdir -p /out/processor /out/agent \
 && pnpm --filter @neoread/processor deploy --prod --config.inject-workspace-packages=true --config.node-linker=hoisted /out/processor \
 && cp -r apps/processor/dist/. /out/processor/ \
 && pnpm --filter @neoread/agent deploy --prod --config.inject-workspace-packages=true --config.node-linker=hoisted /out/agent \
 && rm -rf /out/processor/node_modules/.cache

FROM ${NODE_IMAGE} AS runtime
ARG DEBIAN_MIRROR=
ENV DEBIAN_FRONTEND=noninteractive \
    NODE_ENV=production \
    NEOREAD_NODE=node \
    NEOREAD_AGENT=/app/agent/dist/main.mjs \
    NEOREAD_PROCESSOR=/app/processor/main.mjs \
    NEOREAD_BROWSER_BIN=/usr/bin/chromium \
    NEOREAD_BROWSER_ARGS="--no-sandbox --disable-dev-shm-usage"
RUN if [ -n "${DEBIAN_MIRROR}" ]; then \
      sed -i "s|deb.debian.org|${DEBIAN_MIRROR}|g; s|security.debian.org|${DEBIAN_MIRROR}|g" /etc/apt/sources.list.d/debian.sources; \
    fi \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      chromium \
      ca-certificates \
      tzdata \
      tini \
      fonts-liberation \
      fonts-dejavu-core \
      fonts-noto-core \
      fonts-noto-cjk \
 && rm -rf /var/lib/apt/lists/* \
 && fc-cache -f >/dev/null 2>&1 || true

WORKDIR /app
COPY --from=runtime-build /out/processor /app/processor
COPY --from=runtime-build /out/agent /app/agent
COPY --from=runtime-build /src/apps/web/dist /app/web
COPY bin/neoread-server /app/neoread-server
RUN chmod 0755 /app/neoread-server && mkdir -p /data

ENV TZ=Asia/Shanghai
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD node -e "fetch('http://127.0.0.1:8080/api/health').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"

ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["/app/neoread-server", "--data", "/data", "--web", "/app/web", "--listen", "0.0.0.0:8080"]
