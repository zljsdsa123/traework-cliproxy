package trae

import (
	"net/http"
	"testing"
)

// 生效代理的优先级与 CPA 语义保持一致：请求元数据 proxy_url → 凭据文件顶层
// proxy_url → 进程内缓存的系统代理 → 空（直连/继承环境代理）。

func TestParseStoredCapturesProxyURL(t *testing.T) {
	raw := []byte(`{
		"auth": {"accessToken":"at","refreshToken":"rt","expiresAt":1,"domain":"d","apiHost":"h"},
		"account": {"uid":"u1"},
		"proxy_url": "socks5://127.0.0.1:1080"
	}`)
	sa, err := ParseStored(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sa.ProxyURL != "socks5://127.0.0.1:1080" {
		t.Errorf("ProxyURL = %q, want the file's top-level proxy_url", sa.ProxyURL)
	}
}

func TestParseStoredWithoutProxyURL(t *testing.T) {
	raw := []byte(`{
		"auth": {"accessToken":"at","refreshToken":"rt","expiresAt":1},
		"account": {"uid":"u1"}
	}`)
	sa, err := ParseStored(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sa.ProxyURL != "" {
		t.Errorf("ProxyURL = %q, want empty", sa.ProxyURL)
	}
}

func resetSystemProxy(t *testing.T) {
	t.Helper()
	prev := SystemProxy()
	t.Cleanup(func() { CacheSystemProxy(prev) })
	CacheSystemProxy("")
}

func TestEffectiveProxyPrecedence(t *testing.T) {
	resetSystemProxy(t)
	metaFile := &StoredAuth{ProxyURL: "http://file-proxy:8080"}
	sa := &StoredAuth{}

	cases := []struct {
		name string
		meta map[string]any
		sa   *StoredAuth
		want string
	}{
		{"meta wins", map[string]any{"proxy_url": "http://meta:8080"}, metaFile, "http://meta:8080"},
		{"file wins", nil, metaFile, "http://file-proxy:8080"},
		{"all empty", nil, sa, ""},
		{"direct override honored", map[string]any{"proxy_url": "direct"}, sa, "direct"},
		{"non-string metadata ignored", map[string]any{"proxy_url": 123}, metaFile, "http://file-proxy:8080"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			CacheSystemProxy("") // 清系统代理，仅测前两级
			if got := EffectiveProxy(c.meta, c.sa); got != c.want {
				t.Errorf("EffectiveProxy = %q, want %q", got, c.want)
			}
		})
	}

	t.Run("system proxy used when no per-auth override", func(t *testing.T) {
		CacheSystemProxy("http://system:8080")
		if got := EffectiveProxy(nil, sa); got != "http://system:8080" {
			t.Errorf("EffectiveProxy = %q, want system proxy", got)
		}
	})
}

func TestMetaProxy(t *testing.T) {
	if got := MetaProxy(map[string]any{"proxy_url": " socks5://h:1 "}); got != "socks5://h:1" {
		t.Errorf("MetaProxy = %q", got)
	}
	if got := MetaProxy(map[string]any{"proxy_url": 42}); got != "" {
		t.Errorf("MetaProxy non-string = %q, want empty", got)
	}
	if got := MetaProxy(nil); got != "" {
		t.Errorf("MetaProxy nil = %q, want empty", got)
	}
}

// 空 proxy 必须与既有共享客户端完全一致（测试注入走同一条路，旧测试不受影响）。
func TestEmptyProxyDelegatesToSharedClients(t *testing.T) {
	if got := JSONClient(""); got != SharedHTTPClient() {
		t.Error("JSONClient(\"\") != SharedHTTPClient()")
	}
	if got := ChatClient(""); got != SharedChatClient() {
		t.Error("ChatClient(\"\") != SharedChatClient()")
	}
	if got := Transport(""); got != SharedHTTPClient().Transport {
		t.Error("Transport(\"\") != SharedHTTPClient().Transport")
	}
}

func TestProxyTransportCacheAndTuning(t *testing.T) {
	const proxy = "http://127.0.0.1:1" // 只建传输不连网，安全

	// 同代理复用同一传输（连接池不重复创建）。
	if a, b := Transport(proxy), Transport(proxy); a != b {
		t.Error("Transport should be cached per proxy")
	}

	// JSON 型不带首字节超时，由客户端总超时兜底。
	if _, ok := Transport(proxy).(*http.Transport); !ok {
		t.Fatalf("Transport(%q) is not *http.Transport", proxy)
	}

	// chat 型传输必须补 ResponseHeaderTimeout（proxyutil 默认没有），
	// 保证流式客户端无总超时仍有首字节兜底。
	chatTR, ok := ChatClient(proxy).Transport.(*http.Transport)
	if !ok {
		t.Fatalf("ChatClient transport is not *http.Transport")
	}
	if chatTR.ResponseHeaderTimeout != proxyHeaderTimeout {
		t.Errorf("chat ResponseHeaderTimeout = %v, want %v", chatTR.ResponseHeaderTimeout, proxyHeaderTimeout)
	}
}

func TestProxyDirectAndInvalidFallback(t *testing.T) {
	// "direct"/"none" → 显式绕过代理的传输（Proxy=nil），且不同于默认共享传输。
	directTR, ok := Transport("direct").(*http.Transport)
	if !ok {
		t.Fatalf("direct transport is not *http.Transport")
	}
	if directTR.Proxy != nil {
		t.Error("direct transport must not consult any proxy")
	}
	if directTR == SharedHTTPClient().Transport {
		t.Error("direct transport should not be the shared default")
	}

	// 不支持的 scheme → 回退共享默认，绝不让坏代理打断整条链路。
	if got := Transport("ftp://nope"); got != SharedHTTPClient().Transport {
		t.Error("unsupported proxy should fall back to the shared default transport")
	}
}

func TestCacheSystemProxyTrims(t *testing.T) {
	resetSystemProxy(t)
	CacheSystemProxy("  http://system:8080  ")
	if got := SystemProxy(); got != "http://system:8080" {
		t.Errorf("SystemProxy = %q", got)
	}
	CacheSystemProxy("")
	if got := SystemProxy(); got != "" {
		t.Errorf("SystemProxy after clear = %q, want empty", got)
	}
}
