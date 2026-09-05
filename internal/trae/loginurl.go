package trae

import (
	"fmt"
	"net/url"
)

// BuildLoginURL builds the TRAE authorization URL for one login flow. The
// machine/device pair is used both in the login URL and the resulting
// credential (later requests derive x-machine-id/x-device-id from this pair),
// so callers must keep them consistent. port is the plugin's local callback
// listener port, embedded in auth_callback_url so the browser redirect lands
// on the plugin.
func BuildLoginURL(machineID, deviceID, state string, port int) string {
	params := url.Values{}
	params.Set("login_version", "1")
	params.Set("auth_from", "solo")
	params.Set("login_channel", "native_ide")
	params.Set("plugin_version", PluginVersion)
	params.Set("auth_type", "local")
	params.Set("client_id", ClientID)
	params.Set("redirect", "0")
	params.Set("login_trace_id", state)
	params.Set("auth_callback_url", fmt.Sprintf("http://%s:%d%s", CallbackHost, port, CallbackPath))
	params.Set("machine_id", machineID)
	params.Set("device_id", deviceID)
	params.Set("x_device_id", deviceID)
	params.Set("x_machine_id", machineID)
	params.Set("x_device_brand", "PC")
	params.Set("x_device_type", "PC")
	params.Set("x_os_version", "1.0")
	params.Set("x_app_version", AppVersion)
	params.Set("x_app_type", "stable")
	return AuthorizeHost + AuthorizePath + "?" + params.Encode()
}
