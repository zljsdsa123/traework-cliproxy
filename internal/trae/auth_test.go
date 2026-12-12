package trae

import (
	"testing"
)

func TestParseStoredNested(t *testing.T) {
	raw := []byte(`{"account":{"uid":"u1","enterpriseId":"ent","nickname":"nick"},"auth":{"accessToken":"at","refreshToken":"rt","expiresAt":1893456000,"domain":"trae.cn","apiHost":"https://api.trae.com.cn","machineId":"m","deviceId":"d"}}`)
	sa, err := ParseStored(raw)
	if err != nil {
		t.Fatalf("ParseStored: %v", err)
	}
	if sa.Account.UID != "u1" || sa.Auth.AccessToken != "at" || sa.Auth.MachineID != "m" {
		t.Fatalf("unexpected parse: %+v", sa)
	}
}

// TestParseStoredIgnoresHostTypeField pins the CPA-host contract: the on-disk
// file has "type" merged at the top level, and parsing must ignore it rather
// than reject the credential.
func TestParseStoredIgnoresHostTypeField(t *testing.T) {
	raw := []byte(`{"auth":{"accessToken":"at","refreshToken":"rt","expiresAt":1},"account":{"uid":"u1"},"type":"traework"}`)
	if _, err := ParseStored(raw); err != nil {
		t.Fatalf("host-merged type field must be ignored, got %v", err)
	}
}

func TestParseStoredMissingAccessToken(t *testing.T) {
	if _, err := ParseStored([]byte(`{"account":{"uid":"u1"},"auth":{"refreshToken":"rt"}}`)); err == nil {
		t.Fatal("expected error for missing accessToken")
	}
}

func TestParseStoredRejectsForeign(t *testing.T) {
	if _, err := ParseStored([]byte(`{"foo":"bar"}`)); err == nil {
		t.Fatal("expected error for non-TRAE payload")
	}
	if _, err := ParseStored([]byte(``)); err == nil {
		t.Fatal("expected error for empty payload")
	}
}
