package auth

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/hostrpc"
	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

// loginFlow couples one in-flight browser login with the local callback
// listener that captures the TRAE redirect. Each flow binds its own loopback
// port, so concurrent logins never share a callback slot.
type loginFlow struct {
	machineID string
	deviceID  string
	expires   time.Time

	mu       sync.Mutex
	cb       *trae.CallbackResult // set exactly once by the listener handler
	filled   bool
	srv      *http.Server
	listener net.Listener
	port     int
}

// openCallbackListener binds the flow to 127.0.0.1:18080 (falling back to a
// random free port when taken) and serves the /authorize redirect target.
func (f *loginFlow) openCallbackListener() error {
	addr := net.JoinHostPort(trae.CallbackHost, fmt.Sprintf("%d", trae.CallbackPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		ln, err = net.Listen("tcp", net.JoinHostPort(trae.CallbackHost, "0"))
		if err != nil {
			return fmt.Errorf("callback listener: %w", err)
		}
	}
	f.listener = ln
	f.port = ln.Addr().(*net.TCPAddr).Port
	mux := http.NewServeMux()
	mux.HandleFunc(trae.CallbackPath, f.handleCallback)
	f.srv = &http.Server{Handler: mux}
	go func() {
		if errServe := f.srv.Serve(ln); errServe != nil && errServe != http.ErrServerClosed {
			hostrpc.Log("error", "traework: callback listener terminated", map[string]any{"port": f.port})
		}
	}()
	return nil
}

// handleCallback records the redirect query into the flow and answers the
// browser with a short landing page. A second GET for the same flow is a no-op
// 200.
func (f *loginFlow) handleCallback(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if !f.filled {
		cb := trae.ParseCallback(r.URL.Query())
		if cb.RefreshToken != "" || cb.AccessToken != "" {
			f.cb = &cb
			f.filled = true
		}
	}
	filled := f.filled
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if filled {
		_, _ = io.WriteString(w, "<h2>登录成功，可关闭此页面</h2>")
	} else {
		_, _ = io.WriteString(w, "<h2>已收到回调，但缺少登录凭证</h2>")
	}
}

// close shuts the listener down so the port is released. Safe to call more
// than once.
func (f *loginFlow) close() {
	if f == nil || f.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = f.srv.Shutdown(ctx)
}

var (
	janitorOnce sync.Once
)

// startJanitorOnce launches the background sweeper that releases listener
// ports of login flows nobody ever polled to completion.
func startJanitorOnce() {
	janitorOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				now := time.Now()
				loginFlows.Range(func(k, v any) bool {
					flow := v.(*loginFlow)
					if now.After(flow.expires) {
						loginFlows.Delete(k)
						flow.close()
					}
					return true
				})
			}
		}()
	})
}

// Shutdown releases every in-flight login listener. Called from the C ABI
// shutdown export so unload/reload never leaves a bound loopback port behind.
func Shutdown() {
	loginFlows.Range(func(k, v any) bool {
		loginFlows.Delete(k)
		v.(*loginFlow).close()
		return true
	})
}
