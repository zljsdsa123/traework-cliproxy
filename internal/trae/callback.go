package trae

import (
	"encoding/json"
	"net/url"
	"strings"
)

// CallbackResult is the parsed TRAE login redirect payload captured by the
// plugin's local listener.
type CallbackResult struct {
	RefreshToken string // refresh token from the callback, or userJwt.RefreshToken
	UserID       string
	Nickname     string
	EnterpriseID string
	// AccessToken is the userJwt.Token fallback used when the callback carries
	// no refresh token (then no ExchangeToken round-trip is possible).
	AccessToken string
	ExpiresAt   int64
}

// ParseCallback extracts the tokens and account from the query of the
// 127.0.0.1/authorize redirect. Mirrors traework2api's login.sh: the refresh
// token may arrive directly or inside userJwt, and userInfo/userJwt are
// URL-encoded JSON values.
func ParseCallback(q url.Values) CallbackResult {
	var res CallbackResult
	res.RefreshToken = strings.TrimSpace(q.Get("refreshToken"))

	var ui struct {
		UserID     string `json:"UserID"`
		ScreenName string `json:"ScreenName"`
		TenantID   string `json:"TenantID"`
	}
	if raw := q.Get("userInfo"); raw != "" && DecodeJSONParam(raw, &ui) {
		res.UserID = ui.UserID
		res.Nickname = ui.ScreenName
		res.EnterpriseID = strings.TrimSpace(ui.TenantID)
	}

	var uj struct {
		Token         string `json:"Token"`
		RefreshToken  string `json:"RefreshToken"`
		TokenExpireAt int64  `json:"TokenExpireAt"`
	}
	if raw := q.Get("userJwt"); raw != "" && DecodeJSONParam(raw, &uj) {
		if res.RefreshToken == "" {
			res.RefreshToken = strings.TrimSpace(uj.RefreshToken)
		}
		if res.AccessToken == "" && strings.TrimSpace(uj.Token) != "" {
			res.AccessToken = strings.TrimSpace(uj.Token)
			res.ExpiresAt = NormalizeExpiresAt(uj.TokenExpireAt)
		}
	}
	return res
}

// DecodeJSONParam parses a (possibly URL-encoded) JSON string parameter.
// url.ParseQuery already decoded one layer of the value; when that does not
// parse, unescape one more layer and retry — TRAE has been observed to encode
// the JSON payload twice.
func DecodeJSONParam(raw string, out any) bool {
	if raw == "" {
		return false
	}
	if err := json.Unmarshal([]byte(raw), out); err == nil {
		return true
	}
	unescaped, err := url.QueryUnescape(raw)
	if err != nil {
		return false
	}
	return json.Unmarshal([]byte(unescaped), out) == nil
}
