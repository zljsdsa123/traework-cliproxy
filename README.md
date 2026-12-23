# traework-cliproxy

把字节跳动 TRAE（Trae Work，SOLO CN）封装成 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)（下称 CPA）的**原生动态插件**，注册为 `traework` provider。
插件以 `-buildmode=c-shared` 编译成 `.dylib`/`.so`，由 CPA 宿主 dlopen 加载，通过 C ABI + JSON-RPC 双向通信。

**当前里程碑（M3）**：登入 → 认证文件（auth provider：parse / login.start / login.poll / refresh）＋ 固定模型清单（model provider：`deepseek-v4.1-flash-1214` / `glm-5.3` / `Doubao-Seed-Code`，1M 上下文）＋ **executor 对话转发**（chat-completions in/out；`deepseek-v4.1-flash-1214` 走 agent-v3 `create_agent_task`（AES-256-GCM 请求体，移植自 trae2api-hub `trae_agent_v3.py`），其余转发 /api/agent/v3/llm_utils_chat；上游 SSE ↔ OpenAI 流互转）＋ **积分追踪与主动额度查询**（管理中心可随时实时查询额度，积分耗尽自动冷却换号）。

## 出站代理

插件的 TRAE 上游出网（对话 / token 刷新 / 登录换 token / 积分探测）跟随 CPA 的代理语义，不再各自裸连：

- **系统代理**：读宿主带 `Host` 的请求（auth.parse / login.* / refresh）上报的全局 `proxy-url`（CPA 配置 `proxy-url`）。executor 对话请求不带 `Host`，因此插件把它缓存在进程内作回退——宿主每次扫描/刷新凭据都会带来最新的系统代理。
- **认证文件单独配置代理**：在凭据文件顶层加 `"proxy_url": "..."`（CPA 面板改 proxy_url 时也会写入同一个字段），该账号的对话 / 刷新 / 积分探测就单独走这个代理，覆盖系统代理。
- **支持协议**：`http` / `https` / `socks5` / `socks5h`，用户名密码带在 URL 里（`socks5://user:pass@host:1080`）；`direct` 或 `none` 显式绕过全局与环境代理。解析与传输复用 CPA 自带的 `sdk/proxyutil`，与宿主其余出网路径同一套语义。
- **优先级**：请求元数据 `proxy_url` → 凭据文件顶层 `proxy_url` → 系统代理 → 直连/继承环境代理。任一环节写 `direct`/`none` 即显式直连。
- **失败即放行**：代理配置非法/不支持时回退默认直连并记日志，不会让一条坏代理把请求整条打断。

```json
// auths/trae-{uid}.json 顶层加一行即可让该账号走独立代理：
{
  "auth": { "...": "…" },
  "account": { "uid": "…" },
  "type": "traework",
  "proxy_url": "socks5://127.0.0.1:1080"
}
```

## 积分追踪

余额取自 TRAE 的 `ide_user_ent_usage` 接口，策略如下：

- **余额来源**：`POST https://api.trae.cn/trae/api/v2/pay/ide_user_ent_usage`，把各权益包的 `credits_limit - usage.credits_amount` 求和。多个包（月度套餐 + 赠送包）叠加，全部用尽才算耗尽。
- **查询时机**：请求进来发现缓存过期时（TTL 6h），以及管理端主动查询时。没有后台定时器 —— 探测是懒触发的。
- **主动查询**：插件实现 CPA v8 的 `QuotaProvider`（`quota.identifier` / `quota.describe` / `quota.fetch`）。管理中心对 traework 凭据点「查询额度」或调用 `POST /v8/management/quota/fetch` 时会实时探测上游（绕过 6h 缓存），只返回求和后的总额度和剩余积分；TRAE 没有重置积分接口，因此 `supports_reset` 为 false。
- **展示**：额度只在管理中心的额度查询里展示，不再写入凭据的 `note` 字段。
- **耗尽处理**：探到 0，或上游报 SOLO 业务码 1005（plan 权益不足）/ HTTP 402 / 429 → 本地冷却 30 分钟并向宿主返回 429，宿主据此换号；冷却期满自动重新探测，充值或月度重置后自行恢复。
- **失败即放行**：探测失败（网络错误、响应里没有权益包）一律放行请求，以上游判定为准 —— 绝不因为查不到余额就挡住一个正常凭据。

> 余额只随接口探测变化，不做按请求的本地扣减估算：TRAE 的 `token_usage` 事件只有 token 数、不含积分消耗，没有可用的数据源。

## 登入原理

TRAE 登录是**回调驱动**的：登录页强制把登录成功后的凭证重定向到一个 `127.0.0.1` 回调地址，上游不提供服务端 state 轮询接口。
所以本插件把回调监听器内嵌在插件进程里：

1. `auth.login.start`：随机生成 machine_id / device_id（与落盘凭证同源），在 `127.0.0.1:18080`（被占则随机端口）起一个临时 HTTP 监听器，把登录链接的 `auth_callback_url` 指向它，返回 `{url, state}` 给宿主。
2. 宿主/用户打开登录链接，浏览器登录（手机号/验证码）。
3. 登录成功，浏览器自动重定向到插件本地监听器，插件捕获 `refreshToken/userInfo/userJwt`。
4. `auth.login.poll`（宿主前端轮询）：发现回调 → `ExchangeToken` 换 access token（refreshToken 轮换）→ `GetUserInfo` 拿 uid/nickname/enterpriseId → 组装 `StoredAuth` 返回。
5. 宿主把返回的 `AuthData` 落盘为认证文件 `{authDir}/trae-{uid}.json`（默认 `~/.cli-proxy-api/auths/trae-{uid}.json`）。

> 浏览器需与 CPA 宿主同机（回调走 127.0.0.1）。

## 认证文件格式

落盘路径 `{authDir}/trae-{uid}.json`，内容分 `auth`（令牌与设备标识）、`account`（账号信息）两段嵌套，外加 CPA 宿主合并的顶级 `type: "traework"` 字段。

```json
{
  "auth": {
    "accessToken": "…",
    "refreshToken": "…",
    "expiresAt": 1893456000,
    "domain": "trae.cn",
    "apiHost": "https://api.trae.com.cn",
    "machineId": "…",
    "deviceId": "…"
  },
  "account": {
    "uid": "…",
    "enterpriseId": "…",
    "nickname": "…"
  },
  "type": "traework"
}
```

## 项目结构

```
main.go                  C ABI：cgo preamble、//export、hostCall、writeResponse（全仓唯一 cgo 文件）
internal/plugin/         RPC 分发（register / auth.* / model.* / executor.*）
internal/auth/           登入流程：loginFlow + 本地回调监听器 + StartLogin/PollLogin/RefreshAuth/ParseAuth
internal/trae/           上游：常量、StoredAuth、ExchangeToken/GetUserInfo、登录链构造、回调解析、SOLO 聊天头与流式客户端
internal/executor/       对话转发：OpenAI→SOLO 请求改写（rewrite）、SOLO SSE→OpenAI 流/聚合（sse）、Execute/ExecuteStream（execute）
internal/quota/          积分追踪：余额探测与缓存（credits）、请求前置检查（gate）、上游失败分类（classify）、QuotaProvider 主动查询（provider）
internal/wire/           跨边界 JSON 信封（Envelope / UpstreamError）
internal/hostrpc/        host 传输注入（SetTransport / StreamEmit / StreamClose / Log / AuthSave）
```

依赖单一方向：`main → plugin → {auth, executor, quota} → trae`；`wire` / `hostrpc` 是叶子，`trae` 不 import 本仓任何包。

## Executor 说明

- 上游 `llm_utils_chat` 只接受流式，所以无论宿主是否流式，一律流式打上游：非流式路径把 SSE 折叠回单个 `chat.completion`。
- 请求体改写（OpenAI → SOLO：`config_name`/`model`/`function`/content 数组化/tool_call 字段归一化）在 `internal/executor/rewrite.go`；SSE 事件转换（`output`/`token_usage`/`done`/`error` → OpenAI chunk）在 `internal/executor/sse.go`。
- **提示词调整**（与 qoder-cliproxy 同款）：发往上游前，对 `system` / `developer` 消息里的 agent 身份开场白做最小改写（Claude Code 身份行、`You are <X>, an agent/assistant`、`You are ... powered by/running on ...`、Kimi Code），规避上游内容过滤；用户消息保持原样。另对全部消息清洗两条固定 Claude Code 模板短语（身份行 / `Main branch` 注入）。改写发生在 `PrepareBody` 之前。
- 上游 `event:error`（1005 plan 权益不足）在非流式路径映射为 429 `plan_exhausted` 供宿主冷却；HTTP 级失败按状态透传，5xx/408 标记 retryable。

## 构建与安装

```bash
# 测试（纯 Go 逻辑，无需 CPA）
go test ./...

# 本地开发闭环（macOS + homebrew 装的 CPA）
./install.sh
# 可覆盖: CLIPROXY_PLUGIN_DIR / CLIPROXY_CONF / PLUGIN_ARCH

# 手动编译（产物是 c-shared 动态库）
CGO_ENABLED=1 go build -buildmode=c-shared -o traework.dylib .
```

编译硬约束：`CGO_ENABLED=1` 必须开启；`GOARCH` 必须与 CPA 实例一致；产物旁的 `.h` 头文件无用，install 脚本会删掉。

## 验证

1. `go test ./...`、`go vet ./...`
2. `./install.sh` 后 CPA 日志出现 `plugin loaded ... plugin_id=traework`
3. 面板 `http://127.0.0.1:8317/management.html` →「OAuth 登录」→ 找到 `traework` 卡片 → 登录
4. 登录完成后确认 `~/.cli-proxy-api/auths/trae-{uid}.json` 内容为上述格式

## 约定

- 代码注释英文，用户可见文本（登录页提示等）中文。
- 提交信息：`type(scope): 中文描述`。
- `trae-*.json`（含 token）与编译产物在 `.gitignore` 中，切勿提交。