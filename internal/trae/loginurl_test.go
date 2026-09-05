package trae

import (
	"net/url"
	"testing"
)

func TestBuildLoginURL(t *testing.T) {
	machineID, deviceID, state := "mac", "dev", "aabbccdd"
	u, err := url.Parse(BuildLoginURL(machineID, deviceID, state, CallbackPort))
	if err != nil {
		t.Fatalf("BuildLoginURL produced invalid URL: %v", err)
	}
	if u.Hostname() != "www.trae.cn" || u.Path != AuthorizePath {
		t.Fatalf("unexpected login page: %s", u.String())
	}
	q := u.Query()
	expects := map[string]string{
		"login_version":     "1",
		"auth_from":         "solo",
		"login_channel":     "native_ide",
		"plugin_version":    PluginVersion,
		"auth_type":         "local",
		"client_id":         ClientID,
		"redirect":          "0",
		"login_trace_id":    state,
		"auth_callback_url": "http://127.0.0.1:18080/authorize",
		"machine_id":        machineID,
		"device_id":         deviceID,
		"x_device_id":       deviceID,
		"x_machine_id":      machineID,
		"x_device_brand":    "PC",
		"x_device_type":     "PC",
		"x_os_version":      "1.0",
		"x_app_version":     AppVersion,
		"x_app_type":        "stable",
	}
	for key, want := range expects {
		if got := q.Get(key); got != want {
			t.Fatalf("%s = %q, want %q (URL: %s)", key, got, want, u.String())
		}
	}
	if got := q.Get("auth_callback_url"); got != "http://127.0.0.1:18080/authorize" {
		t.Fatalf("callback URL must echo the listener port: %s", got)
	}
}

func TestBuildLoginURLCustomPort(t *testing.T) {
	u, err := url.Parse(BuildLoginURL("m", "d", "s", 54321))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := u.Query().Get("auth_callback_url"); got != "http://127.0.0.1:54321/authorize" {
		t.Fatalf("callback URL must echo the random fallback port: %s", got)
	}
}
