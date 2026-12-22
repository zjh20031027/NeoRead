package neoread

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// The built-in browser is a headless Chromium controlled over the DevTools
// protocol. It backs two features in the web build:
//
//   - an interactive browser panel streamed to the reader's own browser
//     (screencast frames down, mouse/keyboard events up), and
//   - the server-side paper downloader that loads publisher pages with a real
//     browser session so bot challenges and subscription cookies work on the
//     same network as the server.
//
// The browser is started lazily on first use under the library directory so
// cookies (publisher entitlements, challenge clearance) persist across
// restarts.

const (
	defaultViewportWidth  = 1280
	defaultViewportHeight = 860
	// Remote views larger than this cost software rasterisation/JPEG time
	// exponentially on NAS-class CPUs while adding little legibility on screen.
	maxViewportWidth  = 1600
	maxViewportHeight = 1000
	// A short gap between screencast acks caps the stream near 30 fps and keeps
	// software rendering from pegging every core during animations.
	screencastAckInterval = 33 * time.Millisecond
)

type browserManager struct {
	root      string
	srv       *Server
	mu        sync.Mutex
	proc      *exec.Cmd
	debugPort int
	profile   string
	bin       string
	args      []string
	version   string
	diagMu    sync.Mutex
	stderr    []string
	startErr  error
	view      *browserView
	worker    *cdpPage
	closed    bool
}

func newBrowserManager(root string) *browserManager {
	b := &browserManager{root: root}
	if value := os.Getenv("NEOREAD_BROWSER_PROFILE"); value != "" {
		b.profile = value
	} else {
		b.profile = filepath.Join(root, ".browser")
	}
	return b
}

// findBrowserBinary locates a Chromium-family executable. NEOREAD_BROWSER_BIN
// overrides the search; the container image points it at /usr/bin/chromium.
func findBrowserBinary() string {
	if value := strings.TrimSpace(os.Getenv("NEOREAD_BROWSER_BIN")); value != "" {
		return value
	}
	var candidates []string
	if runtime.GOOS == "windows" {
		for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LOCALAPPDATA")} {
			if base == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"),
			)
		}
	} else {
		candidates = append(candidates,
			"/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/bin/google-chrome", "/usr/bin/google-chrome-stable",
			"/snap/bin/chromium", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		)
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "msedge", "chrome"} {
		if found, err := exec.LookPath(name); err == nil {
			candidates = append(candidates, found)
		}
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func chromeUserAgent(major string) string {
	if major == "" {
		major = "131"
	}
	return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + major + ".0.0.0 Safari/537.36"
}

// launchArgs builds the Chromium command line. Headless mode keeps no window;
// the profile directory holds cookies and challenge clearance for the server.
func (b *browserManager) launchArgs() []string {
	args := []string{
		"--headless=new",
		"--remote-debugging-port=0",
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + b.profile,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-gpu",
		"--hide-scrollbars",
		"--mute-audio",
		"--disable-dev-shm-usage",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--disable-features=Translate,TranslateUI,MediaRouter,OptimizationHints,AutomationControlled,msEdgeFirstRunExperience",
		"--disable-blink-features=AutomationControlled",
		"--password-store=basic",
		"--use-mock-keychain",
		"--window-size=1280,900",
		"--lang=zh-CN",
		"--user-agent=" + chromeUserAgent(""),
	}
	// Chromium refuses its sandbox as root (the container runs as root) or
	// where user namespaces are unavailable.
	if runtime.GOOS == "linux" && (os.Geteuid() == 0 || os.Getenv("NEOREAD_BROWSER_NO_SANDBOX") == "1") {
		args = append(args, "--no-sandbox")
	}
	// Edge relaunches itself de-elevated when started from an elevated process;
	// the relaunch moves the profile to a temp directory and drops the DevTools
	// port, so an externally controlled instance must opt out.
	if runtime.GOOS == "windows" {
		args = append(args, "--do-not-de-elevate")
	}
	if extra := strings.TrimSpace(os.Getenv("NEOREAD_BROWSER_ARGS")); extra != "" {
		args = append(args, strings.Fields(extra)...)
	}
	return args
}

func (b *browserManager) remember(line string) {
	b.diagMu.Lock()
	defer b.diagMu.Unlock()
	b.stderr = append(b.stderr, line)
	if len(b.stderr) > 40 {
		b.stderr = b.stderr[len(b.stderr)-40:]
	}
}

func (b *browserManager) diagnostics() string {
	b.diagMu.Lock()
	lines := strings.TrimSpace(strings.Join(b.stderr, "\n"))
	b.diagMu.Unlock()
	if len(lines) > 800 {
		lines = lines[len(lines)-800:]
	}
	return lines
}

var devtoolsLine = regexp.MustCompile(`DevTools listening on (ws://\S+)`)

// ensure starts the browser when needed and returns its DevTools port.
func (b *browserManager) ensure(ctx context.Context) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.proc != nil && b.debugPort != 0 {
		return b.debugPort, nil
	}
	if b.bin == "" {
		b.bin = findBrowserBinary()
	}
	if b.bin == "" {
		return 0, errors.New("未找到 Chromium/Chrome 浏览器，请在设置中通过环境变量 NEOREAD_BROWSER_BIN 指定可执行文件路径")
	}
	if err := os.MkdirAll(b.profile, 0o755); err != nil {
		return 0, fmt.Errorf("无法创建浏览器配置目录：%w", err)
	}
	// A stale lock or port file from a killed container must not fool the probe.
	_ = os.Remove(filepath.Join(b.profile, "SingletonLock"))
	portFile := filepath.Join(b.profile, "DevToolsActivePort")
	_ = os.Remove(portFile)
	b.args = b.launchArgs()
	cmd := exec.Command(b.bin, b.args...)
	cmd.Env = os.Environ()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return 0, err
	}
	cmd.Stdout = io.Discard
	b.diagMu.Lock()
	b.stderr = nil
	b.diagMu.Unlock()
	b.startErr = nil
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("无法启动浏览器：%w", err)
	}
	b.proc = cmd
	portCh := make(chan int, 1)
	exitCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stderr)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			b.remember(line)
			if m := devtoolsLine.FindStringSubmatch(line); m != nil {
				if u, e := url.Parse(m[1]); e == nil {
					if p, e2 := parsePort(u.Port()); e2 == nil {
						select {
						case portCh <- p:
						default:
						}
					}
				}
			}
		}
	}()
	go func() {
		exitCh <- cmd.Wait()
	}()
	// Chromium announces the DevTools endpoint on stderr and also writes it to
	// DevToolsActivePort; polling both tolerates either channel being delayed.
	readPortFile := func() int {
		data, err := os.ReadFile(portFile)
		if err != nil {
			return 0
		}
		line := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
		p, err := strconv.Atoi(line)
		if err != nil {
			return 0
		}
		return p
	}
	port := 0
	startedAt := time.Now()
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	for port == 0 {
		select {
		case port = <-portCh:
		case err := <-exitCh:
			b.proc = nil
			return 0, fmt.Errorf("浏览器进程提前退出：%v %s", err, b.diagnostics())
		case <-ticker.C:
			if p := readPortFile(); p > 0 {
				port = p
			}
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			b.proc = nil
			return 0, ctx.Err()
		}
		if port == 0 && time.Since(startedAt) > 25*time.Second {
			_ = cmd.Process.Kill()
			<-exitCh
			b.proc = nil
			return 0, fmt.Errorf("浏览器未返回调试端口：%s", b.diagnostics())
		}
	}
	// Wait for the HTTP endpoint to answer before handing out the port.
	deadline := time.Now().Add(15 * time.Second)
	for {
		reqCtx, cancelReq := context.WithTimeout(ctx, 2*time.Second)
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/version", port), nil)
		client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
		resp, err := client.Do(req)
		cancelReq()
		if err == nil {
			var info struct {
				Browser string `json:"Browser"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&info)
			resp.Body.Close()
			if m := regexp.MustCompile(`(\d+)\.`).FindStringSubmatch(info.Browser); m != nil {
				b.version = m[1]
			}
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-exitCh
			b.proc = nil
			return 0, fmt.Errorf("浏览器调试端口无响应：%s", b.diagnostics())
		}
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			b.proc = nil
			return 0, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	b.debugPort = port
	b.exitErrWatcher(cmd, exitCh)
	return port, nil
}

// exitErrWatcher clears state when the browser exits on its own.
func (b *browserManager) exitErrWatcher(cmd *exec.Cmd, exitCh chan error) {
	go func() {
		err := <-exitCh
		b.mu.Lock()
		if b.proc == cmd {
			b.proc = nil
			b.debugPort = 0
			b.view = nil
			b.worker = nil
			if err != nil {
				b.startErr = err
			}
		}
		b.mu.Unlock()
	}()
}

func parsePort(value string) (int, error) {
	var p int
	if _, err := fmt.Sscanf(value, "%d", &p); err != nil {
		return 0, err
	}
	return p, nil
}

// newPage creates a new tab through the DevTools HTTP endpoint and connects to
// its WebSocket.
func (b *browserManager) newPage(ctx context.Context) (*cdpPage, error) {
	port, err := b.ensure(ctx)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/json/new?about:blank", port)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, nil)
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != 200 {
		if resp != nil {
			resp.Body.Close()
		}
		// Older Chromium accepted GET for /json/new.
		req, _ = http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		resp, err = client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("无法创建浏览器页面：%w", err)
		}
	}
	defer resp.Body.Close()
	var target struct {
		ID                   string `json:"id"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&target); err != nil {
		return nil, fmt.Errorf("浏览器页面信息无效：%w", err)
	}
	if target.WebSocketDebuggerURL == "" {
		return nil, errors.New("浏览器未返回页面调试地址")
	}
	conn, err := dialCDP(target.WebSocketDebuggerURL)
	if err != nil {
		return nil, fmt.Errorf("无法连接浏览器页面：%w", err)
	}
	page := &cdpPage{id: target.ID, conn: conn}
	initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = page.Call(initCtx, "Page.enable", nil, nil)
	_ = page.Call(initCtx, "Runtime.enable", nil, nil)
	_ = page.Call(initCtx, "Network.enable", nil, nil)
	b.applyUserAgent(initCtx, page)
	return page, nil
}

// applyUserAgent presents a regular Windows Chrome: headless Chromium's own
// user agent and client hints are rejected by publisher bot protection.
func (b *browserManager) applyUserAgent(ctx context.Context, page *cdpPage) {
	major := b.version
	if major == "" {
		major = "131"
	}
	ua := chromeUserAgent(major)
	full := major + ".0.0.0"
	brands := []map[string]string{
		{"brand": "Not?A_Brand", "version": "24"},
		{"brand": "Chromium", "version": major},
		{"brand": "Google Chrome", "version": major},
	}
	err := page.Call(ctx, "Network.setUserAgentOverride", map[string]any{
		"userAgent":      ua,
		"acceptLanguage": "en-US,en;q=0.9,zh-CN;q=0.8,zh;q=0.7",
		"platform":       "Win32",
		"userAgentMetadata": map[string]any{
			"brands":          brands,
			"fullVersionList": []map[string]string{{"brand": "Not?A_Brand", "version": "24.0.0.0"}, {"brand": "Chromium", "version": full}, {"brand": "Google Chrome", "version": full}},
			"fullVersion":     full,
			"platform":        "Windows",
			"platformVersion": "10.0.0",
			"architecture":    "x86_64",
			"model":           "",
			"mobile":          false,
			"bitness":         "64",
			"wow64":           false,
		},
	}, nil)
	if err != nil {
		// Older Chromium without userAgentMetadata still accepts the UA string.
		_ = page.Call(ctx, "Network.setUserAgentOverride", map[string]any{"userAgent": ua, "acceptLanguage": "en-US,en;q=0.9,zh-CN;q=0.8,zh;q=0.7"}, nil)
	}
}

// workerPage returns the shared page used for server-side paper downloads.
func (b *browserManager) workerPage(ctx context.Context) (*cdpPage, error) {
	b.mu.Lock()
	if b.worker != nil {
		if !pageClosed(b.worker) {
			p := b.worker
			b.mu.Unlock()
			return p, nil
		}
		b.worker = nil
	}
	b.mu.Unlock()
	page, err := b.newPage(ctx)
	if err != nil {
		return nil, err
	}
	_ = page.Call(ctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}, nil)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.worker != nil && !pageClosed(b.worker) {
		_ = page.conn.Close()
		return b.worker, nil
	}
	b.worker = page
	return page, nil
}

func pageClosed(p *cdpPage) bool {
	select {
	case <-p.conn.Closed():
		return true
	default:
		return false
	}
}

// viewPage returns the interactive page shown in the browser panel.
func (b *browserManager) viewPage(ctx context.Context) (*browserView, error) {
	b.mu.Lock()
	if v := b.view; v != nil {
		if !pageClosed(v.page) {
			b.mu.Unlock()
			return v, nil
		}
		b.view = nil
	}
	b.mu.Unlock()
	page, err := b.newPage(ctx)
	if err != nil {
		return nil, err
	}
	v := newBrowserView(page)
	v.srv = b.srv
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.view != nil {
		if !pageClosed(b.view.page) {
			_ = page.conn.Close()
			return b.view, nil
		}
		b.view = nil
	}
	if err := v.install(ctx); err != nil {
		_ = page.conn.Close()
		return nil, err
	}
	b.view = v
	return v, nil
}

// Stop kills the browser process (called when the server shuts down).
func (b *browserManager) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.proc != nil && b.proc.Process != nil {
		_ = b.proc.Process.Kill()
		b.proc = nil
		b.debugPort = 0
	}
	b.view = nil
	b.worker = nil
}

// ---------- interactive view ----------

type browserViewState struct {
	URL          string `json:"url"`
	Title        string `json:"title"`
	Loading      bool   `json:"loading"`
	CanGoBack    bool   `json:"canGoBack"`
	CanGoForward bool   `json:"canGoForward"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
}

type browserStateMessage struct {
	Type string `json:"type"`
	browserViewState
}

// browserFrame is one decoded screencast JPEG. It is ack-gated: Chromium does
// not render the next frame until every subscriber has either written this one
// to its socket or dropped it, which keeps slow links low-latency (no backlog
// of stale frames) and lets idle pages stay completely quiet.
type browserFrame struct {
	sessionID int
	seq       uint32
	width     int
	height    int
	jpeg      []byte

	// Guarded by browserView.mu.
	pending int // subscribers that have not finished with the frame yet
	acked   bool
}

type pendingFrame struct {
	frame   *browserFrame
	waitAck bool // false for replays of the last frame to late joiners
}

type browserSubscriber struct {
	ctrl    chan []byte // JSON text messages (state, errors)
	wake    chan struct{}
	pending *pendingFrame // guarded by browserView.mu
}

type browserView struct {
	page   *cdpPage
	srv    *Server
	width  int
	height int

	mu        sync.Mutex
	subs      map[int]*browserSubscriber
	nextSub   int
	lastFrame *browserFrame
	awaiting  *browserFrame // the single frame Chromium waits on an ack for
	state     browserViewState
	started   bool
	loading   bool
	frameSeq  atomic.Uint32

	ackMu   sync.Mutex // paces acks to screencastAckInterval
	lastAck time.Time
}

func newBrowserView(page *cdpPage) *browserView {
	return &browserView{
		page:   page,
		width:  defaultViewportWidth,
		height: defaultViewportHeight,
		subs:   map[int]*browserSubscriber{},
		state:  browserViewState{URL: "about:blank", Width: defaultViewportWidth, Height: defaultViewportHeight},
	}
}

// focus marks the page visible and focused. Headless Chromium otherwise
// reports visibilityState "hidden" once the panel has been idle and stops
// producing screencast frames until it is focused again.
func (v *browserView) focus(ctx context.Context) {
	_ = v.page.Call(ctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}, nil)
	_ = v.page.Call(ctx, "Page.bringToFront", nil, nil)
}

// install wires CDP events into the broadcast hub. It runs once per page.
func (v *browserView) install(ctx context.Context) error {
	if err := v.page.SetViewport(ctx, v.width, v.height); err != nil {
		return err
	}
	v.focus(ctx)
	// Decode and fan out off the CDP read loop so input replies never queue
	// behind a large frame.
	v.page.conn.On("Page.screencastFrame", func(params json.RawMessage) {
		go v.handleScreencastFrame(params)
	})
	refresh := func(params json.RawMessage) {
		go v.refreshState()
	}
	v.page.conn.On("Page.frameNavigated", func(params json.RawMessage) {
		var ev struct {
			Frame struct {
				ParentID string `json:"parentId"`
				URL      string `json:"url"`
			} `json:"frame"`
		}
		if json.Unmarshal(params, &ev) == nil && ev.Frame.ParentID != "" {
			return
		}
		go v.refreshState()
		if ev.Frame.URL != "" && looksLikePDFURL(ev.Frame.URL) {
			v.autoImport()
		}
	})
	v.page.conn.On("Page.loadEventFired", func(json.RawMessage) {
		v.mu.Lock()
		v.loading = false
		v.mu.Unlock()
		go func() {
			v.refreshState()
			v.autoImport()
			// Client-rendered article pages sometimes expose their PDF link a
			// moment after the load event; try once more shortly after.
			time.AfterFunc(6*time.Second, v.autoImport)
		}()
	})
	v.page.conn.On("Page.frameStartedLoading", func(json.RawMessage) {
		v.mu.Lock()
		v.loading = true
		v.mu.Unlock()
		go v.emitLoading()
	})
	v.page.conn.On("Page.frameStoppedLoading", func(json.RawMessage) {
		v.mu.Lock()
		v.loading = false
		v.mu.Unlock()
		go v.refreshState()
	})
	v.page.conn.On("Page.navigatedWithinDocument", refresh)
	v.page.conn.On("Page.frameResized", refresh)
	return nil
}

func (v *browserView) emitLoading() {
	v.mu.Lock()
	st := v.state
	st.Loading = v.loading
	st.Width, st.Height = v.width, v.height
	v.mu.Unlock()
	v.sendState(st)
}

func (v *browserView) sendState(st browserViewState) {
	msg, err := json.Marshal(browserStateMessage{Type: "state", browserViewState: st})
	if err == nil {
		v.broadcast(msg)
	}
}

// handleScreencastFrame decodes one CDP screencast frame and hands it to all
// panel clients. Acking is deferred until delivery (see frameConsumed).
func (v *browserView) handleScreencastFrame(params json.RawMessage) {
	var ev struct {
		Data     string `json:"data"`
		Metadata struct {
			DeviceWidth  float64 `json:"deviceWidth"`
			DeviceHeight float64 `json:"deviceHeight"`
		} `json:"metadata"`
		SessionID int `json:"sessionId"`
	}
	if json.Unmarshal(params, &ev) != nil || ev.Data == "" {
		return
	}
	jpeg, err := base64.StdEncoding.DecodeString(ev.Data)
	if err != nil {
		v.ackScreencast(ev.SessionID)
		return
	}
	f := &browserFrame{
		sessionID: ev.SessionID,
		seq:       v.frameSeq.Add(1),
		width:     int(ev.Metadata.DeviceWidth + 0.5),
		height:    int(ev.Metadata.DeviceHeight + 0.5),
		jpeg:      jpeg,
	}
	v.deliverFrame(f)
}

// deliverFrame puts a fresh frame into every subscriber's single pending slot.
// Older un-written frames are dropped instead of queued: a slow client then
// always receives the newest picture rather than replaying stale history.
// With no subscribers attached the frame is held un-acked, which pauses
// Chromium's screencast at zero cost until the next panel connects.
func (v *browserView) deliverFrame(f *browserFrame) {
	v.mu.Lock()
	v.lastFrame = f
	v.awaiting = f
	if len(v.subs) == 0 {
		v.mu.Unlock()
		return
	}
	f.pending = len(v.subs)
	var superseded []*browserFrame
	for _, sub := range v.subs {
		if sub.pending != nil {
			if sub.pending.waitAck && sub.pending.frame != nil && sub.pending.frame != f {
				superseded = append(superseded, sub.pending.frame)
			}
			sub.pending = nil
		}
		sub.pending = &pendingFrame{frame: f, waitAck: true}
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
	v.mu.Unlock()
	for _, old := range superseded {
		v.frameConsumed(old)
	}
}

// frameConsumed reports that one subscriber finished with f (written, failed
// or dropped). The CDP ack is sent once every subscriber has reported back,
// unless nobody is watching any more, in which case the stream stays paused
// until a panel subscribes again.
func (v *browserView) frameConsumed(f *browserFrame) {
	v.mu.Lock()
	if f.pending > 0 {
		f.pending--
	}
	ack := false
	if f.pending == 0 && !f.acked && len(v.subs) > 0 {
		f.acked = true
		if v.awaiting == f {
			v.awaiting = nil
		}
		ack = true
	}
	v.mu.Unlock()
	if ack {
		v.ackScreencast(f.sessionID)
	}
}

// resumeAwaitingLocked releases a frame that was parked while no panel was
// attached. Caller must hold v.mu and ack the returned frame after unlocking.
func (v *browserView) resumeAwaitingLocked() *browserFrame {
	f := v.awaiting
	if f == nil || f.acked || f.pending > 0 {
		return nil
	}
	f.acked = true
	v.awaiting = nil
	return f
}

// ackScreencast releases Chromium for the next frame, capped near 30 fps so
// continuous animations cannot saturate the server's CPU.
func (v *browserView) ackScreencast(sessionID int) {
	v.ackMu.Lock()
	now := time.Now()
	at := now
	if next := v.lastAck.Add(screencastAckInterval); next.After(at) {
		at = next
	}
	v.lastAck = at
	delay := time.Until(at)
	v.ackMu.Unlock()
	call := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = v.page.Call(ctx, "Page.screencastFrameAck", map[string]any{"sessionId": sessionID}, nil)
	}
	if delay <= 0 {
		go call()
	} else {
		time.AfterFunc(delay, call)
	}
}

// refreshState reads the current URL/title from the page and pushes it to all
// panel clients. It never runs on the CDP read loop.
func (v *browserView) refreshState() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	v.mu.Lock()
	loading := v.loading
	width, height := v.width, v.height
	v.mu.Unlock()
	st := browserViewState{Loading: loading, Width: width, Height: height}
	h, err := v.page.History(ctx)
	if err == nil && h.CurrentIndex >= 0 && h.CurrentIndex < len(h.Entries) {
		entry := h.Entries[h.CurrentIndex]
		st.URL = entry.URL
		st.Title = entry.Title
		st.CanGoBack = h.CurrentIndex > 0
		st.CanGoForward = h.CurrentIndex < len(h.Entries)-1
	}
	if st.URL == "" || st.URL == "about:blank" {
		if loc, err := v.page.Location(ctx); err == nil {
			if st.URL == "" || loc != "" {
				st.URL = loc
			}
		}
	}
	if st.Title == "" {
		var title string
		if err := v.page.Evaluate(ctx, "document.title || ''", false, &title); err == nil {
			st.Title = title
		}
	}
	v.mu.Lock()
	v.state = st
	v.mu.Unlock()
	v.sendState(st)
}

func (v *browserView) broadcast(msg []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, sub := range v.subs {
		select {
		case sub.ctrl <- msg:
		default:
			// Control messages are idempotent state snapshots; losing one
			// while a client is busy is harmless because the next refresh
			// carries the full state again.
		}
	}
}

func (v *browserView) queueControl(sub *browserSubscriber, msg []byte) {
	select {
	case sub.ctrl <- msg:
	default:
	}
}

func (v *browserView) subscribe() (int, *browserSubscriber, browserViewState) {
	v.mu.Lock()
	id := v.nextSub
	v.nextSub++
	sub := &browserSubscriber{
		ctrl: make(chan []byte, 64),
		wake: make(chan struct{}, 1),
	}
	v.subs[id] = sub
	if v.lastFrame != nil {
		// Show the current picture immediately; this replay needs no CDP ack.
		sub.pending = &pendingFrame{frame: v.lastFrame, waitAck: false}
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
	resume := v.resumeAwaitingLocked()
	if resume != nil {
	} else {
	}
	st := v.state
	st.Width, st.Height = v.width, v.height
	v.mu.Unlock()
	if resume != nil {
		v.ackScreencast(resume.sessionID)
	}
	return id, sub, st
}

// takePending claims the subscriber's current frame slot for writing.
func (v *browserView) takePending(sub *browserSubscriber) (*browserFrame, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	p := sub.pending
	sub.pending = nil
	if p == nil || p.frame == nil {
		return nil, false
	}
	return p.frame, p.waitAck
}

func (v *browserView) unsubscribe(id int) {
	v.mu.Lock()
	var pending *pendingFrame
	if sub := v.subs[id]; sub != nil {
		pending = sub.pending
		sub.pending = nil
		delete(v.subs, id)
	}
	v.mu.Unlock()
	if pending != nil && pending.waitAck && pending.frame != nil {
		v.frameConsumed(pending.frame)
	}
}

// startScreencast begins streaming frames when the first panel attaches. The
// CDP screencast then stays registered for the life of the page: when the
// last panel leaves, frameConsumed withholds acks to pause rendering, which
// avoids stop/start races in headless Chromium.
func (v *browserView) startScreencast(ctx context.Context) error {
	v.mu.Lock()
	if v.started {
		v.mu.Unlock()
		return nil
	}
	v.started = true
	v.mu.Unlock()
	err := v.page.Call(ctx, "Page.startScreencast", map[string]any{
		"format":        "jpeg",
		"quality":       70,
		"maxWidth":      maxViewportWidth,
		"maxHeight":     maxViewportHeight,
		"everyNthFrame": 1,
	}, nil)
	if err != nil {
		v.mu.Lock()
		v.started = false
		v.mu.Unlock()
		return err
	}
	return nil
}

func (v *browserView) resize(ctx context.Context, width, height int) error {
	if err := v.page.SetViewport(ctx, width, height); err != nil {
		return err
	}
	v.mu.Lock()
	v.width, v.height = width, height
	v.mu.Unlock()
	go v.refreshState()
	return nil
}

type browserCommand struct {
	Type                  string  `json:"type"`
	URL                   string  `json:"url"`
	X                     float64 `json:"x"`
	Y                     float64 `json:"y"`
	Button                string  `json:"button"`
	Buttons               int     `json:"buttons"`
	ClickCount            int     `json:"clickCount"`
	DeltaX                float64 `json:"deltaX"`
	DeltaY                float64 `json:"deltaY"`
	Modifiers             int     `json:"modifiers"`
	Event                 string  `json:"event"`
	Key                   string  `json:"key"`
	Code                  string  `json:"code"`
	Text                  string  `json:"text"`
	WindowsVirtualKeyCode int     `json:"windowsVirtualKeyCode"`
	Width                 int     `json:"width"`
	Height                int     `json:"height"`
}

// handleCommand applies one panel command to the view page.
func (v *browserView) handleCommand(ctx context.Context, cmd browserCommand) error {
	switch cmd.Type {
	case "navigate":
		target := normalizeBrowseURL(cmd.URL)
		if target == "" {
			return errors.New("请输入网址")
		}
		return v.page.Navigate(ctx, target, "")
	case "back", "forward":
		h, err := v.page.History(ctx)
		if err != nil {
			return err
		}
		next := h.CurrentIndex - 1
		if cmd.Type == "forward" {
			next = h.CurrentIndex + 1
		}
		if next < 0 || next >= len(h.Entries) {
			return nil
		}
		if err := v.page.Call(ctx, "Page.navigateToHistoryEntry", map[string]any{"entryId": h.Entries[next].ID}, nil); err != nil {
			return err
		}
		return nil
	case "reload":
		return v.page.Call(ctx, "Page.reload", map[string]any{"ignoreCache": false}, nil)
	case "stop":
		return v.page.Call(ctx, "Page.stopLoading", nil, nil)
	case "mouse":
		params := map[string]any{
			"type":      cmd.Event,
			"x":         cmd.X,
			"y":         cmd.Y,
			"modifiers": cmd.Modifiers,
		}
		button := cmd.Button
		if button == "" {
			button = "none"
		}
		if cmd.Event == "mouseWheel" {
			params["deltaX"] = cmd.DeltaX
			params["deltaY"] = cmd.DeltaY
		} else {
			params["button"] = button
			if cmd.ClickCount > 0 {
				params["clickCount"] = cmd.ClickCount
			}
			if cmd.Event == "mouseMoved" {
				params["buttons"] = cmd.Buttons
			}
		}
		return v.page.Call(ctx, "Input.dispatchMouseEvent", params, nil)
	case "key":
		event := cmd.Event
		if event == "" {
			event = "keyDown"
		}
		params := map[string]any{
			"type":      event,
			"modifiers": cmd.Modifiers,
		}
		if cmd.Key != "" {
			params["key"] = cmd.Key
		}
		if cmd.Code != "" {
			params["code"] = cmd.Code
		}
		if cmd.WindowsVirtualKeyCode > 0 {
			params["windowsVirtualKeyCode"] = cmd.WindowsVirtualKeyCode
			params["nativeVirtualKeyCode"] = cmd.WindowsVirtualKeyCode
		}
		if cmd.Text != "" && event != "keyUp" {
			params["text"] = cmd.Text
			params["unmodifiedText"] = cmd.Text
			if event == "rawKeyDown" {
				params["type"] = "keyDown"
			}
		}
		return v.page.Call(ctx, "Input.dispatchKeyEvent", params, nil)
	case "insertText":
		return v.page.Call(ctx, "Input.insertText", map[string]any{"text": cmd.Text}, nil)
	case "resize":
		return v.resize(ctx, cmd.Width, cmd.Height)
	case "state":
		go v.refreshState()
		return nil
	case "activate":
		return v.page.Call(ctx, "Page.bringToFront", nil, nil)
	case "import":
		// Importing from the page on screen can take tens of seconds (fetch
		// the PDF, parse it, look up metadata); run it in the background and
		// report the outcome over the panel's control channel.
		if v.srv == nil {
			return errors.New("导入服务不可用")
		}
		go func() {
			ictx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
			defer cancel()
			if err := v.srv.importFromViewPage(ictx, v, false); err != nil {
				v.sendEvent(map[string]any{"type": "error", "message": err.Error()})
			}
		}()
		return nil
	}
	return nil
}

// normalizeBrowseURL turns address-bar text into a URL: explicit schemes pass
// through, bare hosts get https, anything else becomes a search.
func normalizeBrowseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	low := strings.ToLower(raw)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "about:") {
		return raw
	}
	if strings.HasPrefix(raw, "//") {
		return "https:" + raw
	}
	if !strings.ContainsAny(raw, " \t") && (strings.Contains(raw, ".") || strings.HasPrefix(low, "localhost") || strings.Contains(raw, ":")) {
		return "https://" + raw
	}
	return "https://cn.bing.com/search?q=" + url.QueryEscape(raw)
}

// browserStream upgrades the panel connection and relays frames and input.
// Frames travel as binary WebSocket messages (12-byte header: seq, width,
// height in big-endian, then the JPEG), which avoids base64/JSON overhead on
// both sides; control messages stay JSON text.
func (s *Server) browserStream(w http.ResponseWriter, r *http.Request) {
	view, err := s.browser().viewPage(r.Context())
	if err != nil {
		fail(w, 503, err.Error())
		return
	}
	upgrader := websocket.Upgrader{
		ReadBufferSize:  1 << 16,
		WriteBufferSize: 64 << 10,
		CheckOrigin:     func(*http.Request) bool { return true },
	}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	// A small kernel-side write buffer makes a slow link backpressure the
	// screencast instead of accumulating seconds of stale frames in the
	// socket queue.
	if tcp, ok := ws.NetConn().(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
		_ = tcp.SetWriteBuffer(64 << 10)
	}
	id, sub, state := view.subscribe()
	done := make(chan struct{})
	var closeOnce sync.Once
	shutdown := func() { closeOnce.Do(func() { close(done) }) }
	writerDone := make(chan struct{})
	defer func() {
		shutdown()
		_ = ws.Close()
		view.unsubscribe(id)
		<-writerDone
	}()

	// Writer: the only goroutine writing data frames/text on the socket.
	go func() {
		defer close(writerDone)
		defer shutdown()
		writeJSON := func(msg []byte) bool {
			_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			return ws.WriteMessage(websocket.TextMessage, msg) == nil
		}
		writeFrame := func(f *browserFrame) bool {
			var header [12]byte
			binary.BigEndian.PutUint32(header[0:4], f.seq)
			binary.BigEndian.PutUint32(header[4:8], uint32(f.width))
			binary.BigEndian.PutUint32(header[8:12], uint32(f.height))
			_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			fw, err := ws.NextWriter(websocket.BinaryMessage)
			if err != nil {
				return false
			}
			if _, err := fw.Write(header[:]); err != nil {
				_ = fw.Close()
				return false
			}
			if _, err := fw.Write(f.jpeg); err != nil {
				_ = fw.Close()
				return false
			}
			return fw.Close() == nil
		}
		release := func(f *browserFrame, wait bool) {
			if f != nil && wait {
				view.frameConsumed(f)
			}
		}
		if msg, err := json.Marshal(browserStateMessage{Type: "state", browserViewState: state}); err == nil {
			if !writeJSON(msg) {
				return
			}
		}
		for {
			select {
			case msg := <-sub.ctrl:
				if !writeJSON(msg) {
					return
				}
			case <-sub.wake:
				f, wait := view.takePending(sub)
				if f == nil {
					continue
				}
				ok := writeFrame(f)
				release(f, wait)
				if !ok {
					return
				}
			case <-done:
				f, wait := view.takePending(sub)
				release(f, wait)
				return
			}
		}
	}()

	focusCtx, focusCancel := context.WithTimeout(r.Context(), 2*time.Second)
	view.focus(focusCtx)
	focusCancel()
	startCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	err = view.startScreencast(startCtx)
	cancel()
	if err != nil {
		msg, _ := json.Marshal(map[string]string{"type": "error", "message": err.Error()})
		view.queueControl(sub, msg)
	}
	go view.refreshState()

	// Keepalive pings let an idle panel notice a dead browser. WriteControl is
	// safe to call concurrently with the writer's WriteMessage.
	pingDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-writerDone:
				return
			case <-ticker.C:
				_ = ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			}
		}
	}()
	defer close(pingDone)

	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var cmd browserCommand
		if json.Unmarshal(data, &cmd) != nil {
			continue
		}
		cmdCtx, cmdCancel := context.WithTimeout(r.Context(), 15*time.Second)
		err = view.handleCommand(cmdCtx, cmd)
		cmdCancel()
		if err != nil && cmd.Type != "state" {
			msg, _ := json.Marshal(map[string]string{"type": "error", "message": err.Error()})
			view.queueControl(sub, msg)
		}
	}
}

// browser returns the server's browser manager, creating it on first use.
func (s *Server) browser() *browserManager {
	s.browserOnce.Do(func() {
		s.browserMgr = newBrowserManager(s.Store.Root)
		s.browserMgr.srv = s
	})
	return s.browserMgr
}

// WarmBrowser launches headless Chromium and the interactive page shortly
// after boot so the first browser-panel session does not wait for a cold
// start (which takes seconds on NAS-class hardware).
func (s *Server) WarmBrowser(ctx context.Context) {
	select {
	case <-time.After(3 * time.Second):
	case <-ctx.Done():
		return
	}
	warmCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if _, err := s.browser().viewPage(warmCtx); err != nil {
		slog.Warn("browser.warmup.failed", "error", err)
	}
}
