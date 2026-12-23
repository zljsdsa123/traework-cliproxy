package plugin

import (
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

type registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      pluginapi.Metadata     `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}

type registrationCapability struct {
	ModelProvider         bool                         `json:"model_provider"`
	AuthProvider          bool                         `json:"auth_provider"`
	Executor              bool                         `json:"executor"`
	ExecutorModelScope    pluginapi.ExecutorModelScope `json:"executor_model_scope"`
	ExecutorInputFormats  []string                     `json:"executor_input_formats,omitempty"`
	ExecutorOutputFormats []string                     `json:"executor_output_formats,omitempty"`
	QuotaProvider         bool                         `json:"quota_provider"`
}

// newRegistration declares the full surface: auth + model providers + executor
// (chat-completions in/out, both scopes) + quota provider.
func newRegistration() registration {
	return registration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             trae.ProviderName,
			Version:          "0.2.0",
			Author:           "zljsdsa123",
			GitHubRepository: "https://github.com/zljsdsa123/traework-cliproxy",
		},
		Capabilities: registrationCapability{
			AuthProvider:          true,
			ModelProvider:         true,
			Executor:              true,
			ExecutorModelScope:    pluginapi.ExecutorModelScopeBoth,
			ExecutorInputFormats:  []string{"chat-completions"},
			ExecutorOutputFormats: []string{"chat-completions"},
			QuotaProvider:         true,
		},
	}
}

// staticModels 固定模型清单（与 workbuddy 的 staticModels 同构）。
// 模型全部 1M 上下文，来自动态拉取 get_detail_param 实测可用（config_name）。
func staticModels() []pluginapi.ModelInfo {
	const maxCompletionTokens int64 = 8192
	const contextLength int64 = 1000000
	specs := []struct {
		id   string
		name string
	}{
		{trae.ModelDeepSeekV41Flash1214, "DeepSeek V4.1 Flash 1214"},
		{trae.ModelGLM53, "GLM-5.3"},
		{trae.ModelDoubaoSeedCode, "Doubao-Seed-Code"},
	}
	models := make([]pluginapi.ModelInfo, 0, len(specs))
	for _, m := range specs {
		models = append(models, pluginapi.ModelInfo{
			ID:                         m.id,
			Object:                     "model",
			OwnedBy:                    trae.ProviderName,
			DisplayName:                m.name,
			Name:                       m.id,
			SupportedGenerationMethods: []string{"chat"},
			ContextLength:              contextLength,
			MaxCompletionTokens:        maxCompletionTokens,
			UserDefined:                true,
		})
	}
	return models
}
