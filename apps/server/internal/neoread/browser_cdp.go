package neoread

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// cdpConn is a minimal Chrome DevTools Protocol client bound to one page
// target. It serializes writes, correlates replies by id and dispatches events
// to registered handlers on its read loop.
type cdpConn struct {
	ws       *websocket.Conn
	writeMu  sync.Mutex
	mu       sync.Mutex
	next     atomic.Int64
	pending  map[int64]chan cdpReply
	handlers map[string]map[int]cdpHandler
	nextH    int
	closed   chan struct{}
	readErr  error
}

type cdpReply struct {
	result json.RawMessage
	err    error
}

type cdpHandler func(params json.RawMessage)

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e cdpError) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("cdp %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("cdp %d: %s", e.Code, e.Message)
}

type cdpInbound struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *cdpError       `json:"error"`
}

func dialCDP(wsURL string) (*cdpConn, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		ReadBufferSize:   1 << 20,
		WriteBufferSize:  1 << 20,
	}
	ws, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(512 << 20)
	c := &cdpConn{
		ws:       ws,
		pending:  map[int64]chan cdpReply{},
		handlers: map[string]map[int]cdpHandler{},
		closed:   make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func (c *cdpConn) readLoop() {
	defer func() {
		c.mu.Lock()
		if c.readErr == nil {
			c.readErr = errors.New("浏览器连接已关闭")
		}
		pending := c.pending
		c.pending = map[int64]chan cdpReply{}
		close(c.closed)
		c.mu.Unlock()
		for _, ch := range pending {
			select {
			case ch <- cdpReply{err: c.readErr}:
			default:
			}
		}
	}()
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			c.mu.Unlock()
			return
		}
		var msg cdpInbound
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch == nil {
				continue
			}
			if msg.Error != nil {
				ch <- cdpReply{err: *msg.Error}
			} else {
				ch <- cdpReply{result: msg.Result}
			}
			continue
		}
		if msg.Method == "" {
			continue
		}
		c.mu.Lock()
		var list []cdpHandler
		for _, fn := range c.handlers[msg.Method] {
			list = append(list, fn)
		}
		c.mu.Unlock()
		for _, fn := range list {
			fn(msg.Params)
		}
	}
}

func (c *cdpConn) err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		return c.readErr
	}
	return errors.New("浏览器连接已关闭")
}

func (c *cdpConn) Closed() <-chan struct{} { return c.closed }

// Call sends one CDP command and waits for its reply or ctx cancellation.
func (c *cdpConn) Call(ctx context.Context, method string, params any, out any) error {
	id := c.next.Add(1)
	reply := make(chan cdpReply, 1)
	c.mu.Lock()
	select {
	case <-c.closed:
		c.mu.Unlock()
		return c.err()
	default:
	}
	c.pending[id] = reply
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(30 * time.Second))
	err = c.ws.WriteMessage(websocket.TextMessage, payload)
	c.writeMu.Unlock()
	if err != nil {
		return err
	}
	select {
	case r := <-reply:
		if r.err != nil {
			return r.err
		}
		if out != nil && len(r.result) > 0 {
			if err := json.Unmarshal(r.result, out); err != nil {
				return err
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		select {
		case r := <-reply:
			if r.err == nil && out != nil && len(r.result) > 0 {
				_ = json.Unmarshal(r.result, out)
			}
			return r.err
		default:
			return c.err()
		}
	}
}

// On registers an event handler. Handlers run on the read loop, so they must
// not issue synchronous CDP calls; spawn a goroutine when they need to.
func (c *cdpConn) On(method string, fn cdpHandler) (cancel func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handlers[method] == nil {
		c.handlers[method] = map[int]cdpHandler{}
	}
	id := c.nextH
	c.nextH++
	c.handlers[method][id] = fn
	return func() {
		c.mu.Lock()
		delete(c.handlers[method], id)
		c.mu.Unlock()
	}
}

func (c *cdpConn) Close() error {
	err := c.ws.Close()
	<-c.closed
	return err
}

// cdpPage is one page target (tab) inside the headless browser.
type cdpPage struct {
	id   string
	conn *cdpConn
}

func (p *cdpPage) Call(ctx context.Context, method string, params any, out any) error {
	return p.conn.Call(ctx, method, params, out)
}

type cdpEvalResult struct {
	Result struct {
		Type    string          `json:"type"`
		Subtype string          `json:"subtype"`
		Value   json.RawMessage `json:"value"`
	} `json:"result"`
	ExceptionDetails *struct {
		Text      string `json:"text"`
		Exception *struct {
			Description string `json:"description"`
		} `json:"exception"`
	} `json:"exceptionDetails"`
}

// Evaluate runs an expression in the page. When out is non-nil the JSON value
// of the result is decoded into it.
func (p *cdpPage) Evaluate(ctx context.Context, expr string, await bool, out any) error {
	var res cdpEvalResult
	err := p.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  await,
		"returnByValue": true,
		"userGesture":   true,
	}, &res)
	if err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if res.ExceptionDetails.Exception != nil && res.ExceptionDetails.Exception.Description != "" {
			msg = res.ExceptionDetails.Exception.Description
		}
		if msg == "" {
			msg = "脚本执行失败"
		}
		return errors.New(msg)
	}
	if out != nil && len(res.Result.Value) > 0 && string(res.Result.Value) != "null" {
		return json.Unmarshal(res.Result.Value, out)
	}
	return nil
}

// Navigate points the page at url; it does not wait for the load to finish.
func (p *cdpPage) Navigate(ctx context.Context, url, referrer string) error {
	params := map[string]any{"url": url}
	if referrer != "" {
		params["referrer"] = referrer
	}
	var res struct {
		FrameID   string `json:"frameId"`
		ErrorText string `json:"errorText"`
	}
	if err := p.Call(ctx, "Page.navigate", params, &res); err != nil {
		return err
	}
	if res.ErrorText != "" {
		return errors.New(res.ErrorText)
	}
	return nil
}

func (p *cdpPage) Location(ctx context.Context) (string, error) {
	var href string
	if err := p.Evaluate(ctx, "location.href", false, &href); err != nil {
		return "", err
	}
	return href, nil
}

type cdpHistoryEntry struct {
	ID    int64  `json:"id"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

type cdpHistory struct {
	CurrentIndex int               `json:"currentIndex"`
	Entries      []cdpHistoryEntry `json:"entries"`
}

func (p *cdpPage) History(ctx context.Context) (cdpHistory, error) {
	var h cdpHistory
	err := p.Call(ctx, "Page.getNavigationHistory", nil, &h)
	return h, err
}

type cdpCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	Session  bool    `json:"session"`
}

func (p *cdpPage) Cookies(ctx context.Context) ([]cdpCookie, error) {
	var res struct {
		Cookies []cdpCookie `json:"cookies"`
	}
	err := p.Call(ctx, "Network.getAllCookies", nil, &res)
	return res.Cookies, err
}

// SetViewport pins the layout viewport so screencast frames and input share
// one coordinate space regardless of the panel's size on screen.
func (p *cdpPage) SetViewport(ctx context.Context, width, height int) error {
	if width < 240 {
		width = 240
	}
	if height < 240 {
		height = 240
	}
	if width > maxViewportWidth {
		width = maxViewportWidth
	}
	if height > maxViewportHeight {
		height = maxViewportHeight
	}
	return p.Call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             width,
		"height":            height,
		"deviceScaleFactor": 1,
		"mobile":            false,
		"screenWidth":       width,
		"screenHeight":      height,
	}, nil)
}
