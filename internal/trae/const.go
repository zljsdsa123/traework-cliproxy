// Package trae is the ByteDance TRAE (Trae Work, SOLO CN) upstream: its login
// endpoint constants, the token-exchange protocol, the {Result:...} envelope
// its OAuth APIs answer with, and the on-disk credential shape.
//
// Nothing in here knows about cliproxy — it is the provider-facing half of the
// plugin, imported by the auth package. Constants come from the reverse
// engineering captured in traework2api's internal/upstream and login.sh.
package trae

const (
	// ProviderName is the id this plugin registers under inside cliproxy. It
	// must match both auth.identifier and the "type" field the host writes into
	// persisted credential files.
	ProviderName = "traework"
	// AuthFileBase is the credential file prefix the host persists for this
	// provider: trae-{uid}.json, mirroring traework2api's auths/ layout so files
	// are interchangeable between the two binaries.
	AuthFileBase = "trae"

	// ClientID is the TRAE SOLO stable oauth client id.
	ClientID      = "en1oxy7wnw8j9n"
	AppVersion    = "3.4.22"
	PluginVersion = "2.3.79943"

	// AuthorizeHost/Path is the browser login page.
	AuthorizeHost = "https://www.trae.cn"
	AuthorizePath = "/authorization"

	// APIHost is the ExchangeToken / GetUserInfo host.
	APIHost    = "https://api.trae.com.cn"
	AuthDomain = "trae.cn"

	// CallbackHost/Port is where the plugin listens to catch the login redirect.
	// TRAE pins its redirect to 127.0.0.1; the port falls back to a free one.
	CallbackHost = "127.0.0.1"
	CallbackPort = 18080
	CallbackPath = "/authorize"

	// EpExchange/EpUserInfo are the OAuth endpoints under APIHost.
	EpExchange = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	EpUserInfo = "/cloudide/api/v3/trae/GetUserInfo"

	// DefaultTokenLifetime is the fallback when an exchange omits a usable
	// expiry (login.sh uses 1209600 = 14 days).
	DefaultTokenLifetime = 14 * 24 * 3600

	// RefreshLead is how far ahead of the access token's expiry the credential is
	// refreshed. TRAE's chat API rejects an expired token outright, and the host
	// only reaches the executor's Refresh through a 401 retry — so the token has to
	// be renewed *before* it dies, not after. The host's auto-refresh scheduler
	// reads this back from the credential (Metadata["refresh_interval_seconds"],
	// published by auth.ToAuthData) and refreshes once the remaining lifetime
	// drops to it, which bounds the lead window to "at most one scheduler tick
	// late" (the loop checks every 5s; the host's own tick is 15m).
	//
	// 10h against TRAE's 14-day token is deliberately conservative: it costs one
	// exchange per ~13.5 days and leaves a wide margin for a laptop that sleeps
	// through the due time.
	RefreshLead = 10 * 3600
)

// llm_utils_chat / get_detail_param 常量（取自 traework2api internal/upstream，
// 实测可用，禁止改动）。IdeVersion 为 SOLO 对话接口声明的 IDE 版本；当前与
// AppVersion（登录/oauth 用）统一为同一版本号。
const (
	EpChat           = "/api/agent/v3/llm_utils_chat"
	EpGetDetailParam = "/api/ide/v1/get_detail_param"

	IdeAppID       = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"
	IdeVersion     = "3.4.22"
	IdeVersionCode = "20261118"
	DeviceBrand    = "83DG"
	OSVersion      = "Windows 11 Pro"
	Function       = "solo_work_lite"
	// FunctionSOLOAgent is SOLO's agent catalog. Doubao-Seed-Code is absent
	// from solo_work_lite and is only reachable through solo_agent (the
	// upstream answers 4001 "param is invalid" otherwise).
	FunctionSOLOAgent = "solo_agent"
)

// 固定模型清单的 config_name（llm_utils_chat 接受的值，见
// plugin.staticModels / executor.DefaultSOLOModel）。请求里的 model 会原样作为
// model/config_name 上报上游，所以这些值必须与 plugin 广告给宿主的模型 id 一致。
const (
	// ModelDeepSeekV41Flash1214 为 DeepSeek-V4.1-Flash-1214（12 月 14 日版）。
	// llm_utils_chat 不认这个名字（4001），只能走 agent-v3 create_agent_task
	// 通道（见 agentv3.go / IsAgentV3Model）。
	ModelDeepSeekV41Flash1214 = "deepseek-v4.1-flash-1214"
	// ModelDeepSeekV41Flash 为 DeepSeek-V4.1-Flash（1017 版，经 llm_utils_chat 实测可用）。
	ModelDeepSeekV41Flash = "deepseek-v4.1-flash"
	// ModelGLM53 为 GLM-5.3（1M 上下文，实测可用）。
	ModelGLM53 = "glm-5.3"
	// ModelDoubaoSeedCode 为 Doubao-Seed-Code（字节跳动编程模型）。
	ModelDoubaoSeedCode = "Doubao-Seed-Code"
)

// IsAgentV3Model reports whether model is served on the agent-v3
// create_agent_task transport rather than llm_utils_chat.
func IsAgentV3Model(model string) bool {
	return model == ModelDeepSeekV41Flash1214
}

// SoloFunction returns the llm_utils_chat function whose model catalog carries
// model. Most models live in solo_work_lite; Doubao-Seed-Code only appears in
// the agent catalog.
func SoloFunction(model string) string {
	if model == ModelDoubaoSeedCode {
		return FunctionSOLOAgent
	}
	return Function
}

// 积分（额度）查询常量。UgHost 是 user-growth / 计费域，与 APIHost（oauth）和
// AgentHost（对话）都不是同一个域；端点与报文取自 traework2api
// internal/upstream/constants.go 与 cmd/credit，实测可用。
//
// EpEntUsage 返回账号的权益包列表：每个包带 credits_limit（额度上限）与
// usage.credits_amount（已用），剩余 = limit - used。
const EpEntUsage = "/trae/api/v2/pay/ide_user_ent_usage"

const defaultUgHost = "https://api.trae.cn"

// UgHost is the user-growth / billing host. A var (not a const) so tests can
// point it at an httptest server, same as AgentHost / APIBase below.
var UgHost = defaultUgHost

// AgentHost is the chat API host. A var (not a const) so tests can point it at
// an httptest server, mirroring the APIBase pattern below.
const defaultAgentHost = "https://trae-api-cn.mchost.guru"

var AgentHost = defaultAgentHost

// APIBase is the API host used for token exchange and user-info lookups.
// It is a var (not a const) so tests can point it at an httptest server.
var APIBase = APIHost
