# NeoRead for fnOS / Docker (Web Service + Built-in Browser)

[简体中文](README.md) · **English**

Deploy NeoRead as a Docker container on fnOS (Feiniu OS) or any x86_64 Linux machine (Debian 12 base image):

- Access all features from a browser: library, AI-assisted reading, translation, and paper PDF import;
- Library, PDFs, annotations, AI settings, and browser sessions are all stored in a host data directory (default `./data`);
- The container ships with **headless Chromium**, used both to download paper PDFs from publisher pages and as the **built-in browser** in the UI (enter any URL in the address bar, complete human verification there, and then import the paper).

## Changes from upstream

This branch (`fnos-docker`) is based on the upstream [cynicalight/NeoRead](https://github.com/cynicalight/NeoRead) 0.17.1 source and adds:

- **Containerized deployment**: two-stage Dockerfile (Node 22 build + runtime), `docker-compose.yml`, and `build-bundle.sh` under `deploy/fnos/`;
- **Remote access and password login**: `--listen` / `--password` / `NEOREAD_PASSWORD` environment variable, HMAC session cookie, API token;
- **Built-in browser**: the server controls headless Chromium via the Chrome DevTools Protocol and streams the page to a frontend canvas with `Page.startScreencast`; supports mouse, keyboard, scroll, and paste, so human verification can be completed inside the panel;
- **Enhanced paper PDF import** (`apps/server/internal/neoread/browser_*.go`):
  1. **Open Access (OA) fallback**: look up OA PDF URLs via OpenAlex / Semantic Scholar (institutional repositories, arXiv, PMC, etc.), then download directly with Node `fetch`;
  2. **Node direct fast path**: for some publishers that block ordinary clients behind Cloudflare (e.g. APS), the landing page and PDF can be fetched directly;
  3. **Headless Chromium fallback**: detect `citation_pdf_url`, in-page PDF links, and publisher PDF URL patterns, and download with cookies;
  4. **Import PDF button in the panel**: after completing human verification in the panel, import the current page's PDF into the library with one click;
  5. **Pending import task**: when import returns 409/502, remember the DOI/title and automatically retry once the panel reaches the matching paper page (only when the DOI/title matches).

## Directory structure

| Path | Description |
| --- | --- |
| `deploy/fnos/Dockerfile` | Two-stage image (builds processor/agent/web + runs Chromium) |
| `deploy/fnos/docker-compose.yml` | Service orchestration (ports, volumes, shared memory, environment variables) |
| `deploy/fnos/.env.example` | Example environment variables |
| `deploy/fnos/build-bundle.sh` | Prepares the build context (copies source, compiles Go server, downloads PDFium and layout model) |
| `deploy/fnos/docker-compose.ghcr.yml` | Compose file for the prebuilt GHCR image (no local build required) |
| `.github/workflows/docker-publish.yml` | GitHub Actions workflow that builds and publishes the image to GHCR on pushes to `fnos-docker` |
| `deploy/fnos/README.md` | This file |

## Prerequisites

- x86_64 Linux, Docker 24+ and Compose v2 (on fnOS, Docker commands may require `sudo`);
- About 4 GB RAM and 6 GB free disk space (image ≈ 1.8 GB, build cache not included);
- The build stage needs access to Docker Hub, the npm registry, GitHub, and Hugging Face (mirror options are available for networks in mainland China; see below).

## Using the prebuilt GHCR image (recommended)

No local compilation needed; pull the image directly from GitHub Container Registry:

```bash
git clone https://github.com/zjh20031027/NeoRead.git
cd NeoRead/deploy/fnos
cp .env.example .env    # set NEOREAD_PASSWORD
sudo docker compose -f docker-compose.ghcr.yml up -d
```

The image is `ghcr.io/zjh20031027/neoread-fnos:0.17.1` (`latest` is published as well), built and published automatically by `.github/workflows/docker-publish.yml` on pushes to the `fnos-docker` branch (linux/amd64). The data directory is still `./data` (configurable via `NEOREAD_DATA_DIR`); login password, port, private CA, and other variables are identical to the local build workflow.

## Build and start

### 1. Prepare the build context

```bash
bash deploy/fnos/build-bundle.sh
```

The script generates `deploy/fnos/bundle/` with the following layout:

```
bundle/
├── Dockerfile
├── docker-compose.yml
├── .env.example
├── bin/neoread-server          # linux/amd64, CGO_ENABLED=0
├── assets/pdfium-linux-x64.tgz
├── assets/layout.onnx
└── neoread/                    # source tree
```

Optional environment variables:

| Variable | Default | Description |
| --- | --- | --- |
| `DOCKER_CMD` | `docker` | Set to `sudo docker` when elevated privileges are needed |
| `GO_IMAGE` | `golang:1.23-alpine` | Image used to compile the Go server (automatically downloads the toolchain required by go.mod) |
| `GOPROXY` | `https://goproxy.cn,direct` | Go module proxy |
| `NEOREAD_VERSION` | `0.17.1-fnos` | Version embedded in the binary |
| `PDFIUM_TGZ` / `LAYOUT_ONNX` | empty | Local copies of the required assets (for offline builds) |
| `PDFIUM_URL` / `LAYOUT_MODEL_URL` | Official GitHub / Hugging Face URLs | Custom download URLs for the assets |
| `GO_CACHE_DIR` | `deploy/fnos/.gocache` | Go module and build cache |

### 2. Configure and start

```bash
cd deploy/fnos/bundle
cp .env.example .env          # set NEOREAD_PASSWORD
sudo docker compose up -d --build
sudo docker compose logs -f neoread
```

The first build takes about 5–15 minutes depending on network speed. Once `listening on http://0.0.0.0:8080` appears, open:

```
http://<host IP>:17840/
```

The login password is `NEOREAD_PASSWORD` from `.env`; the session is kept in a cookie. Five consecutive failed attempts from the same IP trigger a 60-second lockout.

Optional build arguments (set in `.env` or under `build.args` in `docker-compose.yml`):

| Argument | Default | Description |
| --- | --- | --- |
| `NODE_IMAGE` | `node:22-bookworm-slim` | Base image |
| `NPM_REGISTRY` | `https://registry.npmmirror.com` | npm mirror |
| `DEBIAN_MIRROR` | empty | e.g. `mirrors.tuna.tsinghua.edu.cn`, used to switch the apt mirror |

## Data and persistence

| Path in container | Default host path | Contents |
| --- | --- | --- |
| `/data` | `./data` (change with `NEOREAD_DATA_DIR`) | Library SQLite database, original PDFs, annotations, covers, AI settings, browser profile and cookies |
| `/app/web` | Inside the image | Frontend build output |
| `/app/processor`, `/app/agent` | Inside the image | Node processor and agent |
| `/app/neoread-server` | Inside the image | Go server |

Upgrade: back up the `data` directory, then run `docker compose up -d --build` again; your data is preserved.
Migration: copy the whole `data` directory to the same path on the new machine.

## Environment variables

| Variable | Description |
| --- | --- |
| `NEOREAD_PASSWORD` | Web login password (required) |
| `NEOREAD_TOKEN` | Optional API token; if empty, one is generated on first start and written to `data/server.json` |
| `NEOREAD_PORT` | Host port (default 17840) |
| `NEOREAD_DATA_DIR` | Host data directory (default `./data`) |
| `NEOREAD_BROWSER_BIN` | Chromium path, default `/usr/bin/chromium` |
| `NEOREAD_BROWSER_ARGS` | Extra arguments passed to Chromium, default `--no-sandbox --disable-dev-shm-usage` |
| `NEOREAD_EXTRA_CA_CERTS` | Path to additional trusted CA certificates (inside the container), e.g. `/data/certs/extra/my-ca.crt` |
| `TZ` | Time zone, default `Asia/Shanghai` |

Running Chromium as root inside the container requires `--no-sandbox`; the compose file also sets `shm_size: 1gb` and `seccomp:unconfined` so that ONNX Runtime and Chromium run reliably.

### Trusting a self-hosted HTTPS gateway (private CA)

When the AI connection points to a self-hosted HTTPS gateway whose certificate is issued by a private root CA, put the root certificate (PEM) at:

```
data/certs/extra/<name>.crt
```

Then set `NEOREAD_EXTRA_CA_CERTS=/data/certs/extra/<name>.crt` in `.env` and recreate the container. On startup, the entrypoint merges `data/certs/extra/*.crt` with the system root certificates into `/tmp/ca-bundle.crt` and exports `SSL_CERT_FILE` (used by the Go server), while `NODE_EXTRA_CA_CERTS` is used by Node child processes.

## Paper import

After a DOI or title is entered in the import dialog, the server tries the following steps in order:

1. Resolve metadata (Crossref / Semantic Scholar / OpenAlex);
2. **OA fallback**: look up open-access PDF URLs and download them directly with Node `fetch`;
3. **Node direct request**: request the publisher landing page and PDF directly (bypasses ordinary-client blocking for publishers such as APS);
4. **Headless Chromium**: open the landing page, detect candidate PDFs, and download them with cookies;
5. If human verification is still required, return 409 and open the built-in browser in the frontend; after completing verification, click **Import PDF** at the top of the panel to fetch the PDF with the current page's cookies and add it to the library. Opening a PDF URL directly in the panel also imports it automatically.

Publisher status (as tested; subject to change as publishers update their policies): ACS, Nature/Springer, APS, etc. usually download directly; Cloudflare challenges on AIP and Wiley cannot be passed automatically by headless Chromium, so non-OA papers require completing verification manually in the panel and clicking **Import PDF**, or downloading the PDF locally and importing it with **Choose PDF file**.

## FAQ

- **Import says "The publisher requires human verification"**: the built-in browser has already opened the verification page. Complete the check, return to the panel, and click **Import PDF**. If verification never succeeds, download the PDF locally and import it instead;
- **Import fails with "The page may require login or the institution does not subscribe"**: this journal requires an institutional IP for download. Make sure the container's egress IP is within your institution's range or that the journal is subscribed to;
- **Built-in browser cannot connect**: make sure Chromium exists in the container (`docker exec neoread /usr/bin/chromium --version`) and check the diagnostic lines starting with `browser:` in `docker logs neoread`;
- **Settings reports "Failed to fetch API model list"**: usually because the private CA of a self-hosted HTTPS gateway is not trusted by the server. Follow "Trusting a self-hosted HTTPS gateway" above;
- **Forgot password**: change `NEOREAD_PASSWORD` in `.env` and recreate the container; old cookies are invalidated automatically.

## License and acknowledgements

This branch is a fork of the upstream [cynicalight/NeoRead](https://github.com/cynicalight/NeoRead). The upstream repository currently has no root LICENSE file, and copyright belongs to the original author. This branch only adds containerized deployment and paper-import related changes; if the upstream author objects to this distribution, it can be adjusted or withdrawn at any time.

## Screenshots

**Web library**: multi-document tab bar at the top, category navigation on the left, and the paper list.

![NeoRead web library: multi-document tabs at the top, category navigation on the left and the full paper list](docs/screenshots/library.png)

**Reader**: table of contents on the left, the original PDF in the center, and the Agent panel on the right.

![NeoRead web reader: table of contents on the left, the original PDF in the center and the Agent panel on the right](docs/screenshots/reader.png)

**Built-in browser**: open a journal page in the panel, complete verification, and import the PDF with one click.

![NeoRead built-in browser: opening a journal article page and importing the PDF with one click](docs/screenshots/browser.png)
