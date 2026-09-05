package trae

import (
	"net/url"
	"testing"
)

// TestParseCallbackPlain covers the common callback: refreshToken plus a
// single-URL-encoded userInfo.
func TestParseCallbackPlain(t *testing.T) {
	q := url.Values{}
	q.Set("refreshToken", "rt-1")
	q.Set("userInfo", `{"UserID":"u1","ScreenName":"nick","TenantID":"t1"}`)
	cb := ParseCallback(q)
	if cb.RefreshToken != "rt-1" || cb.UserID != "u1" || cb.Nickname != "nick" || cb.EnterpriseID != "t1" {
		t.Fatalf("unexpected callback: %+v", cb)
	}
	if cb.AccessToken != "" {
		t.Fatalf("userJwt fallback must stay empty when a refresh token exists")
	}
}

// TestParseCallbackDoubleEncoded pins login.sh's observation that userInfo can
// arrive URL-encoded a second time: the value survived one Query() unescape and
// needs one more QueryUnescape before it is valid JSON.
func TestParseCallbackDoubleEncoded(t *testing.T) {
	raw := `{"UserID":"u2","ScreenName":"双编码","TenantID":"t2"}`
	onceEncoded := url.QueryEscape(raw) // simulate the on-wire value after Query() decoded one layer
	q := url.Values{}
	q.Set("refreshToken", "rt-2")
	q.Set("userInfo", onceEncoded)
	cb := ParseCallback(q)
	if cb.UserID != "u2" || cb.Nickname != "双编码" {
		t.Fatalf("double-encoded userInfo not recovered: %+v", cb)
	}
}

// TestParseCallbackUserJwtFallback covers the branch where the callback carries
// no refreshToken but userJwt holds a usable token — then no ExchangeToken
// round-trip is possible and the access token comes straight from userJwt.
func TestParseCallbackUserJwtFallback(t *testing.T) {
	q := url.Values{}
	q.Set("userJwt", `{"Token":"jwt-token","RefreshToken":"jwt-rt","TokenExpireAt":1893456000000}`)
	cb := ParseCallback(q)
	if cb.RefreshToken != "jwt-rt" {
		t.Fatalf("refresh token should come from userJwt: %+v", cb)
	}
	if cb.AccessToken != "jwt-token" {
		t.Fatalf("userJwt.Token not picked up: %+v", cb)
	}
	// 1893456000s when the ms unit is normalized, and it is treated as seconds
	// only (already Unix seconds by the time ParseCallback returns).
	if cb.ExpiresAt != 1893456000 {
		t.Fatalf("expiresAt not normalized from ms: %d", cb.ExpiresAt)
	}
}

// TestParseCallbackEmpty ensures a callback without any token yields nothing
// usable, which keeps the flow pending rather than poisoning it.
func TestParseCallbackEmpty(t *testing.T) {
	cb := ParseCallback(url.Values{"error": {"denied"}})
	if cb.RefreshToken != "" || cb.AccessToken != "" || cb.UserID != "" {
		t.Fatalf("expected empty callback, got %+v", cb)
	}
}
