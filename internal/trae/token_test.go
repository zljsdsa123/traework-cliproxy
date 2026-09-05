package trae

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    &http.Request{},
	}
}

func fakeClient(fn roundTripFunc) *http.Client {
	if fn == nil {
		fn = func(r *http.Request) (*http.Response, error) { return jsonResp(500, `{}`), nil }
	}
	return &http.Client{Transport: fn}
}

func TestExchangeTokenRequestAndMSExpiry(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != APIBase+EpExchange {
			t.Fatalf("request URL = %s, want %s", r.URL, APIBase+EpExchange)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q", ct)
		}
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"ClientID":"` + ClientID + `"`, `"RefreshToken":"oldrt"`, `"ClientSecret":"-"`} {
			if !strings.Contains(string(body), want) {
				t.Fatalf("body %s missing %s", body, want)
			}
		}
		return jsonResp(200, `{"Result":{"Token":"newat","RefreshToken":"newrt","TokenExpireAt":1893456000000,"TokenExpireDuration":1209600}}`), nil
	})
	res, err := ExchangeToken(client, "oldrt")
	if err != nil {
		t.Fatalf("ExchangeToken: %v", err)
	}
	if res.Token != "newat" || res.RefreshToken != "newrt" {
		t.Fatalf("unexpected result: %+v", res)
	}
	// ms epoch → Unix seconds.
	if got := res.NormalizedExpiresAt(); got != 1893456000 {
		t.Fatalf("ms expiry not normalized: got %d want 1893456000", got)
	}
}

func TestExchangeTokenDurationFallback(t *testing.T) {
	res := &ExchangeResult{Token: "at", TokenExpireAt: 0, TokenExpireDuration: 3600}
	got := res.NormalizedExpiresAt()
	want := time.Now().Unix() + 3600
	if got < want-2 || got > want+2 {
		t.Fatalf("duration fallback off: got %d want ~%d", got, want)
	}
	// Positive expiry must win over duration.
	future := time.Now().Add(time.Hour).Unix()
	res.TokenExpireAt = future
	if got := res.NormalizedExpiresAt(); got != future {
		t.Fatalf("explicit future expiry not honored: got %d want %d", got, future)
	}
}

func TestNormalizeExpiresAtUnits(t *testing.T) {
	if got := NormalizeExpiresAt(1893456000000); got != 1893456000 {
		t.Fatalf("ms unit: got %d", got)
	}
	if got := NormalizeExpiresAt(1893456000); got != 1893456000 {
		t.Fatalf("s unit must pass through: got %d", got)
	}
}

func TestExchangeTokenHTTPError(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(401, `{"Error":"unauthorized"}`), nil
	})
	_, err := ExchangeToken(client, "rt")
	if err == nil {
		t.Fatal("expected error on 401")
	}
	var se *StatusError
	if !asStatusError(err, &se) || se.Status != 401 {
		t.Fatalf("status not carried: %v", err)
	}
}

func TestExchangeTokenMissingToken(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, `{"Result":{"RefreshToken":"rt"}}`), nil
	})
	if _, err := ExchangeToken(client, "rt"); err == nil {
		t.Fatal("expected error when Result.Token is empty")
	}
}

func TestGetUserInfoHeadersAndParse(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		if tok := r.Header.Get("X-Cloudide-Token"); tok != "at" {
			t.Fatalf("X-Cloudide-Token = %q, want at", tok)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"ReqSource":"IDE"`) {
			t.Fatalf("body missing ReqSource: %s", body)
		}
		return jsonResp(200, `{"Result":{"UserID":"u1","ScreenName":"nick","EnterpriseID":"ent"}}`), nil
	})
	uid, nickname, ent, err := GetUserInfo(client, "at")
	if err != nil {
		t.Fatalf("GetUserInfo: %v", err)
	}
	if uid != "u1" || nickname != "nick" || ent != "ent" {
		t.Fatalf("unexpected user info: %s %s %s", uid, nickname, ent)
	}
}

// TestGetUserInfoBareObject covers the endpoint's observed habit of answering
// the account object without the {Result:...} envelope.
func TestGetUserInfoBareObject(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, `{"UserID":"u2","ScreenName":"n2","TenantID":"t2"}`), nil
	})
	uid, _, ent, err := GetUserInfo(client, "at")
	if err != nil {
		t.Fatalf("GetUserInfo: %v", err)
	}
	if uid != "u2" || ent != "t2" {
		t.Fatalf("bare-object parse failed: %s ent=%s", uid, ent)
	}
}

func TestGetUserInfoFailsWithoutUID(t *testing.T) {
	client := fakeClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, `{"Result":{"ScreenName":"n"}}`), nil
	})
	if _, _, _, err := GetUserInfo(client, "at"); err == nil {
		t.Fatal("expected error when UserID is missing")
	}
}

// asStatusError is a tiny errors.As alias keeping the test compact.
func asStatusError(err error, target **StatusError) bool {
	for err != nil {
		if se, ok := err.(*StatusError); ok {
			*target = se
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
