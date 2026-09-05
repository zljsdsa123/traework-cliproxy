package trae

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// APIEnvelope is the generic {Result:...} wrapper the TRAE OAuth APIs answer
// with. The user-info endpoint occasionally returns the account object without
// the envelope, so callers fall back to the raw body.
type APIEnvelope struct {
	Result json.RawMessage `json:"Result"`
}

// ExchangeResult is the relevant fields of ExchangeToken's Result.
type ExchangeResult struct {
	Token               string `json:"Token"`
	RefreshToken        string `json:"RefreshToken"`
	TokenExpireAt       int64  `json:"TokenExpireAt"`
	TokenExpireDuration int64  `json:"TokenExpireDuration"`
}

// ExchangeToken exchanges a refresh token for a fresh access token; the refresh
// token itself rotates, so callers must persist the returned value.
func ExchangeToken(client *http.Client, refreshToken string) (*ExchangeResult, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, fmt.Errorf("exchange_token: empty refreshToken")
	}
	body, _ := json.Marshal(map[string]any{
		"ClientID":     ClientID,
		"RefreshToken": refreshToken,
		"ClientSecret": "-",
		"UserID":       "",
	})
	raw, err := DoJSON(client, http.MethodPost, APIBase+EpExchange, body, OAuthHeaders)
	if err != nil {
		return nil, err
	}
	var res ExchangeResult
	if err := unmarshalResultOrRaw(raw, &res); err != nil {
		return nil, fmt.Errorf("exchange_token: %w", err)
	}
	if strings.TrimSpace(res.Token) == "" {
		return nil, fmt.Errorf("exchange_token: no Token in result")
	}
	return &res, nil
}

// GetUserInfo fetches the account for an access token (uid / nickname /
// enterprise id). It sits behind the x-cloudide-token header, separate from the
// chat headers.
func GetUserInfo(client *http.Client, accessToken string) (uid, nickname, enterpriseID string, err error) {
	if strings.TrimSpace(accessToken) == "" {
		return "", "", "", fmt.Errorf("get_user_info: empty accessToken")
	}
	body, _ := json.Marshal(map[string]any{"ReqSource": "IDE", "IDEVersion": AppVersion})
	headers := func(r *http.Request) {
		OAuthHeaders(r)
		r.Header.Set("X-Cloudide-Token", accessToken)
	}
	raw, err := DoJSON(client, http.MethodPost, APIBase+EpUserInfo, body, headers)
	if err != nil {
		return "", "", "", err
	}
	var props struct {
		UserID       string `json:"UserID"`
		ScreenName   string `json:"ScreenName"`
		TenantID     string `json:"TenantID"`
		EnterpriseID string `json:"EnterpriseID"`
	}
	if err := unmarshalResultOrRaw(raw, &props); err != nil {
		return "", "", "", fmt.Errorf("get_user_info: %w", err)
	}
	uid = strings.TrimSpace(props.UserID)
	nickname = strings.TrimSpace(props.ScreenName)
	enterpriseID = strings.TrimSpace(firstNonEmpty(props.EnterpriseID, props.TenantID))
	if uid == "" {
		return "", "", "", fmt.Errorf("get_user_info: missing UserID")
	}
	return uid, nickname, enterpriseID, nil
}

// unmarshalResultOrRaw decodes a possibly-enveloped object: the OAuth APIs
// answer {Result:{...}}, but the user-info endpoint has been observed answering
// the bare object, so when no "Result" key is present the whole body is parsed
// instead.
func unmarshalResultOrRaw(raw []byte, out any) error {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return fmt.Errorf("parse envelope: %w", err)
	}
	target := raw
	if res, ok := probe["Result"]; ok && len(res) > 0 {
		target = res
	}
	if err := json.Unmarshal(target, out); err != nil {
		return fmt.Errorf("parse result: %w", err)
	}
	return nil
}

// NormalizeExpiresAt converts a millisecond epoch to seconds when the upstream
// returns one (TokenExpireAt arrives in either unit).
func NormalizeExpiresAt(v int64) int64 {
	if v > 1_000_000_000_000 {
		v /= 1000
	}
	return v
}

// NormalizedExpiresAt returns the access-token expiry in Unix seconds, favoring
// an explicit future expiry and otherwise falling back to the token duration.
func (r *ExchangeResult) NormalizedExpiresAt() int64 {
	at := NormalizeExpiresAt(r.TokenExpireAt)
	if at > time.Now().Unix() {
		return at
	}
	d := r.TokenExpireDuration
	if d <= 0 {
		d = DefaultTokenLifetime
	}
	return time.Now().Unix() + d
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
