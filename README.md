# NeoRead for fnOS / Docker（Web 服务 + 内置浏览器）

**简体中文** · [English](README.en.md)

把 NeoRead 以 Docker 容器方式部署到飞牛 OS（fnOS）或任意 x86_64 Linux（Debian 12 基础镜像）：

- 浏览器访问网页即可使用全部功能：文献库、AI 阅读、翻译、论文 PDF 导入；
- 书库、PDF、批注、AI 配置、浏览器登录状态全部保存在宿主机数据目录（默认 `./data`）；
- 容器内自带**无头 Chromium**，既用于出版商页面的论文 PDF 下载，也作为界面里的**内置浏览器**（地址栏输入任意网址即可访问，可在其中完成人机验证后再导入论文）。

## 相对上游的改动

本分支（`fnos-docker`）基于上游 [cynicalight/NeoRead](https://github.com/cynicalight/NeoRead) 0.17.1 源码，新增：

- **容器化部署**：`deploy/fnos/` 下的两阶段 Dockerfile（Node 22 构建 + 运行）、`docker-compose.yml`、`build-bundle.sh`；
- **远程访问与密码登录**：`--listen` / `--password` / `NEOREAD_PASSWORD` 环境变量，HMAC 会话 Cookie，API Token；
- **内置浏览器**：服务端通过 Chrome DevTools Protocol 控制无头 Chromium，`Page.startScreencast` 推流到前端 canvas，支持鼠标、键盘、滚轮、粘贴，可在面板内完成人机验证；
- **论文 PDF 导入增强**（`apps/server/internal/neoread/browser_*.go`）：
  1. **开放获取（OA）回退**：先查 OpenAlex / Semantic Scholar 的 OA PDF 地址（机构知识库、arXiv、PMC 等），再用 Node `fetch` 直接下载；
  2. **Node 直连快路径**：部分被 Cloudflare 拦截普通客户端的出版商（如 APS）可直接取回落地页与 PDF；
  3. **无头 Chromium 回退**：探测 `citation_pdf_url`、页面内 PDF 链接与出版商 PDF 地址规则，携带 Cookie 下载；
  4. **面板「导入 PDF」按钮**：在面板中完成人机验证后，一键把当前页面上的 PDF 导入书库；
  5. **待导入任务**：导入返回 409/502 时记住 DOI/标题，面板进入对应论文页后自动尝试导入（仅 DOI/标题匹配时触发）。

## 目录结构

| 路径 | 说明 |
| --- | --- |
| `deploy/fnos/Dockerfile` | 两阶段镜像（构建 processor/agent/web + 运行 Chromium） |
| `deploy/fnos/docker-compose.yml` | 服务编排（端口、卷、共享内存、环境变量） |
| `deploy/fnos/.env.example` | 环境变量示例 |
| `deploy/fnos/build-bundle.sh` | 准备构建上下文（复制源码、编译 Go 服务端、下载 PDFium 与版面模型） |
| `deploy/fnos/docker-compose.ghcr.yml` | 使用 GHCR 预构建镜像的编排（无需本地构建） |
| `.github/workflows/docker-publish.yml` | GitHub Actions 工作流：推送 `fnos-docker` 时自动构建并发布镜像到 GHCR |
| `deploy/fnos/README.md` | 本文件 |

## 前置要求

- x86_64 Linux，Docker 24+ 与 Compose v2（fnOS 上 Docker 命令可能需要 `sudo`）；
- 约 4 GB 内存、6 GB 可用磁盘（镜像约 1.8 GB，构建缓存另计）；
- 构建阶段需要访问 Docker Hub、npm 源、GitHub、Hugging Face（国内网络可用镜像参数，见下文）。

## 使用 GHCR 预构建镜像（推荐）

无需本地编译，直接从 GitHub Container Registry 拉取镜像：

```bash
git clone https://github.com/zjh20031027/NeoRead.git
cd NeoRead/deploy/fnos
cp .env.example .env    # 修改 NEOREAD_PASSWORD
sudo docker compose -f docker-compose.ghcr.yml up -d
```

镜像为 `ghcr.io/zjh20031027/neoread-fnos:0.17.1`（同时发布 `latest`），由 `.github/workflows/docker-publish.yml` 在推送 `fnos-docker` 分支时自动构建发布（linux/amd64）。数据目录仍为 `./data`，可用 `NEOREAD_DATA_DIR` 修改；登录密码、端口、私有 CA 等变量与本地构建方式完全一致。

## 构建与启动

### 1. 准备构建上下文

```bash
bash deploy/fnos/build-bundle.sh
```

脚本会生成 `deploy/fnos/bundle/`，结构如下：

```
bundle/
├── Dockerfile
├── docker-compose.yml
├── .env.example
├── bin/neoread-server          # linux/amd64，CGO_ENABLED=0
├── assets/pdfium-linux-x64.tgz
├── assets/layout.onnx
└── neoread/                    # 源码树
```

可选环境变量：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DOCKER_CMD` | `docker` | 需要提权时设为 `sudo docker` |
| `GO_IMAGE` | `golang:1.23-alpine` | 编译 Go 服务端的镜像（自动下载 go.mod 要求的工具链） |
| `GOPROXY` | `https://goproxy.cn,direct` | Go 模块代理 |
| `NEOREAD_VERSION` | `0.17.1-fnos` | 注入二进制的版本号 |
| `PDFIUM_TGZ` / `LAYOUT_ONNX` | 空 | 本地已有的资源文件（离线构建） |
| `PDFIUM_URL` / `LAYOUT_MODEL_URL` | GitHub / Hugging Face 官方地址 | 自定义资源下载地址 |
| `GO_CACHE_DIR` | `deploy/fnos/.gocache` | Go 模块与构建缓存 |

### 2. 配置并启动

```bash
cd deploy/fnos/bundle
cp .env.example .env          # 修改 NEOREAD_PASSWORD
sudo docker compose up -d --build
sudo docker compose logs -f neoread
```

首次构建约 5–15 分钟（取决于网速）。看到 `listening on http://0.0.0.0:8080` 后即可访问：

```
http://<宿主机 IP>:17840/
```

登录密码为 `.env` 中的 `NEOREAD_PASSWORD`；登录状态保存在 Cookie 中，同一 IP 连续 5 次输错会锁定 60 秒。

可选的构建参数（写在 `.env` 或 `docker-compose.yml` 的 `build.args`）：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `NODE_IMAGE` | `node:22-bookworm-slim` | 基础镜像 |
| `NPM_REGISTRY` | `https://registry.npmmirror.com` | npm 镜像 |
| `DEBIAN_MIRROR` | 空 | 例如 `mirrors.tuna.tsinghua.edu.cn`，用于 apt 换源 |

## 数据与持久化

| 容器内路径 | 默认宿主机路径 | 内容 |
| --- | --- | --- |
| `/data` | `./data`（可用 `NEOREAD_DATA_DIR` 修改） | 书库 SQLite、PDF 原件、批注、封面、AI 配置、浏览器 profile 与 Cookie |
| `/app/web` | 镜像内 | 前端构建产物 |
| `/app/processor`、`/app/agent` | 镜像内 | Node 处理器与 Agent |
| `/app/neoread-server` | 镜像内 | Go 服务端 |

升级：备份 `data` 目录后重新 `docker compose up -d --build`，数据不受影响。
迁移：复制整个 `data` 目录到新机器同样路径即可。

## 环境变量

| 变量 | 说明 |
| --- | --- |
| `NEOREAD_PASSWORD` | 网页登录密码（必须设置） |
| `NEOREAD_TOKEN` | 可选 API Token；留空时首次启动自动生成并写入 `data/server.json` |
| `NEOREAD_PORT` | 宿主机端口（默认 17840） |
| `NEOREAD_DATA_DIR` | 宿主机数据目录（默认 `./data`） |
| `NEOREAD_BROWSER_BIN` | Chromium 路径，默认 `/usr/bin/chromium` |
| `NEOREAD_BROWSER_ARGS` | 追加给 Chromium 的参数，默认 `--no-sandbox --disable-dev-shm-usage` |
| `NEOREAD_EXTRA_CA_CERTS` | 额外信任的 CA 证书路径（容器内），如 `/data/certs/extra/my-ca.crt` |
| `TZ` | 时区，默认 `Asia/Shanghai` |

容器以 root 运行 Chromium 需要 `--no-sandbox`；compose 同时设置了 `shm_size: 1gb` 与 `seccomp:unconfined`，以保证 ONNX Runtime 与 Chromium 稳定运行。

### 信任自建 HTTPS 网关（私有 CA）

AI 连接指向自建 HTTPS 网关（证书由私有根 CA 签发）时，把根证书（PEM）放到：

```
data/certs/extra/<name>.crt
```

并在 `.env` 中设置 `NEOREAD_EXTRA_CA_CERTS=/data/certs/extra/<name>.crt`，然后重建容器。启动脚本会把 `data/certs/extra/*.crt` 与系统根证书合并到 `/tmp/ca-bundle.crt` 并导出 `SSL_CERT_FILE`（供 Go 服务端使用），`NODE_EXTRA_CA_CERTS` 则供 Node 子进程使用。

## 论文导入说明

在导入窗口输入 DOI 或标题后，服务端按以下顺序尝试：

1. 解析元数据（Crossref / Semantic Scholar / OpenAlex）；
2. **OA 回退**：查询开放获取 PDF 地址，Node `fetch` 直接下载；
3. **Node 直连**：直接请求出版商落地页与 PDF（APS 等可绕过普通客户端拦截）；
4. **无头 Chromium**：打开落地页，探测候选 PDF 并携带 Cookie 下载；
5. 仍遇人机验证时返回 409，前端打开内置浏览器；完成验证后点击面板顶部 **「导入 PDF」** 即可用当前页面 Cookie 抓取 PDF 并入库；面板直接打开 PDF 地址时也会自动导入。

出版商现状（实测，随对方策略变化）：ACS、Nature/Springer、APS 等通常可直接下载；AIP、Wiley 的 Cloudflare 验证在无头 Chromium 中无法自动通过，非 OA 论文需在面板中手动完成验证后点「导入 PDF」，或在本机下载 PDF 后用「选择 PDF 文件」导入。

## 常见问题

- **导入提示「出版商要求人机验证」**：内置浏览器已打开验证页面，完成勾选/验证后回到面板点击「导入 PDF」；若验证始终无法通过，可在本机下载 PDF 后导入；
- **导入失败「页面可能要求登录或机构未订阅」**：该期刊需要机构 IP 才能下载，请确认容器出口 IP 在机构范围内或该期刊已订阅；
- **内置浏览器提示无法连接**：确认容器内 Chromium 存在（`docker exec neoread /usr/bin/chromium --version`），并查看 `docker logs neoread` 中 `browser:` 开头的诊断行；
- **设置里报「无法获取 API 模型列表」**：多为自建 HTTPS 网关的私有 CA 未被服务端信任，按上文「信任自建 HTTPS 网关」处理；
- **忘记密码**：修改 `.env` 中的 `NEOREAD_PASSWORD` 后重建容器，旧 Cookie 自动失效。

## 许可与致谢

本分支是上游 [cynicalight/NeoRead](https://github.com/cynicalight/NeoRead) 的 fork，上游仓库当前未附带根目录 LICENSE 文件，版权归原作者所有。本分支仅补充容器化部署与论文导入相关改动，若上游作者对分发方式有异议，可随时调整或撤回。

## 效果图

**网页版文库**：顶部多文档标签栏、左侧分类导航与论文列表。

![NeoRead 网页版文库：顶部多文档标签栏、左侧分类导航与全部论文列表](docs/screenshots/library.png)

**阅读界面**：左侧目录、中间 PDF 原文与右侧 Agent 助读面板。

![NeoRead 网页版阅读界面：左侧目录、中间 PDF 原文与右侧 Agent 助读面板](docs/screenshots/reader.png)

**内置浏览器**：在面板中打开期刊页面，完成验证后一键导入 PDF。

![NeoRead 网页版内置浏览器：打开期刊论文页面并一键导入 PDF](docs/screenshots/browser.png)
