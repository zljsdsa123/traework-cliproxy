// Package plugin is the cliproxy RPC surface: it declares what the plugin can
// do and routes every host method to its handler.
//
// Adding a capability means adding a case here plus a flag in
// newRegistration's Capabilities.
package plugin

import (
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/auth"
	"github.com/zljsdsa123/traework-cliproxy/internal/executor"
	"github.com/zljsdsa123/traework-cliproxy/internal/quota"
	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

type identifierResponse struct {
	Identifier string `json:"identifier"`
}

func HandleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		return wire.OKEnvelope(newRegistration())
	case pluginabi.MethodModelStatic, pluginabi.MethodModelForAuth:
		return wire.OKEnvelope(pluginapi.ModelResponse{Provider: trae.ProviderName, Models: staticModels()})
	case pluginabi.MethodAuthIdentifier:
		return wire.OKEnvelope(identifierResponse{Identifier: trae.ProviderName})
	case pluginabi.MethodAuthParse:
		return auth.ParseAuth(request)
	case pluginabi.MethodAuthLoginStart:
		return auth.StartLogin(request)
	case pluginabi.MethodAuthLoginPoll:
		return auth.PollLogin(request)
	case pluginabi.MethodAuthRefresh:
		return auth.RefreshAuth(request)
	case pluginabi.MethodExecutorIdentifier:
		return wire.OKEnvelope(identifierResponse{Identifier: trae.ProviderName})
	case pluginabi.MethodExecutorExecute:
		return executor.Execute(request)
	case pluginabi.MethodExecutorExecuteStream:
		return executor.ExecuteStream(request)
	case pluginabi.MethodExecutorCountTokens:
		return executor.CountTokens(request)
	case pluginabi.MethodQuotaIdentifier:
		return wire.OKEnvelope(identifierResponse{Identifier: trae.ProviderName})
	case pluginabi.MethodQuotaDescribe:
		return quota.DescribeQuota(request)
	case pluginabi.MethodQuotaFetch:
		return quota.FetchQuota(request)
	case pluginabi.MethodQuotaReset:
		return quota.ResetQuota(request)
	default:
		// Model/executor methods are not advertised by the capability set, so
		// the host must not call them; anything else is unknown.
		return wire.ErrorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}
