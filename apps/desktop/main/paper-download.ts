// Browser-assisted paper download for subscription journals.
//
// The Go server resolves open-access sources and publisher pages directly. Many
// publishers (Elsevier, Wiley, ACS, Science, IEEE, Optica, AIP …) reject plain
// HTTP clients with bot challenges even on a campus network. This module loads
// the publisher page in a hidden Chromium window that shares the campus IP
// (direct connection, never the system proxy), lets the challenge finish, then
// downloads the PDF with the resulting cookies.
import { BrowserWindow, app, session, type Session } from "electron";
import { randomUUID } from "node:crypto";
import { readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";

const PARTITION = "persist:neoread-paper-download";
const chromeMajor = process.versions.chrome?.split(".")[0] || "152";
const CHROME_UA = `Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/${chromeMajor}.0.0.0 Safari/537.36`;

// Electron's Chromium network stack appends "Electron/<version>" to the
// User-Agent on some sub-requests (including Cloudflare's own challenge
// workers), and its client hints never match a real Chrome. Bot protection
// rejects that, so every request from the paper session carries consistent
// Chrome headers instead.
const CHROME_BRAND_HEADER = `"Not?A_Brand";v="24", "Chromium";v="${chromeMajor}", "Google Chrome";v="${chromeMajor}"`;
const headerHooked = new WeakSet<Session>();

function installChromeHeaders(ses: Session) {
  if (headerHooked.has(ses)) return;
  headerHooked.add(ses);
  ses.webRequest.onBeforeSendHeaders((details, callback) => {
    const headers = { ...details.requestHeaders };
    for (const key of Object.keys(headers)) {
      if (/^user-agent$/i.test(key)) headers[key] = CHROME_UA;
      else if (/^sec-ch-ua/i.test(key)) delete headers[key];
    }
    headers["sec-ch-ua"] = CHROME_BRAND_HEADER;
    headers["sec-ch-ua-mobile"] = "?0";
    headers["sec-ch-ua-platform"] = '"Windows"';
    callback({ requestHeaders: headers });
  });
}

const DOI_RE = /\b(10\.\d{4,9}\/[-._;()/:A-Za-z0-9]+)/;
const ARXIV_RE =
  /^(?:arxiv:\s*)?(\d{4}\.\d{4,5}(?:v\d+)?|[a-z-]+(?:\.[A-Z]{2})?\/\d{7})$/i;
const CHALLENGE_RE =
  /just a moment|attention required|checking your browser|verify(?:ing)? (?:that )?you are (?:a )?human|performing security verification|security verification|enable javascript and cookies|ddos-guard|one more step|security check|complete the security check|access denied|request blocked|radware|press (?:&|and) hold|请稍候|安全验证|正在进行安全验证|人机验证|验证您是人类|captcha|enter the letters|验证码/i;
const CAPTCHA_RE = /captcha|enter the letters|验证码/i;

export interface BrowserPaper {
  name: string;
  bytes: Uint8Array;
  doi?: string;
  title?: string;
  source: string;
}

interface Target {
  doi?: string;
  title?: string;
  landing?: string;
}

interface PageProbe {
  href: string;
  title: string;
  ready: string;
  text: string;
  urls: { url: string; kind: string }[];
}

interface DownloadState {
  started: boolean;
  done: boolean;
  bytes: Uint8Array | null;
  waiters: (() => void)[];
}

let activeDownload: DownloadState | null = null;
const hookedSessions = new WeakSet<Session>();

function hookDownloads(ses: Session) {
  if (hookedSessions.has(ses)) return;
  hookedSessions.add(ses);
  ses.on("will-download", (_event, item) => {
    const state = activeDownload;
    if (!state) return;
    state.started = true;
    const file = join(
      app.getPath("temp") || tmpdir(),
      `neoread-paper-${randomUUID()}.pdf`,
    );
    item.setSavePath(file);
    item.once("done", (_doneEvent, status) => {
      if (status === "completed") {
        void readFile(file)
          .then((buf) => {
            const bytes = new Uint8Array(buf);
            if (isPDF(bytes)) state.bytes = bytes;
            else if (process.env.NEOREAD_PD_DEBUG)
              console.log("[pd] download invalid", bytes.length, file);
          })
          .catch(() => {})
          .finally(() => {
            void rm(file, { force: true }).catch(() => {});
            state.done = true;
            state.waiters.splice(0).forEach((wake) => wake());
          });
      } else {
        state.done = true;
        state.waiters.splice(0).forEach((wake) => wake());
      }
    });
  });
}

const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));

function isPDF(bytes: Uint8Array) {
  return (
    bytes.length > 5 &&
    bytes[0] === 0x25 &&
    bytes[1] === 0x50 &&
    bytes[2] === 0x44 &&
    bytes[3] === 0x46 &&
    bytes[4] === 0x2d
  );
}

function normalizeDoi(value: string) {
  let doi = value.trim();
  doi = doi.replace(/^doi:\s*/i, "");
  try {
    doi = decodeURIComponent(doi);
  } catch {}
  const match = doi.match(DOI_RE);
  return match ? match[1].replace(/[.,;)\]]+$/, "") : "";
}

// ---------- title matching ----------

const STOP_WORDS = new Set([
  "a", "an", "the", "of", "for", "and", "or", "in", "on", "with", "to",
  "from", "by", "using", "via", "at", "as", "is", "are", "be", "into",
  "based", "toward", "towards", "under", "over", "between", "through",
]);

function titleWords(text: string) {
  return new Set(
    text
      .normalize("NFKC")
      .toLowerCase()
      .replace(/[^\p{L}\p{N}]+/gu, " ")
      .split(" ")
      .filter((w) => w && !STOP_WORDS.has(w) && (w.length > 1 || /[\u4e00-\u9fff]/.test(w))),
  );
}

function titleSimilarity(a: string, b: string) {
  const x = titleWords(a);
  const y = titleWords(b);
  if (!x.size || !y.size) return 0;
  let both = 0;
  for (const w of x) if (y.has(w)) both++;
  return both / (x.size + y.size - both);
}

// ---------- HTTP helpers ----------

async function fetchWithTimeout(
  ses: Session,
  url: string,
  init: RequestInit,
  ms: number,
) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), Math.max(1000, ms));
  try {
    return await ses.fetch(url, { ...init, signal: controller.signal });
  } finally {
    clearTimeout(timer);
  }
}

async function fetchPdfBytes(
  ses: Session,
  url: string,
  referer: string | undefined,
  deadline: number,
): Promise<{ bytes: Uint8Array; finalUrl: string; filename?: string } | null> {
  const remaining = deadline - Date.now();
  if (remaining < 2000) return null;
  try {
    const headers: Record<string, string> = {
      Accept:
        "application/pdf,application/octet-stream;q=0.9,text/html;q=0.5,*/*;q=0.8",
      "Accept-Language": "en-US,en;q=0.9,zh-CN;q=0.8",
      "User-Agent": CHROME_UA,
    };
    if (referer) headers.Referer = referer;
    const res = await fetchWithTimeout(
      ses,
      url,
      { method: "GET", redirect: "follow", credentials: "include", headers },
      Math.min(90000, Math.max(8000, remaining)),
    );
    if (!res.ok) {
      // Drain small challenge bodies so the connection can be reused.
      const body = new Uint8Array(await res.arrayBuffer().catch(() => new ArrayBuffer(0)));
      if (process.env.NEOREAD_PD_DEBUG)
        console.log("[pd] fetch status", res.status, res.headers.get("content-type"), "len", body.length, url.slice(0, 100));
      return null;
    }
    const disposition = res.headers.get("content-disposition") || "";
    const bytes = new Uint8Array(await res.arrayBuffer());
    if (!isPDF(bytes)) {
      if (process.env.NEOREAD_PD_DEBUG)
        console.log("[pd] fetch non-pdf", res.status, res.headers.get("content-type"), "len", bytes.length, new TextDecoder().decode(bytes.slice(0, 80)).replace(/\s+/g, " "), url.slice(0, 100));
      return null;
    }
    const nameMatch =
      disposition.match(/filename\*=UTF-8''([^;]+)/i) ||
      disposition.match(/filename="?([^";]+)"?/i);
    let filename: string | undefined;
    if (nameMatch) {
      try {
        filename = decodeURIComponent(nameMatch[1].trim());
      } catch {
        filename = nameMatch[1].trim();
      }
    }
    return { bytes, finalUrl: res.url || url, filename };
  } catch (error) {
    if (process.env.NEOREAD_PD_DEBUG)
      console.log("[pd] fetch error", (error as Error)?.message, url.slice(0, 100));
    return null;
  }
}

// ---------- metadata / reference resolution ----------

async function crossrefSearch(
  ses: Session,
  title: string,
  deadline: number,
): Promise<Target | null> {
  try {
    const remaining = deadline - Date.now();
    const url =
      "https://api.crossref.org/works?rows=5&select=DOI,title,URL,resource,link&query.bibliographic=" +
      encodeURIComponent(title);
    const res = await fetchWithTimeout(
      ses,
      url,
      {
        method: "GET",
        headers: {
          Accept: "application/json",
          "User-Agent": `${CHROME_UA} mailto:neoread@example.com`,
        },
      },
      Math.min(20000, Math.max(5000, remaining)),
    );
    if (!res.ok) return null;
    const body = (await res.json()) as {
      message?: {
        items?: {
          DOI?: string;
          title?: string[];
          URL?: string;
          resource?: { primary?: { URL?: string } };
          link?: { URL?: string; "content-type"?: string }[];
        }[];
      };
    };
    const items = body?.message?.items ?? [];
    let best: Target | null = null;
    let bestScore = 0.55;
    for (const item of items) {
      const candidateTitle = item.title?.[0] || "";
      const score = titleSimilarity(title, candidateTitle);
      if (score < bestScore) continue;
      const doi = normalizeDoi(item.DOI || "");
      if (!doi) continue;
      bestScore = score;
      best = {
        doi,
        title: candidateTitle,
        landing: item.resource?.primary?.URL || item.URL || `https://doi.org/${doi}`,
      };
    }
    return best;
  } catch {
    return null;
  }
}

async function semanticScholarSearch(
  ses: Session,
  title: string,
  deadline: number,
): Promise<Target | null> {
  try {
    const remaining = deadline - Date.now();
    const url =
      "https://api.semanticscholar.org/graph/v1/paper/search/match?fields=title,externalIds,openAccessPdf,url&query=" +
      encodeURIComponent(title);
    const res = await fetchWithTimeout(
      ses,
      url,
      { method: "GET", headers: { Accept: "application/json" } },
      Math.min(20000, Math.max(5000, remaining)),
    );
    if (!res.ok) return null;
    const body = (await res.json()) as {
      data?: {
        title?: string;
        externalIds?: { DOI?: string; ArXiv?: string };
        openAccessPdf?: { url?: string };
        url?: string;
      }[];
    };
    const item = body?.data?.[0];
    if (!item?.title || titleSimilarity(title, item.title) < 0.5) return null;
    const doi = normalizeDoi(item.externalIds?.DOI || "");
    if (!doi) return null;
    return {
      doi,
      title: item.title,
      landing: doi ? `https://doi.org/${doi}` : item.url,
    };
  } catch {
    return null;
  }
}

async function resolveTarget(
  ses: Session,
  ref: string,
  deadline: number,
): Promise<Target> {
  const trimmed = ref.trim().replace(/^doi:\s*/i, "");
  if (/^https?:\/\//i.test(trimmed)) {
    let u: URL;
    try {
      u = new URL(trimmed);
    } catch {
      throw new Error("论文链接无效");
    }
    const host = u.hostname.toLowerCase();
    if (host === "doi.org" || host === "dx.doi.org") {
      const doi = normalizeDoi(u.pathname.slice(1));
      if (doi) return { doi, landing: `https://doi.org/${doi}` };
    }
    const doiFromPath = trimmed.match(
      /(?:doi\.org\/|doi\/pdf\/|doi\/pdfdirect\/|article\/|abs\/)(10\.\d{4,9}\/[^\s?#]+)/i,
    );
    return {
      landing: trimmed,
      doi: doiFromPath ? normalizeDoi(doiFromPath[1]) : undefined,
    };
  }
  const doiMatch = normalizeDoi(trimmed);
  if (doiMatch && /^10\.\d{4,9}\//.test(trimmed.replace(/^doi:\s*/i, ""))) {
    return { doi: doiMatch, landing: `https://doi.org/${doiMatch}` };
  }
  if (ARXIV_RE.test(trimmed)) {
    throw new Error("arXiv 论文可直接由服务端下载，无需浏览器协助");
  }
  if ([...trimmed].length < 6) throw new Error("无法识别论文标识，请填写 DOI、链接或完整标题");
  const fromCrossref = await crossrefSearch(ses, trimmed, deadline);
  if (fromCrossref) return fromCrossref;
  const fromS2 = await semanticScholarSearch(ses, trimmed, deadline);
  if (fromS2) return fromS2;
  throw new Error("没有找到这篇论文，请检查标题、DOI 或链接");
}

// ---------- candidate PDF URLs ----------

function directPdfUrls(doi: string): string[] {
  const d = doi.toLowerCase();
  const out: string[] = [];
  const push = (url: string) => {
    if (!out.includes(url)) out.push(url);
  };
  if (d.startsWith("10.1038/")) {
    push(`https://www.nature.com/articles/${doi.slice(8)}.pdf`);
  }
  if (
    d.startsWith("10.1007/") ||
    d.startsWith("10.1038/") ||
    d.startsWith("10.1186/") ||
    d.startsWith("10.1057/") ||
    d.startsWith("10.3758/") ||
    d.startsWith("10.1140/")
  ) {
    push(`https://link.springer.com/content/pdf/${doi}.pdf`);
  }
  if (d.startsWith("10.1002/") || d.startsWith("10.1111/") || d.startsWith("10.1002/")) {
    push(`https://onlinelibrary.wiley.com/doi/pdfdirect/${doi}?download=true`);
  }
  if (d.startsWith("10.1021/")) {
    push(`https://pubs.acs.org/doi/pdf/${doi}?download=true`);
  }
  if (d.startsWith("10.1126/")) {
    push(`https://www.science.org/doi/pdf/${doi}?download=true`);
  }
  if (d.startsWith("10.1088/")) {
    push(`https://iopscience.iop.org/article/${doi}/pdf`);
  }
  if (d.startsWith("10.1093/")) {
    push(`https://academic.oup.com/doi/pdf/${doi}`);
  }
  if (d.startsWith("10.1017/")) {
    push(`https://www.cambridge.org/core/services/aop-cambridge-core/content/view/pdf/${doi}`);
  }
  if (d.startsWith("10.1364/")) {
    // Optica pages expose the PDF through viewmedia.cfm; landing meta covers it.
  }
  return out;
}

const PROBE_SCRIPT = String.raw`(() => {
  const abs = (u) => { try { return new URL(u, location.href).href; } catch { return ""; } };
  const urls = [];
  const add = (u, kind) => {
    if (!u || /["'\\<>\s]/.test(u)) return;
    const full = abs(u);
    // Escaped JSON strings inside inline scripts arrive percent-encoded; they
    // are page text, not links.
    if (!full || !/^https?:/i.test(full) || /%22|%27|%5c/i.test(full)) return;
    urls.push({ url: full, kind });
  };
  document.querySelectorAll('meta[name="citation_pdf_url"],meta[name="eprints.document_url"],meta[name="bepress_citation_pdf_url"],meta[name="wkhealth_pdf_url"]').forEach((m) => add(m.getAttribute("content") || "", "meta"));
  document.querySelectorAll('link[type="application/pdf"]').forEach((l) => add(l.getAttribute("href") || "", "link"));
  document.querySelectorAll('a[href],iframe[src],embed[src],object[data]').forEach((el) => {
    const raw = el.getAttribute("href") || el.getAttribute("src") || el.getAttribute("data") || "";
    const low = raw.toLowerCase();
    if (/\.pdf(?:$|[?#])|pdfdirect|pdfft|pdfdownload|downloadpdf|article-pdf|\/pdf\/|stamp\.jsp|stamppdf|getpdf|viewmedia|fulltext.*pdf/.test(low)) add(raw, "el");
  });
  const html = document.documentElement ? document.documentElement.innerHTML : "";
  const scan = (re) => {
    let m; let n = 0;
    while ((m = re.exec(html)) && n < 20) {
      n++;
      const cleaned = m[0].replace(/\\\//g, "/").replace(/\\u0026/g, "&").replace(/&amp;/g, "&");
      const low = cleaned.toLowerCase();
      if (/\.pdf(?:$|[?#"])|pdfdirect|pdfft|stamp|download|viewmedia/.test(low)) add(cleaned, "script");
    }
  };
  scan(/https?:\\?\/\\?\/[^"'\\\s<>]+/gi);
  scan(/["'](\/[^"']*(?:pdf|pdfft|stamp|viewmedia)[^"']*)["']/gi);
  return {
    href: location.href,
    title: document.title || "",
    ready: document.readyState,
    text: (document.body ? document.body.innerText : "").slice(0, 1200),
    urls: urls.slice(0, 80)
  };
})()`;

async function probePage(win: BrowserWindow): Promise<PageProbe | null> {
  if (win.isDestroyed()) return null;
  try {
    return (await win.webContents.executeJavaScript(PROBE_SCRIPT, true)) as PageProbe;
  } catch {
    return null;
  }
}

interface LoadedPage {
  probe: PageProbe | null;
  downloaded: Uint8Array | null;
}

async function loadPage(
  win: BrowserWindow,
  url: string,
  deadline: number,
  challengeBudgetMs: number,
): Promise<LoadedPage> {
  const state: DownloadState = { started: false, done: false, bytes: null, waiters: [] };
  activeDownload = state;
  const started = Date.now();
  try {
    // Do not await loadURL: it only resolves after a bot challenge has fully
    // redirected, while we want to observe the page as it settles (and a PDF
    // navigation may turn into a download and reject with ERR_ABORTED).
    void win.loadURL(url).catch(() => {});
    const challengeUntil = Math.min(deadline, started + challengeBudgetMs);
    let last: PageProbe | null = null;
    let quietSince = 0;
    let challengeSince = 0;
    let announced = false;
    const requireUser = (probe: PageProbe) => {
      const label = `${probe.title}\n${probe.text.slice(0, 600)}`;
      const captcha = CAPTCHA_RE.test(label);
      if (!challengeSince) challengeSince = Date.now();
      // Quick human verification (Cloudflare checkbox, image captcha) cannot
      // be automated safely. Surface the window so the reader can finish it;
      // the clearance cookie is then reused for later downloads.
      if (!announced && (captcha || Date.now() - challengeSince > 7000)) {
        announced = true;
        if (!win.isDestroyed()) {
          win.setFocusable(true);
          win.setSkipTaskbar(false);
          win.setTitle("NeoRead 论文下载 — 请完成网站人机验证");
          if (!win.isVisible()) win.show();
          win.focus();
        }
      }
    };
    while (Date.now() < challengeUntil) {
      await sleep(600);
      if (win.isDestroyed()) return { probe: last, downloaded: null };
      if (state.started) {
        if (!state.done) {
          await new Promise<void>((resolve) => {
            const timer = setTimeout(resolve, Math.min(20000, Math.max(1000, deadline - Date.now())));
            state.waiters.push(() => {
              clearTimeout(timer);
              resolve();
            });
          });
        }
        if (state.bytes) return { probe: null, downloaded: state.bytes };
        if (state.done) return { probe: last, downloaded: null };
        quietSince = 0;
        continue;
      }
      const probe = await probePage(win);
      if (!probe) continue;
      if (process.env.NEOREAD_PD_DEBUG)
        console.log("[pd]", Date.now() - started, probe.href, "title=", probe.title.slice(0, 80), "urls=", probe.urls.length, "text=", JSON.stringify(probe.text.slice(0, 160)));
      last = probe;
      if (probe.ready !== "complete") {
        quietSince = 0;
        continue;
      }
      const label = `${probe.title}\n${probe.text.slice(0, 600)}`;
      if (CHALLENGE_RE.test(label)) {
        quietSince = 0;
        requireUser(probe);
        continue;
      }
      challengeSince = 0;
      if (probe.urls.length > 0) return { probe, downloaded: null };
      // Chromium's built-in PDF viewer (or a blank document) has no title,
      // text or links; the caller can fetch that final URL directly.
      if (!probe.title && !probe.text.trim() && probe.href && probe.href !== "about:blank") {
        if (!quietSince) quietSince = Date.now();
        if (Date.now() - quietSince > 1200) return { probe, downloaded: null };
        continue;
      }
      if (!quietSince) quietSince = Date.now();
      // Let client-side redirects and injected meta tags settle.
      if (Date.now() - quietSince > 2500) return { probe, downloaded: null };
    }
    return { probe: last, downloaded: null };
  } finally {
    if (activeDownload === state) activeDownload = null;
  }
}

function safeName(target: Target, filename?: string) {
  const pick = filename && /\.pdf$/i.test(filename) ? filename : "";
  if (pick) {
    const cleaned = pick.replace(/[\\/:*?"<>|\u0000-\u001f]+/g, "_").trim();
    if (cleaned) return cleaned.toLowerCase().endsWith(".pdf") ? cleaned : `${cleaned}.pdf`;
  }
  const stem = target.doi
    ? target.doi.replace(/[^A-Za-z0-9._-]+/g, "_")
    : (target.title || "paper")
        .replace(/[^\p{L}\p{N}._-]+/gu, "_")
        .replace(/^_+|_+$/g, "")
        .slice(0, 80) || "paper";
  return stem.toLowerCase().endsWith(".pdf") ? stem : `${stem}.pdf`;
}

async function downloadUrlWithSession(
  win: BrowserWindow,
  url: string,
  deadline: number,
): Promise<Uint8Array | null> {
  const state: DownloadState = { started: false, done: false, bytes: null, waiters: [] };
  activeDownload = state;
  try {
    win.webContents.downloadURL(url);
    const until = Math.min(deadline, Date.now() + 45000);
    while (Date.now() < until && !state.done) {
      await new Promise<void>((resolve) => {
        const timer = setTimeout(resolve, 500);
        state.waiters.push(() => {
          clearTimeout(timer);
          resolve();
        });
      });
    }
    return state.bytes;
  } catch {
    return null;
  } finally {
    if (activeDownload === state) activeDownload = null;
  }
}

function isSupplementary(url: string) {
  return /suppl|supplement|supporting[-_]?info|[-_]sm\.pdf/i.test(url);
}

// IEEE Xplore has no citation_pdf_url meta tag: its PDF is served by the
// stampPDF endpoint keyed by the document's arnumber.
function ieeePdfUrl(pageUrl: string) {
  const doc = pageUrl.match(/ieeexplore\.ieee\.org\/(?:abstract\/)?document\/(\d{5,})/i);
  const arnumber =
    doc?.[1] || pageUrl.match(/[?&]arnumber=(\d{5,})/i)?.[1] || "";
  return arnumber
    ? `https://ieeexplore.ieee.org/stampPDF/getPDF.jsp?tp=&arnumber=${arnumber}&ref=`
    : "";
}

function candidateScore(candidate: { url: string; kind: string }) {
  const low = candidate.url.toLowerCase();
  let score = rank(candidate.kind) === 0 ? 100 : rank(candidate.kind) === 1 ? 80 : 60;
  if (/\.pdf(?:$|[?#])/.test(low)) score += 10;
  if (/article-pdf|pdfdirect|\/pdf\/|stampdf|getpdf|viewmedia|pdfft/.test(low)) score += 20;
  if (/stamp\.jsp/.test(low)) score -= 20;
  if (/%22|%5c/i.test(low)) score -= 300;
  if (isSupplementary(low)) score -= 250;
  return score;
}

// ---------- entry point ----------

export async function downloadPaperWithBrowser(rawRef: string): Promise<BrowserPaper> {
  const ref = (rawRef || "").trim();
  if (!ref) throw new Error("请填写 DOI、论文链接或标题");

  const ses = session.fromPartition(PARTITION);
  // Always direct: the campus IP carries the library subscription, and a
  // system proxy (e.g. Clash) would hide it from the publisher.
  try {
    await ses.setProxy({ mode: "direct" });
  } catch {}
  ses.setUserAgent(CHROME_UA);
  installChromeHeaders(ses);
  hookDownloads(ses);

  const deadline = Date.now() + 120000;
  const target = await resolveTarget(ses, ref, deadline);
  if (process.env.NEOREAD_PD_DEBUG) console.log("[pd] target", JSON.stringify(target));
  const win = new BrowserWindow({
    show: false,
    width: 1280,
    height: 900,
    skipTaskbar: true,
    focusable: false,
    webPreferences: {
      session: ses,
      contextIsolation: true,
      nodeIntegration: false,
      sandbox: true,
      webSecurity: true,
      backgroundThrottling: false,
    },
  });
  win.webContents.setUserAgent(CHROME_UA);
  win.webContents.setAudioMuted(true);
  win.webContents.setWindowOpenHandler(() => ({ action: "deny" }));

  const tried = new Set<string>();
  const attempt = async (url: string | undefined, referer?: string) => {
    if (!url || tried.has(url) || Date.now() > deadline) return null;
    tried.add(url);
    const started = Date.now();
    const got = await fetchPdfBytes(ses, url, referer, deadline);
    if (process.env.NEOREAD_PD_DEBUG)
      console.log("[pd] attempt", Date.now() - started, got ? "OK" : "no", url.slice(0, 140));
    return got;
  };
  const finish = (
    got: { bytes: Uint8Array; finalUrl: string; filename?: string },
    source: string,
  ): BrowserPaper => ({
    name: safeName(target, got.filename),
    bytes: got.bytes,
    doi: target.doi,
    title: target.title,
    source: source || got.finalUrl,
  });
  const finishBytes = (bytes: Uint8Array, source: string): BrowserPaper => ({
    name: safeName(target),
    bytes,
    doi: target.doi,
    title: target.title,
    source,
  });

  try {
    const landing = target.landing || (target.doi ? `https://doi.org/${target.doi}` : "");
    let navigations = 0;

    // Fetch a candidate directly; if the publisher answers with a bot
    // challenge, open it in the browser window, then fetch the final PDF URL
    // (often a signed watermark/CDN link) with the session's fresh cookies.
    const resolveCandidate = async (url: string, referer?: string) => {
      const direct = await attempt(url, referer);
      if (direct) return direct;
      if (isSupplementary(url) || navigations >= 2 || Date.now() > deadline) return null;
      navigations++;
      const page = await loadPage(win, url, deadline, 25000);
      if (process.env.NEOREAD_PD_DEBUG)
        console.log("[pd] navigated", url.slice(0, 100), "downloaded=", !!page.downloaded, "final=", page.probe?.href?.slice(0, 120));
      if (page.downloaded) return { bytes: page.downloaded, finalUrl: url };
      const finalUrl = page.probe?.href;
      if (finalUrl && finalUrl !== url) {
        const got = await attempt(finalUrl, url);
        if (got) return got;
        const bytes = await downloadUrlWithSession(win, finalUrl, deadline);
        if (bytes) return { bytes, finalUrl };
      }
      return null;
    };

    // A direct PDF link can be fetched without rendering anything.
    if (landing && /\.pdf(?:$|[?#])/i.test(landing)) {
      const got = await resolveCandidate(landing);
      if (got) return finish(got, landing);
    }

    let probe: PageProbe | null = null;
    if (landing) {
      const page = await loadPage(win, landing, deadline, 40000);
      if (page.downloaded) return finishBytes(page.downloaded, landing);
      probe = page.probe;
      if (
        probe &&
        !probe.title &&
        !probe.text.trim() &&
        probe.href &&
        probe.href !== landing
      ) {
        const got =
          (await attempt(probe.href, landing)) ??
          (await downloadUrlWithSession(win, probe.href, deadline).then((bytes) =>
            bytes ? { bytes, finalUrl: probe!.href } : null,
          ));
        if (got) return finish(got, probe.href);
      }
    }

    // Links found on the rendered publisher page. Main article PDFs come
    // before supplementary files, which are only tried when nothing else works.
    const allCandidates = [...(probe?.urls ?? [])];
    const doi = target.doi || normalizeDoi(probe?.href || landing || "");
    if (doi) for (const guess of directPdfUrls(doi)) allCandidates.push({ url: guess, kind: "guess" });
    const ieee = ieeePdfUrl(probe?.href || landing || "");
    if (ieee) allCandidates.push({ url: ieee, kind: "guess" });
    const seen = new Set<string>();
    const unique = allCandidates.filter((c) => {
      if (seen.has(c.url)) return false;
      seen.add(c.url);
      return true;
    });
    unique.sort((a, b) => candidateScore(b) - candidateScore(a));
    if (process.env.NEOREAD_PD_DEBUG)
      console.log("[pd] candidates", JSON.stringify(unique.slice(0, 10).map((c) => [candidateScore(c), c.url.slice(0, 120)])));
    const primary = unique.filter((c) => !isSupplementary(c.url));
    const supplementary = unique.filter((c) => isSupplementary(c.url));
    for (const candidate of [...primary, ...supplementary]) {
      if (Date.now() > deadline) break;
      const got = await resolveCandidate(candidate.url, probe?.href || landing);
      if (got) return finish(got, candidate.url);
    }

    const challenged = probe && CHALLENGE_RE.test(`${probe.title}\n${probe.text.slice(0, 600)}`);
    if (challenged) {
      throw new Error(
        "出版商页面要求人机验证，自动下载没有通过。请在浏览器中打开该论文页面完成验证并下载 PDF，然后拖入 NeoRead。",
      );
    }
    throw new Error(
      "未能自动下载 PDF：出版商页面可能要求登录或机构未订阅该期刊。可在浏览器中打开论文页面下载后拖入 NeoRead。",
    );
  } finally {
    if (!win.isDestroyed()) win.destroy();
  }
}

function rank(kind: string) {
  switch (kind) {
    case "meta":
      return 0;
    case "link":
      return 1;
    case "el":
      return 2;
    default:
      return 3;
  }
}
