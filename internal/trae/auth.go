package trae

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// StoredAuth is the on-disk shape of a TRAE credential, byte-compatible with
// traework2api's nested trae-{uid}.json.
//
// CPA merges its host-managed metadata as top-level keys of this same document,
// so a credential routed through its own proxy carries "proxy_url" here. The
// field is captured on parse so every outbound leg for the credential can be
// routed through the same proxy the management panel shows.
type StoredAuth struct {
	Auth     StoredTokens  `json:"auth"`
	Account  StoredAccount `json:"account"`
	ProxyURL string        `json:"proxy_url,omitempty"`
}

type StoredTokens struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    int64  `json:"expiresAt"`
	Domain       string `json:"domain"`
	ApiHost      string `json:"apiHost"`
	MachineID    string `json:"machineId"`
	DeviceID     string `json:"deviceId"`
}

type StoredAccount struct {
	UID          string `json:"uid"`
	EnterpriseID string `json:"enterpriseId"`
	Nickname     string `json:"nickname"`
}

// AuthFileName returns the host-facing credential file name for sa, mirroring
// traework2api's trae-{uid}.json convention so the two binaries share files.
func AuthFileName(sa *StoredAuth) string {
	if sa != nil {
		if uid := strings.TrimSpace(sa.Account.UID); uid != "" {
			return AuthFileBase + "-" + uid + ".json"
		}
	}
	return AuthFileBase + ".json"
}

// ParseStored parses the nested {auth,account} credential shape (the format
// both this plugin and traework2api's login.sh write). Extra top-level fields
// (e.g. the "type" the CPA host merges in) are ignored. A credential without an
// access token is rejected so the host can try other providers.
func ParseStored(raw []byte) (*StoredAuth, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("empty auth storage")
	}
	var sa StoredAuth
	if err := json.Unmarshal(raw, &sa); err != nil {
		return nil, fmt.Errorf("storage_parse_error: %w", err)
	}
	if strings.TrimSpace(sa.Auth.AccessToken) == "" {
		return nil, fmt.Errorf("parse_error: missing accessToken")
	}
	return &sa, nil
}
