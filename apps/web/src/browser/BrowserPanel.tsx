import { useCallback, useEffect, useRef, useState } from "react";
import {
  ArrowLeft,
  ArrowRight,
  FileDown,
  Globe,
  Loader2,
  RotateCw,
  X,
} from "lucide-react";
import { Button } from "@neoread/ui/components/button";
import { Input } from "@neoread/ui/components/input";
import { toast } from "sonner";
import { t } from "../i18n";
import { refreshLibrary } from "../store";
import { useBrowserStore } from "./state";

interface NavState {
  url: string;
  title: string;
  loading: boolean;
  canGoBack: boolean;
  canGoForward: boolean;
  width: number;
  height: number;
}

const INITIAL_STATE: NavState = {
  url: "about:blank",
  title: "",
  loading: false,
  canGoBack: false,
  canGoForward: false,
  width: 1280,
  height: 860,
};

// Keep in sync with the Go server's viewport clamp. Larger remote viewports
// only cost software-render/JPEG time on the NAS; the CSS canvas scales to fit.
const MAX_REMOTE_WIDTH = 1600;
const MAX_REMOTE_HEIGHT = 1000;
// Binary frames start with three big-endian uint32s: seq, width, height.
const FRAME_HEADER_BYTES = 12;

interface PendingFrame {
  buffer: ArrayBuffer;
  width: number;
  height: number;
  seq: number;
}

type PanelStatus = "connecting" | "ready" | "error";

function modifiersOf(e: {
  altKey: boolean;
  ctrlKey: boolean;
  metaKey: boolean;
  shiftKey: boolean;
}) {
  return (
    (e.altKey ? 1 : 0) |
    (e.ctrlKey ? 2 : 0) |
    (e.metaKey ? 4 : 0) |
    (e.shiftKey ? 8 : 0)
  );
}

function mouseButton(button: number) {
  if (button === 1) return "middle";
  if (button === 2) return "right";
  return "left";
}

/**
 * Interactive mini browser. The page runs in the server's headless Chromium;
 * this component streams JPEG screencast frames onto a canvas and forwards
 * mouse/keyboard input. It is also where readers finish publisher human
 * verification so later automatic downloads pass.
 */
export function BrowserPanel() {
  const open = useBrowserStore((s) => s.open);
  const url = useBrowserStore((s) => s.url);
  const nonce = useBrowserStore((s) => s.nonce);
  const close = useBrowserStore((s) => s.close);
  if (!open) return null;
  return (
    <BrowserSession key="browser-session" requestedUrl={url} nonce={nonce} onClose={close} />
  );
}

function BrowserSession({
  requestedUrl,
  nonce,
  onClose,
}: {
  requestedUrl: string;
  nonce: number;
  onClose: () => void;
}) {
  const [status, setStatus] = useState<PanelStatus>("connecting");
  const [nav, setNav] = useState<NavState>(INITIAL_STATE);
  const [address, setAddress] = useState(requestedUrl || "");
  const [error, setError] = useState("");

  const wsRef = useRef<WebSocket | null>(null);
  const wrapRef = useRef<HTMLDivElement>(null);
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const addressRef = useRef<HTMLInputElement>(null);
  const editingRef = useRef(false);
  const viewportRef = useRef({ width: INITIAL_STATE.width, height: INITIAL_STATE.height });
  const sizeRef = useRef({ width: 0, height: 0 });
  const drawnSeqRef = useRef(0);
  const pendingFrameRef = useRef<PendingFrame | null>(null);
  const decodingRef = useRef(false);
  const bitmapCtxRef = useRef<ImageBitmapRenderingContext | null>(null);
  const moveRef = useRef<{
    x: number;
    y: number;
    buttons: number;
    modifiers: number;
  } | null>(null);
  const moveRafRef = useRef<number | null>(null);
  const pendingNavRef = useRef<string>("");
  const lastNonceRef = useRef(0);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;

  const send = useCallback((payload: Record<string, unknown>) => {
    const ws = wsRef.current;
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify(payload));
    }
  }, []);

  const applyResize = useCallback(() => {
    const el = wrapRef.current;
    if (!el) return;
    const width = Math.min(
      MAX_REMOTE_WIDTH,
      Math.max(320, Math.round(el.clientWidth)),
    );
    const height = Math.min(
      MAX_REMOTE_HEIGHT,
      Math.max(240, Math.round(el.clientHeight)),
    );
    if (width === sizeRef.current.width && height === sizeRef.current.height) return;
    sizeRef.current = { width, height };
    send({ type: "resize", width, height });
  }, [send]);

  // Decode each frame off the main thread and hand it straight to the canvas'
  // bitmap renderer. A frame that lands mid-decode replaces any older waiting
  // one, so a slow client skips ahead instead of replaying a backlog.
  const queueFrame = useCallback((buffer: ArrayBuffer) => {
    if (buffer.byteLength <= FRAME_HEADER_BYTES) return;
    const header = new DataView(buffer);
    const seq = header.getUint32(0);
    const width = header.getUint32(4);
    const height = header.getUint32(8);
    if (!width || !height) return;
    pendingFrameRef.current = { buffer, width, height, seq };
    if (decodingRef.current) return;
    decodingRef.current = true;
    void (async () => {
      try {
        while (pendingFrameRef.current) {
          const frame = pendingFrameRef.current;
          pendingFrameRef.current = null;
          try {
            const jpeg = new Blob(
              [new Uint8Array(frame.buffer, FRAME_HEADER_BYTES)],
              { type: "image/jpeg" },
            );
            const bitmap = await createImageBitmap(jpeg);
            if (frame.seq < drawnSeqRef.current) {
              bitmap.close();
              continue;
            }
            drawnSeqRef.current = frame.seq;
            viewportRef.current = { width: frame.width, height: frame.height };
            const canvas = canvasRef.current;
            if (!canvas) {
              bitmap.close();
              continue;
            }
            if (canvas.width !== frame.width || canvas.height !== frame.height) {
              canvas.width = frame.width;
              canvas.height = frame.height;
            }
            const bitmapCtx = bitmapCtxRef.current;
            if (bitmapCtx) {
              bitmapCtx.transferFromImageBitmap(bitmap);
            } else {
              const ctx = canvas.getContext("2d");
              if (ctx) ctx.drawImage(bitmap, 0, 0, frame.width, frame.height);
              bitmap.close();
            }
          } catch {
            // Ignore one undecodable frame; the next one will paint.
          }
        }
      } finally {
        decodingRef.current = false;
      }
    })();
  }, []);

  // Mouse moves are coalesced to one per animation frame; when the socket is
  // busy with frames, moves are dropped so clicks and keys stay responsive.
  const queueMouseMove = useCallback(
    (x: number, y: number, buttons: number, modifiers: number) => {
      moveRef.current = { x, y, buttons, modifiers };
      if (moveRafRef.current !== null) return;
      moveRafRef.current = requestAnimationFrame(() => {
        moveRafRef.current = null;
        const move = moveRef.current;
        moveRef.current = null;
        if (!move) return;
        const ws = wsRef.current;
        if (!ws || ws.readyState !== WebSocket.OPEN) return;
        if (ws.bufferedAmount > 256 * 1024) return;
        ws.send(
          JSON.stringify({
            type: "mouse",
            event: "mouseMoved",
            x: move.x,
            y: move.y,
            button: "none",
            buttons: move.buttons,
            modifiers: move.modifiers,
          }),
        );
      });
    },
    [],
  );

  // Prefer the zero-copy bitmap renderer; fall back to 2D on older browsers.
  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    try {
      bitmapCtxRef.current = canvas.getContext("bitmaprenderer");
    } catch {
      bitmapCtxRef.current = null;
    }
  }, []);

  useEffect(
    () => () => {
      pendingFrameRef.current = null;
      if (moveRafRef.current !== null) {
        cancelAnimationFrame(moveRafRef.current);
        moveRafRef.current = null;
      }
    },
    [],
  );

  // Connection lifecycle.
  useEffect(() => {
    let disposed = false;
    let retries = 0;
    let retryTimer: number | undefined;
    const connect = () => {
      if (disposed) return;
      setStatus("connecting");
      const token = sessionStorage.getItem("neoread-session") || "";
      const proto = location.protocol === "https:" ? "wss:" : "ws:";
      const socket = new WebSocket(
        `${proto}//${location.host}/api/browser/ws?token=${encodeURIComponent(token)}`,
      );
      socket.binaryType = "arraybuffer";
      wsRef.current = socket;
      socket.onopen = () => {
        if (disposed) return;
        retries = 0;
        setStatus("ready");
        setError("");
        applyResize();
        send({ type: "state" });
        const target = pendingNavRef.current;
        pendingNavRef.current = "";
        if (target) send({ type: "navigate", url: target });
      };
      socket.onmessage = (event) => {
        if (disposed) return;
        if (typeof event.data !== "string") {
          if (event.data instanceof ArrayBuffer) queueFrame(event.data);
          return;
        }
        let msg: Record<string, unknown>;
        try {
          msg = JSON.parse(event.data);
        } catch {
          return;
        }
        if (msg.type === "state") {
          const next: NavState = {
            url: (msg.url as string) || "about:blank",
            title: (msg.title as string) || "",
            loading: Boolean(msg.loading),
            canGoBack: Boolean(msg.canGoBack),
            canGoForward: Boolean(msg.canGoForward),
            width: Number(msg.width) || INITIAL_STATE.width,
            height: Number(msg.height) || INITIAL_STATE.height,
          };
          setNav(next);
          if (!editingRef.current) {
            setAddress(next.url === "about:blank" ? "" : next.url);
          }
        } else if (msg.type === "error") {
          const message = String(msg.message || "");
          if (message) toast.error(message);
        } else if (msg.type === "imported") {
          const title = String(msg.title || msg.name || "");
          toast.success(
            title ? t("已导入论文库：{{title}}", { title }) : t("已导入论文库"),
          );
          void refreshLibrary().catch(() => {});
        }
      };
      socket.onclose = () => {
        if (disposed) return;
        if (retries < 4) {
          retries += 1;
          setStatus("connecting");
          retryTimer = window.setTimeout(connect, 800 * retries);
        } else {
          setStatus("error");
          setError(t("无法连接内置浏览器，请确认服务端已安装 Chromium"));
        }
      };
      socket.onerror = () => {};
    };
    connect();
    return () => {
      disposed = true;
      if (retryTimer !== undefined) window.clearTimeout(retryTimer);
      wsRef.current?.close();
      wsRef.current = null;
    };
  }, [applyResize, queueFrame, send]);

  // Requested URL changes (including the first open).
  useEffect(() => {
    if (nonce === lastNonceRef.current) return;
    lastNonceRef.current = nonce;
    const target = requestedUrl.trim();
    if (!target) return;
    setAddress(target);
    if (wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
      send({ type: "navigate", url: target });
    } else {
      pendingNavRef.current = target;
    }
  }, [nonce, requestedUrl, send]);

  // Keep the remote viewport equal to the canvas box.
  useEffect(() => {
    const el = wrapRef.current;
    if (!el) return;
    let timer: number | undefined;
    const observer = new ResizeObserver(() => {
      if (timer !== undefined) window.clearTimeout(timer);
      timer = window.setTimeout(applyResize, 160);
    });
    observer.observe(el);
    applyResize();
    return () => {
      observer.disconnect();
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [applyResize]);

  // Wheel must be non-passive to stop the library behind the panel scrolling.
  useEffect(() => {
    const el = wrapRef.current;
    if (!el) return;
    const onWheel = (e: WheelEvent) => {
      e.preventDefault();
      const coords = clientToPage(e.clientX, e.clientY);
      if (!coords) return;
      send({
        type: "mouse",
        event: "mouseWheel",
        x: coords.x,
        y: coords.y,
        deltaX: e.deltaX,
        deltaY: e.deltaY,
        modifiers: modifiersOf(e),
      });
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [send]);

  // clientToPage reads refs only; stable across renders.
  const clientToPage = (clientX: number, clientY: number) => {
    const canvas = canvasRef.current;
    if (!canvas) return null;
    const rect = canvas.getBoundingClientRect();
    if (!rect.width || !rect.height) return null;
    const vp = viewportRef.current;
    return {
      x: Math.round(((clientX - rect.left) / rect.width) * vp.width * 100) / 100,
      y: Math.round(((clientY - rect.top) / rect.height) * vp.height * 100) / 100,
    };
  };

  const navigate = () => {
    const target = address.trim();
    if (!target) return;
    editingRef.current = false;
    addressRef.current?.blur();
    send({ type: "navigate", url: target });
    wrapRef.current?.focus();
  };

  const onMouseDown = (e: React.MouseEvent<HTMLCanvasElement>) => {
    e.preventDefault();
    wrapRef.current?.focus();
    const coords = clientToPage(e.clientX, e.clientY);
    if (!coords) return;
    send({
      type: "mouse",
      event: "mousePressed",
      x: coords.x,
      y: coords.y,
      button: mouseButton(e.button),
      clickCount: e.detail || 1,
      modifiers: modifiersOf(e),
    });
  };

  const onMouseUp = (e: React.MouseEvent<HTMLCanvasElement>) => {
    e.preventDefault();
    const coords = clientToPage(e.clientX, e.clientY);
    if (!coords) return;
    send({
      type: "mouse",
      event: "mouseReleased",
      x: coords.x,
      y: coords.y,
      button: mouseButton(e.button),
      clickCount: e.detail || 1,
      modifiers: modifiersOf(e),
    });
  };

  const onMouseMove = (e: React.MouseEvent<HTMLCanvasElement>) => {
    const coords = clientToPage(e.clientX, e.clientY);
    if (!coords) return;
    queueMouseMove(coords.x, coords.y, e.buttons, modifiersOf(e));
  };

  const onContextMenu = (e: React.MouseEvent<HTMLCanvasElement>) => {
    e.preventDefault();
    const coords = clientToPage(e.clientX, e.clientY);
    if (!coords) return;
    send({ type: "mouse", event: "mousePressed", x: coords.x, y: coords.y, button: "right", clickCount: 1, modifiers: modifiersOf(e) });
    send({ type: "mouse", event: "mouseReleased", x: coords.x, y: coords.y, button: "right", clickCount: 1, modifiers: modifiersOf(e) });
  };

  const onKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    // Let the paste event fire so clipboard text can be inserted as-is.
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "v") return;
    e.preventDefault();
    e.stopPropagation();
    let text = "";
    if (e.key === "Enter") text = "\r";
    else if (e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) text = e.key;
    send({
      type: "key",
      event: "keyDown",
      key: e.key,
      code: e.code,
      text,
      windowsVirtualKeyCode: e.keyCode,
      modifiers: modifiersOf(e),
    });
  };

  const onKeyUp = (e: React.KeyboardEvent<HTMLDivElement>) => {
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "v") return;
    e.preventDefault();
    e.stopPropagation();
    send({
      type: "key",
      event: "keyUp",
      key: e.key,
      code: e.code,
      windowsVirtualKeyCode: e.keyCode,
      modifiers: modifiersOf(e),
    });
  };

  const onPaste = (e: React.ClipboardEvent<HTMLDivElement>) => {
    e.preventDefault();
    const text = e.clipboardData.getData("text/plain");
    if (text) send({ type: "insertText", text });
  };

  const blank = nav.url === "about:blank" || nav.url === "";
  const loading = nav.loading;

  return (
    <div
      className="fixed inset-0 z-[120] flex items-center justify-center bg-black/45 p-3 backdrop-blur-[2px]"
      role="dialog"
      aria-modal="true"
      aria-label={t("内置浏览器")}
    >
      <div className="flex h-[92vh] w-[min(1320px,97vw)] flex-col overflow-hidden rounded-xl border border-border bg-card text-card-foreground shadow-2xl">
        <header className="flex items-center gap-1.5 border-b border-border px-3 py-2">
          <Button
            variant="ghost"
            size="icon"
            className="size-8"
            title={t("后退")}
            aria-label={t("后退")}
            disabled={!nav.canGoBack}
            onClick={() => send({ type: "back" })}
          >
            <ArrowLeft className="size-4" />
          </Button>
          <Button
            variant="ghost"
            size="icon"
            className="size-8"
            title={t("前进")}
            aria-label={t("前进")}
            disabled={!nav.canGoForward}
            onClick={() => send({ type: "forward" })}
          >
            <ArrowRight className="size-4" />
          </Button>
          <Button
            variant="ghost"
            size="icon"
            className="size-8"
            title={loading ? t("停止加载") : t("刷新")}
            aria-label={loading ? t("停止加载") : t("刷新")}
            onClick={() => send({ type: loading ? "stop" : "reload" })}
          >
            {loading ? (
              <X className="size-4" />
            ) : (
              <RotateCw className="size-4" />
            )}
          </Button>
          <form
            className="flex min-w-0 flex-1 items-center"
            onSubmit={(e) => {
              e.preventDefault();
              navigate();
            }}
          >
            <div className="relative w-full">
              <Globe className="pointer-events-none absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input
                ref={addressRef}
                className="h-8 pr-8 pl-8 text-sm"
                aria-label={t("网址或搜索内容")}
                placeholder={t("输入网址或搜索内容，回车打开")}
                value={address}
                spellCheck={false}
                onFocus={() => {
                  editingRef.current = true;
                }}
                onBlur={() => {
                  editingRef.current = false;
                  setAddress(nav.url === "about:blank" ? "" : nav.url);
                }}
                onChange={(e) => setAddress(e.target.value)}
              />
              {loading && (
                <Loader2 className="absolute top-1/2 right-2.5 size-4 -translate-y-1/2 animate-spin text-muted-foreground" />
              )}
            </div>
          </form>
          <Button
            variant="outline"
            size="sm"
            className="h-8 shrink-0 gap-1.5"
            title={t("把当前页面上的 PDF 导入论文库")}
            onClick={() => send({ type: "import" })}
          >
            <FileDown className="size-4" />
            <span className="hidden sm:inline">{t("导入 PDF")}</span>
          </Button>
          <Button
            variant="ghost"
            size="icon"
            className="size-8"
            title={t("关闭浏览器")}
            aria-label={t("关闭浏览器")}
            onClick={onClose}
          >
            <X className="size-4" />
          </Button>
        </header>
        <div
          ref={wrapRef}
          tabIndex={0}
          className="relative flex-1 overflow-hidden bg-white outline-none select-none focus:outline-none"
          onKeyDown={onKeyDown}
          onKeyUp={onKeyUp}
          onPaste={onPaste}
        >
          <canvas
            ref={canvasRef}
            className="block h-full w-full cursor-default"
            width={INITIAL_STATE.width}
            height={INITIAL_STATE.height}
            onMouseDown={onMouseDown}
            onMouseUp={onMouseUp}
            onMouseMove={onMouseMove}
            onContextMenu={onContextMenu}
          />
          {blank && status === "ready" && (
            <div className="pointer-events-none absolute inset-0 flex flex-col items-center justify-center gap-2 bg-white text-center text-neutral-500">
              <Globe className="size-10 opacity-40" />
              <p className="text-base font-medium text-neutral-700">
                {t("在内置浏览器中打开任意网页")}
              </p>
              <p className="max-w-md text-sm leading-relaxed">
                {t("在地址栏输入网址或搜索内容。遇到出版商人机验证时，可在这里完成验证，再回到导入窗口重新导入论文。")}
              </p>
            </div>
          )}
          {status === "connecting" && (
            <div className="absolute inset-0 flex flex-col items-center justify-center gap-2 bg-white/90 text-sm text-neutral-500">
              <Loader2 className="size-5 animate-spin" />
              {t("正在连接内置浏览器…")}
            </div>
          )}
          {status === "error" && (
            <div className="absolute inset-0 flex flex-col items-center justify-center gap-2 bg-white/95 px-6 text-center text-sm text-neutral-600">
              <p>{error || t("无法连接内置浏览器，请确认服务端已安装 Chromium")}</p>
            </div>
          )}
        </div>
        <footer className="flex items-center justify-between gap-3 border-t border-border px-3 py-1.5 text-xs text-muted-foreground">
          <span className="min-w-0 truncate">
            {nav.title || (blank ? t("空白页") : nav.url)}
          </span>
          <span className="hidden shrink-0 sm:inline">
            {t("网页在 NAS 上运行；可用 Ctrl+V 粘贴，验证通过后回到导入窗口重试")}
          </span>
        </footer>
      </div>
    </div>
  );
}
