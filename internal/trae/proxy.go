package trae

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
)

// 出站代理。CPA 的宿主把"系统代理"（全局 proxy-url）带在带 Host 的请求上
// （auth.parse / auth.login.* / auth.refresh），并把宿主元数据（含每凭据的
// proxy_url）合并进凭据文件顶层（mergedStorageJSON）。本插件把这些撮合成一个
// 进程内的"每凭据生效代理"，让 TRAE 上游的每条出网腿（对话 / 刷新 / 登录 /
// 积分探测）都按 CPA 的语义走同一个代理：
//
//	1. 请求元数据里的 proxy_url（host 管理的运行时值，最高优先）
//	2. 凭据文件顶层 proxy_url（认证文件单独配置代理）
//	3. 进程内缓存的系统代理（从带 Host 的请求上捕获，供 executor 等无 Host 的路径回退）
//	4. 空 → 保持默认直连/继承环境代理（现状）
//
// "direct"/"none" 显式绕过全局与环境代理（proxyutil.ModeDirect）。
// 传输复用 CPA 自带的 sdk/proxyutil：与宿主其余出网路径同一套 socks5/http/https
// 语义，避免在插件里再造一套轮子。

// ---------------------------------------------------------------------------
// 系统代理缓存：executor.execute / quota 探测等请求不带 HostConfigSummary，
// 全局 proxy-url 只在带 Host 的请求上可见，这里缓存最后一次看到的值供它们回退。
// ---------------------------------------------------------------------------

var (
	systemProxyMu sync.RWMutex
	systemProxy   string
)

// CacheSystemProxy 记录一次带 Host 的请求里看到的系统代理（可能为空）。
func CacheSystemProxy(p string) {
	systemProxyMu.Lock()
	systemProxy = strings.TrimSpace(p)
	systemProxyMu.Unlock()
}

// SystemProxy 返回最近一次从 Host 请求上捕获的系统代理；没有则返回空串。
func SystemProxy() string {
	systemProxyMu.RLock()
	defer systemProxyMu.RUnlock()
	return systemProxy
}

// ---------------------------------------------------------------------------
// 每代理传输/客户端缓存
// ---------------------------------------------------------------------------

const (
	proxyHeaderTimeout = 120 * time.Second // 与无代理默认一致的首字节兜底
	jsonTimeout        = 120 * time.Second // 短 JSON 调用的总超时（同 SharedHTTPClient）
)

var (
	proxyMu sync.Mutex
	// transport 按 (kind, proxy) 缓存：JSON 与 SSE 对首字节超时的要求不同，
	// 各自一份连接池；同一代理的 JSONClient 与 quota 短客户端共享同一 transport。
	jsonTransport = map[string]http.RoundTripper{}
	chatTransport = map[string]http.RoundTripper{}
)

// Transport 返回 proxy 对应的 JSON 型连接池传输（quota 探测要自配短超时，
// 故单独暴露传输而非整包客户端）。proxy 为空 → 共享默认传输（可被测试注入）。
func Transport(proxy string) http.RoundTripper {
	if strings.TrimSpace(proxy) == "" {
		return SharedHTTPClient().Transport
	}
	return transportFor(proxy, false)
}

// JSONClient 返回 proxy 对应的短 JSON 客户端（总超时 120s）。
// proxy 为空 → 与 SharedHTTPClient() 完全一致（含测试注入），维持现状语义。
func JSONClient(proxy string) *http.Client {
	if strings.TrimSpace(proxy) == "" {
		return SharedHTTPClient()
	}
	return &http.Client{Timeout: jsonTimeout, Transport: Transport(proxy)}
}

// ChatClient 返回 proxy 对应的流式客户端：无总超时（长 SSE 不能被截断），
// 仅靠 ResponseHeaderTimeout 兜底首字节。proxy 为空 → SharedChatClient()。
func ChatClient(proxy string) *http.Client {
	if strings.TrimSpace(proxy) == "" {
		return SharedChatClient()
	}
	return &http.Client{Transport: transportFor(proxy, true)}
}

// transportFor 返回按 (kind, proxy) 缓存的传输。代理配置非法/不支持时回退到
// 共享默认传输并记一条警告——宁可保持现状直连，也不让一条错误代理把请求全部打挂。
func transportFor(proxy string, chat bool) http.RoundTripper {
	cache := jsonTransport
	if chat {
		cache = chatTransport
	}

	proxyMu.Lock()
	defer proxyMu.Unlock()
	if tr := cache[proxy]; tr != nil {
		return tr
	}
	tr, err := buildProxyTransport(proxy, chat)
	if err != nil {
		log.Printf("trae: invalid proxy %q, falling back to direct: %v", proxyutil.Redact(proxy), err)
		if chat {
			return SharedChatClient().Transport
		}
		return SharedHTTPClient().Transport
	}
	cache[proxy] = tr
	return tr
}

// buildProxyTransport 用 CPA 的 proxyutil 构造出站传输：支持
// socks5/socks5h/http/https，及 "direct"/"none"（绕过全局与环境代理）。
// chat 型在传输层补 ResponseHeaderTimeout（proxyutil 产物默认没有）。
func buildProxyTransport(proxy string, chat bool) (http.RoundTripper, error) {
	tr, _, err := proxyutil.BuildHTTPTransport(proxy)
	if err != nil {
		return nil, err
	}
	if tr == nil {
		// 理论到不了：非空 proxy 走 BuildHTTPTransport 只会产出 non-nil 传输。
		return nil, fmt.Errorf("proxy %q built an empty transport", proxyutil.Redact(proxy))
	}
	if chat && tr.ResponseHeaderTimeout == 0 {
		// proxyutil 产物默认没有首字节超时，chat 型需补上（与无代理默认一致）。
		tr.ResponseHeaderTimeout = proxyHeaderTimeout
	}
	return tr, nil
}

// MetaProxy 读取请求元数据（AuthMetadata/Metadata）里的每凭据 proxy_url。
func MetaProxy(meta map[string]any) string {
	if v, ok := meta["proxy_url"]; ok {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// EffectiveProxy 计算一次出网调用的生效代理：请求元数据 → 凭据文件顶层
// proxy_url → 进程内系统代理。任一环节出现非空（含 "direct"/"none"）即生效；
// 全空 → 直连/继承环境代理（与 CPA 的 ModeInherit 语义一致）。
func EffectiveProxy(meta map[string]any, sa *StoredAuth) string {
	if p := MetaProxy(meta); p != "" {
		return p
	}
	if sa != nil {
		if p := strings.TrimSpace(sa.ProxyURL); p != "" {
			return p
		}
	}
	return SystemProxy()
}
