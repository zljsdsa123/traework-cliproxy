package auth

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

// --- tiny fake-HTTP helpers (mirrored from internal/trae tests) ---------- //

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func fakeClient(fn roundTripFunc) *http.Client {
	if fn == nil {
		fn = func(r *http.Request) (*http.Response, error) { return jsonResp(500, `{}`), nil }
	}
	return &http.Client{Transport: fn}
}

func decodeEnvelope(t *testing.T, raw []byte) wire.Envelope {
	t.Helper()
	var env wire.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	return env
}

func newTestFlow(expires time.Time) *loginFlow {
	return &loginFlow{machineID: "m", deviceID: "d", expires: expires}
}

// --- ToAuthData / ParseAuth ---------------------------------------------- //

func TestToAuthData(t *testing.T) {
	sa := &trae.StoredAuth{
		Auth:    trae.StoredTokens{AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1893456000, MachineID: "m", DeviceID: "d", Domain: "trae.cn", ApiHost: "https://api.trae.com.cn"},
		Account: trae.StoredAccount{UID: "u1", EnterpriseID: "ent", Nickname: "昵称"},
	}
	d := ToAuthData(sa)
	if d.Provider != "traework" || d.ID != "traework-u1" || d.FileName != "trae-u1.json" || d.Label != "昵称" {
		t.Fatalf("unexpected AuthData: provider=%s id=%s file=%s label=%s", d.Provider, d.ID, d.FileName, d.Label)
	}
	if d.Metadata["type"] != "traework" {
		t.Fatalf("metadata type = %v, want traework (host routes files by it)", d.Metadata["type"])
	}
	// StorageJSON must be the nested shape the host (and traework2api) can read.
	var back trae.StoredAuth
	if err := json.Unmarshal(d.StorageJSON, &back); err != nil || back.Auth.AccessToken != "at" || back.Account.UID != "u1" {
		t.Fatalf("StorageJSON not a loadable credential: %v %+v", d.StorageJSON, back)
	}
}

// TestToAuthDataPublishesRefreshContract pins the host contract this plugin was
// silently violating: the host's refresh machinery reads only Metadata, never the
// nested StorageJSON. Dropping any of these keys disables refresh for every
// traework credential — no 401 retry (authHasRefreshCredential) and no proactive
// scheduling (shouldRefresh) — and the account dies with its access token.
func TestToAuthDataPublishesRefreshContract(t *testing.T) {
	sa := &trae.StoredAuth{
		Auth: trae.StoredTokens{
			AccessToken:  "at",
			RefreshToken: "rt",
			ExpiresAt:    1893456000,
		},
		Account: trae.StoredAccount{UID: "u1"},
	}
	d := ToAuthData(sa)

	// authHasRefreshCredential accepts either spelling; publish the canonical one.
	if got, _ := d.Metadata["refresh_token"].(string); got != "rt" {
		t.Fatalf("metadata refresh_token = %v, want rt (host gates refresh on it)", d.Metadata["refresh_token"])
	}
	if got, _ := d.Metadata["access_token"].(string); got != "at" {
		t.Fatalf("metadata access_token = %v, want at", d.Metadata["access_token"])
	}
	// expires_at must stay an integer: the host's parseTimeValue reads int64 as
	// Unix seconds, but a string only via explicit layouts/ParseInt.
	if got, ok := d.Metadata["expires_at"].(int64); !ok || got != 1893456000 {
		t.Fatalf("metadata expires_at = %#v, want int64(1893456000)", d.Metadata["expires_at"])
	}
	// refresh_interval_seconds drives the proactive refresh ahead of expiry.
	if got, ok := d.Metadata["refresh_interval_seconds"].(int); !ok || got != trae.RefreshLead {
		t.Fatalf("metadata refresh_interval_seconds = %#v, want %d", d.Metadata["refresh_interval_seconds"], trae.RefreshLead)
	}
}

func TestToAuthDataNoUID(t *testing.T) {
	sa := &trae.StoredAuth{Auth: trae.StoredTokens{AccessToken: "at"}}
	d := ToAuthData(sa)
	if d.ID != "traework" || d.FileName != "trae.json" || d.Label != "TRAE Work" {
		t.Fatalf("unexpected no-uid AuthData: %+v", d)
	}
}

func TestParseAuthForeign(t *testing.T) {
	req, _ := json.Marshal(pluginapi.AuthParseRequest{RawJSON: []byte(`{"provider":"something-else","token":"x"}`)})
	raw, err := ParseAuth(req)
	if err != nil {
		t.Fatalf("ParseAuth: %v", err)
	}
	env := decodeEnvelope(t, raw)
	var resp pluginapi.AuthParseResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if resp.Handled {
		t.Fatal("foreign credential must not be handled")
	}
}

func TestParseAuthRecognizesNested(t *testing.T) {
	req, _ := json.Marshal(pluginapi.AuthParseRequest{RawJSON: []byte(`{"auth":{"accessToken":"at","refreshToken":"rt"},"account":{"uid":"u9","nickname":"n9"}}`)})
	raw, err := ParseAuth(req)
	if err != nil {
		t.Fatalf("ParseAuth: %v", err)
	}
	env := decodeEnvelope(t, raw)
	var resp pluginapi.AuthParseResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if !resp.Handled || resp.Auth.FileName != "trae-u9.json" || resp.Auth.ID != "traework-u9" {
		t.Fatalf("nested credential not adopted: %+v", resp)
	}
}

// --- PollLogin state machine --------------------------------------------- //

func TestPollLoginEmptyState(t *testing.T) {
	req, _ := json.Marshal(pluginapi.AuthLoginPollRequest{State: " "})
	if _, err := PollLogin(req); err == nil {
		t.Fatal("expected error for empty state")
	}
}

func TestPollLoginUnknownState(t *testing.T) {
	req, _ := json.Marshal(pluginapi.AuthLoginPollRequest{State: "nope"})
	if _, err := PollLogin(req); err == nil {
		t.Fatal("expected error for unknown state")
	}
}

func TestPollLoginExpired(t *testing.T) {
	loginFlows.Store("dead", newTestFlow(time.Now().Add(-time.Minute)))
	t.Cleanup(func() { loginFlows.Delete("dead") })
	req, _ := json.Marshal(pluginapi.AuthLoginPollRequest{State: "dead"})
	if _, err := PollLogin(req); err == nil {
		t.Fatal("expected error for expired login")
	}
}

// TestPollLoginPending runs a real StartLogin (which binds a loopback
// listener) and asserts the first poll reports pending without consuming the
// flow.
func TestPollLoginPending(t *testing.T) {
	startRaw, err := StartLogin(nil)
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	var start pluginapi.AuthLoginStartResponse
	if err := json.Unmarshal(decodeEnvelope(t, startRaw).Result, &start); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if start.State == "" || start.URL == "" {
		t.Fatalf("start missing url/state: %+v", start)
	}
	t.Cleanup(func() {
		if v, ok := loginFlows.Load(start.State); ok {
			v.(*loginFlow).close()
			loginFlows.Delete(start.State)
		}
	})

	pollRaw, err := PollLogin(mustJSON(t, pluginapi.AuthLoginPollRequest{State: start.State}))
	if err != nil {
		t.Fatalf("PollLogin: %v", err)
	}
	var poll pluginapi.AuthLoginPollResponse
	if err := json.Unmarshal(decodeEnvelope(t, pollRaw).Result, &poll); err != nil {
		t.Fatalf("decode poll: %v", err)
	}
	if poll.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("status = %q, want pending", poll.Status)
	}
}

// --- completeLogin (token exchange + account resolution) ------------------ //

func TestCompleteLoginExchangePath(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, trae.EpExchange):
			return jsonResp(200, `{"Result":{"Token":"newat","RefreshToken":"newrt","TokenExpireAt":1893456000000,"TokenExpireDuration":1209600}}`), nil
		case strings.HasSuffix(r.URL.Path, trae.EpUserInfo):
			return jsonResp(200, `{"Result":{"UserID":"u1","ScreenName":"nick","EnterpriseID":"ent"}}`), nil
		}
		return jsonResp(500, `{}`), nil
	})
	flow := newTestFlow(time.Now().Add(time.Hour))
	sa, err := completeLogin(client, flow, &trae.CallbackResult{RefreshToken: "rt"})
	if err != nil {
		t.Fatalf("completeLogin: %v", err)
	}
	if sa.Auth.AccessToken != "newat" || sa.Auth.RefreshToken != "newrt" {
		t.Fatalf("tokens not exchanged: %+v", sa.Auth)
	}
	if sa.Auth.ExpiresAt != 1893456000 {
		t.Fatalf("ms expiry not normalized: %d", sa.Auth.ExpiresAt)
	}
	if sa.Account.UID != "u1" || sa.Account.Nickname != "nick" || sa.Account.EnterpriseID != "ent" {
		t.Fatalf("account not resolved: %+v", sa.Account)
	}
	if sa.Auth.MachineID != "m" || sa.Auth.DeviceID != "d" {
		t.Fatalf("machine/device pair lost: %+v", sa.Auth)
	}
}

// TestCompleteLoginUserJwtFallback pins the no-refresh-token callback branch:
// the access token comes straight from userJwt and no ExchangeToken is made.
func TestCompleteLoginUserJwtFallback(t *testing.T) {
	exchangeCalled := false
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, trae.EpExchange) {
			exchangeCalled = true
			return jsonResp(200, `{"Result":{"Token":"should-not-use"}}`), nil
		}
		return jsonResp(500, `{}`), nil // GetUserInfo may also fail; cb carries uid
	})
	flow := newTestFlow(time.Now().Add(time.Hour))
	sa, err := completeLogin(client, flow, &trae.CallbackResult{
		AccessToken: "jwt-at",
		UserID:      "u2",
		Nickname:    "n2",
	})
	if err != nil {
		t.Fatalf("completeLogin: %v", err)
	}
	if exchangeCalled {
		t.Fatal("ExchangeToken must not run when userJwt already provides a token")
	}
	if sa.Auth.AccessToken != "jwt-at" {
		t.Fatalf("userJwt token not used: %+v", sa.Auth)
	}
	if sa.Account.UID != "u2" || sa.Account.Nickname != "n2" {
		t.Fatalf("callback userInfo not adopted: %+v", sa.Account)
	}
}

// TestCompleteLoginGetUserInfoFallback pins login.sh's tolerance: GetUserInfo
// failing must not block the login when the callback already carried the
// account.
func TestCompleteLoginGetUserInfoFallback(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, trae.EpExchange) {
			return jsonResp(200, `{"Result":{"Token":"at2","RefreshToken":"rt2","TokenExpireAt":1893456000000}}`), nil
		}
		return jsonResp(500, `{}`), nil // GetUserInfo fails
	})
	flow := newTestFlow(time.Now().Add(time.Hour))
	sa, err := completeLogin(client, flow, &trae.CallbackResult{
		RefreshToken: "rt",
		UserID:       "u3",
		Nickname:     "n3",
		EnterpriseID: "t3",
	})
	if err != nil {
		t.Fatalf("completeLogin: %v", err)
	}
	if sa.Account.UID != "u3" || sa.Account.EnterpriseID != "t3" {
		t.Fatalf("callback userInfo must fall back on GetUserInfo failure: %+v", sa.Account)
	}
}

func TestCompleteLoginNoUID(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, trae.EpExchange) {
			return jsonResp(200, `{"Result":{"Token":"at","RefreshToken":"rt"}}`), nil
		}
		return jsonResp(500, `{}`), nil
	})
	if _, err := completeLogin(client, newTestFlow(time.Now().Add(time.Hour)), &trae.CallbackResult{RefreshToken: "rt"}); err == nil {
		t.Fatal("expected error when neither GetUserInfo nor callback yields a uid")
	}
}

// --- RefreshAuth ----------------------------------------------------------- //

func TestRefreshAuth(t *testing.T) {
	trae.SetSharedHTTPClientForTest(fakeClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, trae.EpExchange) {
			return jsonResp(200, `{"Result":{"Token":"refreshed-at","RefreshToken":"refreshed-rt","TokenExpireAt":1893456000000}}`), nil
		}
		return jsonResp(500, `{}`), nil
	}))
	t.Cleanup(trae.ResetSharedHTTPClientForTest)

	req, _ := json.Marshal(pluginapi.AuthRefreshRequest{StorageJSON: []byte(`{"auth":{"accessToken":"old-at","refreshToken":"old-rt","expiresAt":1,"machineId":"m","deviceId":"d"},"account":{"uid":"u1"}}`)})
	raw, err := RefreshAuth(req)
	if err != nil {
		t.Fatalf("RefreshAuth: %v", err)
	}
	var resp pluginapi.AuthRefreshResponse
	if err := json.Unmarshal(decodeEnvelope(t, raw).Result, &resp); err != nil {
		t.Fatalf("decode refresh: %v", err)
	}
	var sa trae.StoredAuth
	if err := json.Unmarshal(resp.Auth.StorageJSON, &sa); err != nil {
		t.Fatalf("decode storage: %v", err)
	}
	if sa.Auth.AccessToken != "refreshed-at" || sa.Auth.RefreshToken != "refreshed-rt" || sa.Auth.ExpiresAt != 1893456000 {
		t.Fatalf("refresh did not rotate tokens: %+v", sa.Auth)
	}
}

// TestRefreshAuthHTTPErrorSurfacesStatus pins that a 4xx from ExchangeToken
// reaches the host with its HTTP status so it can disable / re-login the
// credential instead of retrying forever.
func TestRefreshAuthHTTPErrorSurfacesStatus(t *testing.T) {
	trae.SetSharedHTTPClientForTest(fakeClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, trae.EpExchange) {
			return jsonResp(401, `{"Error":"bad refresh"}`), nil
		}
		return jsonResp(500, `{}`), nil
	}))
	t.Cleanup(trae.ResetSharedHTTPClientForTest)
	req, _ := json.Marshal(pluginapi.AuthRefreshRequest{StorageJSON: []byte(`{"auth":{"accessToken":"at","refreshToken":"bad-rt"},"account":{"uid":"u1"}}`)})
	_, err := RefreshAuth(req)
	if err == nil {
		t.Fatal("expected refresh error")
	}
	var upstream *wire.UpstreamError
	if !errors.As(err, &upstream) || upstream.Status != 401 {
		t.Fatalf("401 must survive as an UpstreamError, got %v", err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// --- device id shape ----------------------------------------------------- //

// TestRandDigits pins the TRAE CN client device-id shape: n decimal digits,
// first digit non-zero.
func TestRandDigits(t *testing.T) {
	for i := 0; i < 200; i++ {
		got, err := randDigits(15)
		if err != nil {
			t.Fatalf("randDigits: %v", err)
		}
		if len(got) != 15 {
			t.Fatalf("len = %d, want 15 (%q)", len(got), got)
		}
		for j, c := range got {
			if c < '0' || c > '9' {
				t.Fatalf("non-digit %q at %d (%q)", c, j, got)
			}
		}
		if got[0] == '0' {
			t.Fatalf("leading zero in %q", got)
		}
	}
	if _, err := randDigits(0); err == nil {
		t.Fatal("randDigits(0) must fail")
	}
}

// TestStartLoginDeviceShape pins the ids a new login generates: a 64-hex
// machine id and a 15-digit device id, both echoed in the login URL.
func TestStartLoginDeviceShape(t *testing.T) {
	raw, err := StartLogin(nil)
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	var start pluginapi.AuthLoginStartResponse
	if err := json.Unmarshal(decodeEnvelope(t, raw).Result, &start); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	t.Cleanup(func() {
		if v, ok := loginFlows.Load(start.State); ok {
			v.(*loginFlow).close()
			loginFlows.Delete(start.State)
		}
	})
	u, err := url.Parse(start.URL)
	if err != nil {
		t.Fatalf("login URL: %v", err)
	}
	q := u.Query()
	machine, device := q.Get("machine_id"), q.Get("device_id")
	if len(machine) != 64 {
		t.Fatalf("machine_id = %q, want 64 hex", machine)
	}
	if _, err := hex.DecodeString(machine); err != nil {
		t.Fatalf("machine_id not hex: %q", machine)
	}
	if len(device) != 15 {
		t.Fatalf("device_id = %q, want 15 digits", device)
	}
	for _, c := range device {
		if c < '0' || c > '9' {
			t.Fatalf("device_id not decimal: %q", device)
		}
	}
	if q.Get("x_machine_id") != machine || q.Get("x_device_id") != device {
		t.Fatalf("x_* params must echo machine_id/device_id: %s", u.String())
	}
}
