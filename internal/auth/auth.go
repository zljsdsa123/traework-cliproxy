// Package auth is the traework auth provider: it parses TRAE credential files,
// runs the browser login flow (catching the localhost redirect the TRAE auth
// page forces), and refreshes access tokens via ExchangeToken.
package auth

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/quota"
	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

// loginTTL bounds how long an in-flight login keeps its callback listener
// alive. The host's own OAuth session TTL is 30m; 15m is plenty for a phone /
// verification-code login and keeps dead flows from squatting on the port.
const loginTTL = 15 * time.Minute

// loginFlows maps the login state (login_trace_id, hex) to its flow. Exported
// handlers and providers share this registry.
var loginFlows sync.Map // state(string) -> *loginFlow

func randHex(n uint) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// randDigits returns an n-digit decimal string whose first digit is non-zero,
// the shape the TRAE CN client uses for its device id (15 digits). The login
// page and the chat API both see this id, and a 32-hex device id was answered
// with SOLO error 4011 (ABNORMAL_ACCOUNT_LIMIT) on every chat request while
// the official client kept working on the same account.
func randDigits(n uint) (string, error) {
	if n == 0 {
		return "", errors.New("randDigits: zero length")
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = '0' + b[i]%10
	}
	if b[0] == '0' {
		b[0] = '1' + b[0]%9
	}
	return string(b), nil
}

// ParseAuth decides whether the offered credential is a TRAE credential and,
// when it is, hands back the AuthData. Anything else returns Handled=false so
// the host can try other providers.
func ParseAuth(raw []byte) ([]byte, error) {
	var req pluginapi.AuthParseRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	// 宿主在 parse 上带系统代理（全局 proxy-url）；捕获它供 executor 等
	// 无 Host 的路径回退。parse 在每个凭据扫描/加载时都会跑，最早覆盖。
	trae.CacheSystemProxy(req.Host.ProxyURL)
	sa, err := trae.ParseStored(req.RawJSON)
	if err != nil {
		return wire.OKEnvelope(pluginapi.AuthParseResponse{Handled: false})
	}
	return wire.OKEnvelope(pluginapi.AuthParseResponse{Handled: true, Auth: ToAuthData(sa)})
}

// ToAuthData converts a StoredAuth into the AuthData the host persists. The
// per-uid FileName gives one file per account; Metadata["type"] is what the
// host uses to route the file back to this provider on scan.
//
// The token fields are published into Metadata as well as StorageJSON, because
// the host's refresh machinery reads *only* Metadata — the plugin's nested
// {auth:{accessToken,refreshToken}} storage is opaque to it. Without these keys
// the host silently declines to refresh a traework credential:
//
//   - authHasRefreshCredential() (conductor_refresh.go) returns false, so the
//     401 retry in tryRefreshAfterUnauthorized never calls AuthProvider.Refresh.
//     The request fails over to another provider instead, and the credential's
//     access token is never renewed.
//   - shouldRefresh() / nextRefreshCheckAt() find neither a refresh lead (the
//     host's provider registry has no entry for traework) nor an interval, so
//     the credential is never even scheduled for refresh.
//
// With refresh_token present the 401 retry works; with access_token + expires_at
// the host can read the expiry (it JWT-decodes access_token, and expires_at is
// one of its expireKeys), and refresh_interval_seconds turns the lead into a
// proactive refresh *before* the token dies — which is the case that matters,
// since TRAE rejects an expired token outright.
//
// mergedStorageJSON folds these back into the credential file's top level; the
// nested "auth" object stays authoritative for the plugin (ParseStored ignores
// unknown top-level keys, and the host skips token payload keys when merging
// user metadata).
func ToAuthData(sa *trae.StoredAuth) pluginapi.AuthData {
	storage, _ := json.Marshal(sa)
	metadata := map[string]any{
		"type":                     trae.ProviderName,
		"access_token":             sa.Auth.AccessToken,
		"refresh_token":            sa.Auth.RefreshToken,
		"expires_at":               sa.Auth.ExpiresAt,
		"refresh_interval_seconds": trae.RefreshLead,
	}
	if n := strings.TrimSpace(sa.Note); n != "" {
		metadata["note"] = n
	}
	label := "TRAE Work"
	if n := strings.TrimSpace(sa.Account.Nickname); n != "" {
		label = n
	}
	id := trae.ProviderName
	if uid := strings.TrimSpace(sa.Account.UID); uid != "" {
		id = trae.ProviderName + "-" + uid
	}
	return pluginapi.AuthData{
		Provider:    trae.ProviderName,
		ID:          id,
		FileName:    trae.AuthFileName(sa),
		Label:       label,
		StorageJSON: storage,
		Metadata:    metadata,
	}
}

// StartLogin begins a TRAE browser login: generate the machine/device id pair,
// open a local callback listener, build the login URL pointing at it, and
// return URL + state for the host to open and poll.
func StartLogin(raw []byte) ([]byte, error) {
	// 请求体可空（测试/调用方可直接拉起登录）：仅当携带 JSON 时才解析。
	var req pluginapi.AuthLoginStartRequest
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
	}
	trae.CacheSystemProxy(req.Host.ProxyURL)

	// Device shape of the TRAE CN client: 64-hex machine id + 15-digit device
	// id. Both go into the login URL and the stored credential, so every later
	// request sends the same pair.
	machineID, err := randHex(32)
	if err != nil {
		return nil, fmt.Errorf("start_login: %w", err)
	}
	deviceID, err := randDigits(15)
	if err != nil {
		return nil, fmt.Errorf("start_login: %w", err)
	}
	state, err := randHex(8)
	if err != nil {
		return nil, fmt.Errorf("start_login: %w", err)
	}
	startJanitorOnce()

	flow := &loginFlow{machineID: machineID, deviceID: deviceID, expires: time.Now().Add(loginTTL)}
	if err := flow.openCallbackListener(); err != nil {
		return nil, err
	}
	loginFlows.Store(state, flow)
	return wire.OKEnvelope(pluginapi.AuthLoginStartResponse{
		Provider:  trae.ProviderName,
		URL:       trae.BuildLoginURL(machineID, deviceID, state, flow.port),
		State:     state,
		ExpiresAt: time.Now().Add(loginTTL).UTC(),
	})
}

// PollLogin is a single-shot poll: pending until the local listener captured a
// callback, then it exchanges tokens, resolves the account, and returns the
// completed AuthData for the host to persist. Terminal states (unknown /
// expired state, exchange failure) are reported per the plugin contract.
func PollLogin(raw []byte) ([]byte, error) {
	var req pluginapi.AuthLoginPollRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	trae.CacheSystemProxy(req.Host.ProxyURL)
	state := strings.TrimSpace(req.State)
	if state == "" {
		return nil, fmt.Errorf("poll: empty state")
	}
	v, ok := loginFlows.Load(state)
	if !ok {
		return nil, fmt.Errorf("poll: unknown state (restart login)")
	}
	flow := v.(*loginFlow)
	if time.Now().After(flow.expires) {
		loginFlows.Delete(state)
		flow.close()
		return nil, fmt.Errorf("poll: login expired")
	}
	flow.mu.Lock()
	cb := flow.cb
	filled := flow.filled
	flow.mu.Unlock()
	if !filled {
		return wire.OKEnvelope(pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending, Message: "waiting for login"})
	}
	// This poll consumes the flow: close the listener and never revisit it.
	loginFlows.Delete(state)
	flow.close()

	// 登录期还没有凭据文件可带每凭据代理，出网走宿主系统代理
	// （ExchangeToken / GetUserInfo）。系统代理为空 → JSONClient 回退共享默认。
	sa, err := completeLogin(trae.JSONClient(req.Host.ProxyURL), flow, cb)
	if err != nil {
		return wire.OKEnvelope(pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusError, Message: err.Error()})
	}
	// Seed the credits note so the credential card shows a balance right away
	// instead of staying blank until the first refresh cycle. No AuthID exists
	// yet at login time, so the key falls back to the account uid.
	quota.RefreshNote(sa, "")
	return wire.OKEnvelope(pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: ToAuthData(sa)})
}

// completeLogin turns a captured callback into a credential: exchange the
// refresh token (or fall back to userJwt.Token), then resolve the account via
// GetUserInfo with the callback's userInfo as fallback.
func completeLogin(client *http.Client, flow *loginFlow, cb *trae.CallbackResult) (*trae.StoredAuth, error) {
	access, refresh, expiresAt := cb.AccessToken, cb.RefreshToken, cb.ExpiresAt
	if strings.TrimSpace(access) == "" && strings.TrimSpace(refresh) != "" {
		res, err := trae.ExchangeToken(client, refresh)
		if err != nil {
			return nil, fmt.Errorf("exchange_token: %w", err)
		}
		access = res.Token
		refresh = res.RefreshToken
		expiresAt = res.NormalizedExpiresAt()
	}
	if strings.TrimSpace(access) == "" {
		return nil, errors.New("no access token from callback")
	}
	if expiresAt == 0 {
		// userJwt fallback without an expiry: without a refresh token the host
		// would otherwise surface this credential for an immediate (and
		// impossible) refresh. Give it the default lifetime instead.
		expiresAt = time.Now().Unix() + trae.DefaultTokenLifetime
	}
	uid, nickname, enterpriseID := cb.UserID, cb.Nickname, cb.EnterpriseID
	// GetUserInfo is authoritative when it answers; a failure must not block
	// the login as long as the callback already carried the account.
	if u, n, e, err := trae.GetUserInfo(client, access); err == nil {
		uid, nickname, enterpriseID = u, n, e
	}
	if strings.TrimSpace(uid) == "" {
		return nil, errors.New("no uid after login")
	}
	return &trae.StoredAuth{
		Auth: trae.StoredTokens{
			AccessToken:  access,
			RefreshToken: refresh,
			ExpiresAt:    expiresAt,
			Domain:       trae.AuthDomain,
			ApiHost:      trae.APIHost,
			MachineID:    flow.machineID,
			DeviceID:     flow.deviceID,
		},
		Account: trae.StoredAccount{UID: uid, EnterpriseID: enterpriseID, Nickname: nickname},
	}, nil
}

// RefreshAuth exchanges the stored refresh token for a fresh one (rotation)
// and returns the updated AuthData; the host persists it. A 4xx/5xx from the
// upstream is surfaced with its HTTP status so the host can classify it
// (401 → disable / re-login) instead of treating it as a generic plugin error.
func RefreshAuth(raw []byte) ([]byte, error) {
	var req pluginapi.AuthRefreshRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	trae.CacheSystemProxy(req.Host.ProxyURL)
	sa, err := trae.ParseStored(req.StorageJSON)
	if err != nil {
		return nil, fmt.Errorf("refresh: %w", err)
	}
	// ExchangeToken 出网按该凭据的生效代理：请求元数据 proxy_url → 凭据文件
	// 顶层 proxy_url → 系统代理。
	proxy := trae.EffectiveProxy(req.Metadata, sa)
	res, err := trae.ExchangeToken(trae.JSONClient(proxy), sa.Auth.RefreshToken)
	if err != nil {
		return nil, classifyExchangeError(err)
	}
	sa.Auth.AccessToken = res.Token
	if strings.TrimSpace(res.RefreshToken) != "" {
		sa.Auth.RefreshToken = res.RefreshToken
	}
	sa.Auth.ExpiresAt = res.NormalizedExpiresAt()
	// A token refresh is the natural place to re-read the balance: the refreshed
	// credential is persisted anyway, so the note rides along at no extra cost.
	quota.RefreshNote(sa, req.AuthID)
	return wire.OKEnvelope(pluginapi.AuthRefreshResponse{Auth: ToAuthData(sa)})
}

// classifyExchangeError preserves the upstream HTTP status in the plugin error
// so the host's decodeEnvelopeResult can recover it.
func classifyExchangeError(err error) error {
	var se *trae.StatusError
	if errors.As(err, &se) {
		return wire.NewUpstreamError(se.Status, "", se.Error())
	}
	return err
}
