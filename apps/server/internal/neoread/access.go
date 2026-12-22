package neoread

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Remote access serves NeoRead to a LAN/NAS browser instead of only the local
// desktop shell. Loopback mode keeps the original contract (Host must be
// localhost, every API call needs the bearer token). Remote mode accepts any
// Host, protects the app with a password login that sets an HMAC-signed
// session cookie, and injects the bearer token into the page so the bundled
// web app works without changes.

const sessionCookieName = "neoread_session"

type loginAttempt struct {
	fails        int
	blockedUntil time.Time
}

func (s *Server) SetRemoteAccess(password string) {
	s.remoteAccess = true
	s.accessPassword = password
	key := sha256.Sum256([]byte(s.Token + "\x00" + password))
	s.sessionKey = key[:]
	s.loginFails = map[string]loginAttempt{}
}

func (s *Server) sessionValue() string {
	mac := hmac.New(sha256.New, s.sessionKey)
	mac.Write([]byte("neoread-session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) validSession(r *http.Request) bool {
	if !s.remoteAccess || len(s.sessionKey) == 0 {
		return false
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.sessionValue())) == 1
}

func (s *Server) bearerOK(r *http.Request) bool {
	provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(provided), []byte(s.Token)) == 1
}

// gateRemote runs before routing. It returns true when it already answered
// the request (login page, redirect or 401).
func (s *Server) gateRemote(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == "/login" {
		return false
	}
	if s.validSession(r) {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/pub/" || strings.HasPrefix(r.URL.Path, "/pub/") {
		// API and publication routes authenticate themselves (bearer token,
		// query token for WebSockets, or session cookie).
		return false
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		http.Redirect(w, r, "/login", http.StatusFound)
		return true
	}
	fail(w, 401, "请先登录 NeoRead")
	return true
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>登录 NeoRead</title>
<style>
  :root { color-scheme: light dark; }
  * { box-sizing: border-box; }
  body {
    margin: 0; min-height: 100vh; display: flex; align-items: center; justify-content: center;
    font-family: -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans CJK SC", sans-serif;
    background: #f4f3f1; color: #1f1d1c;
  }
  @media (prefers-color-scheme: dark) { body { background: #232022; color: #e8e3de; } }
  form {
    width: min(360px, calc(100vw - 32px)); padding: 28px 28px 24px; border-radius: 14px;
    background: #fff; box-shadow: 0 10px 40px rgba(0,0,0,.08);
  }
  @media (prefers-color-scheme: dark) { form { background: #2f2c2f; box-shadow: 0 10px 40px rgba(0,0,0,.35); } }
  h1 { margin: 0 0 4px; font-size: 20px; font-weight: 650; letter-spacing: .01em; }
  p { margin: 0 0 18px; font-size: 13px; opacity: .65; }
  label { display: block; font-size: 13px; margin-bottom: 6px; opacity: .8; }
  input {
    width: 100%; height: 40px; padding: 0 12px; font-size: 15px; border-radius: 9px;
    border: 1px solid rgba(127,127,127,.35); background: transparent; color: inherit; outline: none;
  }
  input:focus { border-color: #6f8f7f; box-shadow: 0 0 0 3px rgba(111,143,127,.18); }
  button {
    margin-top: 16px; width: 100%; height: 40px; border: 0; border-radius: 9px; font-size: 15px;
    font-weight: 600; cursor: pointer; background: #2f6f5b; color: #fff;
  }
  button:hover { background: #295f4e; }
  .error {
    margin: 0 0 14px; padding: 9px 11px; border-radius: 8px; font-size: 13px;
    background: rgba(200,60,60,.12); color: #b93c3c;
  }
  .hint { margin-top: 14px; font-size: 12px; opacity: .55; line-height: 1.5; }
</style>
</head>
<body>
<form method="post" action="/login" autocomplete="off">
  <h1>NeoRead</h1>
  <p>输入访问密码，进入部署在飞牛 NAS 上的文献库。</p>
  {{if .Error}}<div class="error" role="alert">{{.Error}}</div>{{end}}
  <label for="password">访问密码</label>
  <input id="password" name="password" type="password" autofocus required autocomplete="current-password">
  <button type="submit">进入书库</button>
  <div class="hint">密码在 NAS 上部署时通过环境变量 NEOREAD_PASSWORD 设置。书库数据与 AI 设置只保存在这台 NAS 上。</div>
</form>
</body>
</html>
`))

func (s *Server) loginPageHandler(w http.ResponseWriter, r *http.Request) {
	if s.validSession(r) {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = loginPage.Execute(w, map[string]any{"Error": ""})
}

func (s *Server) loginSubmitHandler(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := r.ParseForm(); err != nil {
		fail(w, 400, "无效的登录请求")
		return
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	now := time.Now()
	s.loginMu.Lock()
	attempt := s.loginFails[ip]
	if now.Before(attempt.blockedUntil) {
		s.loginMu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = loginPage.Execute(w, map[string]any{"Error": "尝试次数过多，请稍后再试。"})
		return
	}
	s.loginMu.Unlock()
	password := r.FormValue("password")
	if len(s.accessPassword) == 0 || subtle.ConstantTimeCompare([]byte(password), []byte(s.accessPassword)) != 1 {
		time.Sleep(400 * time.Millisecond)
		s.loginMu.Lock()
		attempt = s.loginFails[ip]
		attempt.fails++
		if attempt.fails >= 5 {
			attempt.blockedUntil = time.Now().Add(60 * time.Second)
			attempt.fails = 0
		}
		s.loginFails[ip] = attempt
		s.loginMu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = loginPage.Execute(w, map[string]any{"Error": "密码不正确，请重试。"})
		return
	}
	s.loginMu.Lock()
	delete(s.loginFails, ip)
	s.loginMu.Unlock()
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    s.sessionValue(),
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30 * 24 * 3600,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// webHandler serves the built renderer. In remote mode the index page embeds
// the session token in sessionStorage so the web app can authenticate its API
// calls after a password login.
func (s *Server) webHandler(root string) http.Handler {
	files := http.FileServer(http.Dir(root))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.remoteAccess && (r.URL.Path == "/" || r.URL.Path == "/index.html") {
			s.serveIndexWithToken(w, r, root)
			return
		}
		if contentType := webContentType(r.URL.Path); contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		files.ServeHTTP(w, r)
	})
}

func (s *Server) serveIndexWithToken(w http.ResponseWriter, r *http.Request, root string) {
	body, err := os.ReadFile(filepath.Join(root, "index.html"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	script := []byte(fmt.Sprintf(`<script>try{sessionStorage.setItem("neoread-session",%q)}catch(e){}</script>`, s.Token))
	if i := bytes.Index(body, []byte("</head>")); i >= 0 {
		next := make([]byte, 0, len(body)+len(script))
		next = append(next, body[:i]...)
		next = append(next, script...)
		next = append(next, body[i:]...)
		body = next
	} else {
		body = append(script, body...)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body)
}
