// agentv3.go is the TRAE CN agent-v3 transport: POST {AgentV3Host}
// /api/agent/v3/create_agent_task, ported from trae2api-hub trae_agent_v3.py.
//
// The old SOLO llm_utils_chat endpoint does not know deepseek-v4.1-flash-1214
// (upstream answers 4001 "param is invalid"); the dated snapshot is only served
// on the agent-v3 task protocol the official Trae CN client uses for its agent
// chats. This file owns the wire format only:
//
//   - AES-256-GCM request-body encryption: key = AESBaseKey with its first 8
//     bytes XORed with the random x-request-pin salt, x-requested-at is the AAD,
//     body = base64(nonce || ciphertext || tag);
//   - flattening an OpenAI conversation into the single user_input prompt;
//   - native MCP tool declarations (server "client") and run_mcp unwrapping;
//   - SSE parsing for thought / output / tool_call / token_usage /
//     turn_completion.
package trae

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// AgentV3Origin is the host create_agent_task lives on (different from
// AgentHost used by llm_utils_chat). A var so tests can point it at httptest.
var AgentV3Origin = "https://api5-normal.mchost.guru"

const (
	EpCreateAgentTask = "/api/agent/v3/create_agent_task"

	// AgentV3ClientVersion / Code are the Trae CN client versions the task
	// protocol is aligned to (newer than the SOLO IdeVersion).
	AgentV3ClientVersion     = "3.4.38"
	AgentV3ClientVersionCode = "20261124"

	// AESBaseKey is the Trae client built-in key. Only the first 8 bytes are
	// XORed with the per-request salt; the rest is unchanged.
	AESBaseKey = "6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955"

	// HistoricalImagePlaceholder replaces images from earlier turns (only the
	// current turn's images are uploaded).
	HistoricalImagePlaceholder = "[历史图片（早前轮次已发过，本轮未重新附上）]"
)

// EncryptedPayload is the result of EncryptAgentV3Payload.
type EncryptedPayload struct {
	Body        string // base64(nonce || ct || tag)
	RequestPin  string // hex(salt8) → X-Request-Pin
	RequestedAt string // unix seconds → X-Requested-At (AAD)
}

// DeriveAgentV3Key XORs the first 8 bytes of baseKey with salt.
func DeriveAgentV3Key(baseKey, salt []byte) ([]byte, error) {
	if len(baseKey) != 32 {
		return nil, fmt.Errorf("base key must be 32 bytes")
	}
	if len(salt) != 8 {
		return nil, fmt.Errorf("salt must be 8 bytes")
	}
	key := make([]byte, 32)
	copy(key, baseKey)
	for i := 0; i < 8; i++ {
		key[i] ^= salt[i]
	}
	return key, nil
}

// EncryptAgentV3Payload seals plaintext the way the Trae client does. Zero
// salt/nonce/requestedAt are generated/filled automatically.
func EncryptAgentV3Payload(plaintext []byte, salt, nonce []byte, requestedAt string) (EncryptedPayload, error) {
	baseKey, err := hex.DecodeString(AESBaseKey)
	if err != nil {
		return EncryptedPayload{}, err
	}
	if salt == nil {
		salt = make([]byte, 8)
		if _, err := rand.Read(salt); err != nil {
			return EncryptedPayload{}, err
		}
	}
	if nonce == nil {
		nonce = make([]byte, 12)
		if _, err := rand.Read(nonce); err != nil {
			return EncryptedPayload{}, err
		}
	}
	if requestedAt == "" {
		requestedAt = strconv.FormatInt(time.Now().Unix(), 10)
	}
	key, err := DeriveAgentV3Key(baseKey, salt)
	if err != nil {
		return EncryptedPayload{}, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return EncryptedPayload{}, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, 12)
	if err != nil {
		return EncryptedPayload{}, err
	}
	sealed := gcm.Seal(nil, nonce, plaintext, []byte(requestedAt))
	blob := append(append(make([]byte, 0, len(nonce)+len(sealed)), nonce...), sealed...)
	return EncryptedPayload{
		Body:        base64.StdEncoding.EncodeToString(blob),
		RequestPin:  hex.EncodeToString(salt),
		RequestedAt: requestedAt,
	}, nil
}

// DecryptAgentV3Payload is the inverse of EncryptAgentV3Payload (tests/debug).
func DecryptAgentV3Payload(bodyB64, requestPin, requestedAt string) ([]byte, error) {
	baseKey, err := hex.DecodeString(AESBaseKey)
	if err != nil {
		return nil, err
	}
	salt, err := hex.DecodeString(requestPin)
	if err != nil {
		return nil, err
	}
	blob, err := base64.StdEncoding.DecodeString(bodyB64)
	if err != nil {
		return nil, err
	}
	if len(blob) < 12+16 {
		return nil, fmt.Errorf("encrypted body too short")
	}
	key, err := DeriveAgentV3Key(baseKey, salt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, 12)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, blob[:12], blob[12:], []byte(requestedAt))
}

// AgentV3Device returns the Trae CN chat device shape (15-digit id + 64-hex
// machine id), the same derivation trae2api-hub trae_fingerprint.cn_chat_device
// uses: an old-shaped device is hashed into the right shape instead of
// re-logging in.
func AgentV3Device(uid, deviceID, machineID string) (string, string) {
	dev := strings.TrimSpace(deviceID)
	if !isAllDigits(dev) || len(dev) != 15 {
		sum := sha256.Sum256([]byte("trae-cn-device\x00" + strings.TrimSpace(deviceID) + "\x00" + uid))
		// first 30 hex chars → number mod 9e14 + 1e14
		big, _ := strconv.ParseUint(hex.EncodeToString(sum[:15]), 16, 64) // 60 bits, fits
		dev = strconv.FormatUint(100000000000000+big%900000000000000, 10)
	}
	mach := strings.TrimSpace(machineID)
	if !isHex(mach) || len(mach) != 64 {
		sum := sha256.Sum256([]byte("trae-cn-machine\x00" + strings.TrimSpace(machineID) + "\x00" + uid))
		mach = hex.EncodeToString(sum[:])
	} else {
		mach = strings.ToLower(mach)
	}
	return dev, mach
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isHex(s string) bool {
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return s != ""
}

// newUUIDv4 returns a random RFC 4122 hex string without dashes (32 chars).
func randomHex(n int) string {
	b := make([]byte, (n+1)/2)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return hex.EncodeToString(b)[:n]
}

// randomUUID returns a v4 UUID string.
func randomUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// AgentV3Headers applies the Trae CN client headers create_agent_task expects
// (trae2api-hub trae_agent_v3.build_headers). pin/at are empty for unencrypted
// calls (image upload endpoints).
func AgentV3Headers(req *http.Request, sa *StoredAuth, pin, at string) {
	uid := sa.Account.UID
	dev, mach := AgentV3Device(uid, sa.Auth.DeviceID, sa.Auth.MachineID)
	atToken := sa.Auth.AccessToken
	trace := randomHex(32)
	span := trace[:16]
	nowMs := strconv.FormatInt(time.Now().UnixMilli(), 10)
	set := func(k, v string) { req.Header.Set(k, v) }
	set("Content-Type", "application/json")
	set("Accept", "text/event-stream")
	set("User-Agent", "TraeClient/TTNet")
	set("Authorization", "Cloud-IDE-JWT "+atToken)
	set("X-Cloudide-Token", atToken)
	set("X-Ide-Token", atToken)
	set("X-Uid", uid)
	set("X-App-Id", IdeAppID)
	set("App-Version", AgentV3ClientVersion)
	set("X-App-Version", AgentV3ClientVersion)
	set("X-Ide-Version", AgentV3ClientVersion)
	set("X-Ide-Version-Code", AgentV3ClientVersionCode)
	set("X-App-Version-Code", AgentV3ClientVersionCode)
	set("X-Ide-Version-Type", "stable")
	set("X-Plugin-Channel", "stable_cn")
	set("Package-Type", "stable_cn")
	set("X-Device-Id", dev)
	set("X-Machine-Id", mach)
	set("X-Device-Type", "windows")
	set("X-Device-Cpu", "Intel")
	set("X-Os-Version", OSVersion)
	set("X-Device-Brand", DeviceBrand)
	set("Request-Traffic-Type", "prod")
	set("X-User-Region", "CN")
	set("X-Harness", "1")
	set("X-Bridge-Transport", "aha")
	set("X-Agent-Host-Type", "0")
	set("X-Lgw-Req-Sdk-Type", "3")
	set("X-Custom-Trace-Id", trace)
	set("Traceparent", "00-"+trace+"-"+span+"-01")
	set("X-Flow-Traceparent", "04-"+trace+"-"+span+"-01")
	set("X-Request-Id", "req_"+randomUUID())
	set("X-Trae-Request-Id", randomUUID())
	if pin != "" {
		set("X-Request-Pin", pin)
	}
	if at != "" {
		set("X-Requested-At", at)
		set("X-Requested-At-Ms", nowMs)
	}
}

// ---------------------------------------------------------------------------
// Request body construction
// ---------------------------------------------------------------------------

type agentV3Image struct {
	Data []byte
	Mime string
}

// FlattenAgentV3Messages turns OpenAI messages into the single prompt text and
// collects only the current turn's images (trailing contiguous user run).
func FlattenAgentV3Messages(messages []map[string]any) (prompt string, images []agentV3Image, systemPrompt string, err error) {
	turnStart := len(messages)
	if n := len(messages); n > 0 {
		if lastRole(messages[n-1]) == "user" {
			turnStart = n - 1
			for turnStart > 0 && lastRole(messages[turnStart-1]) == "user" {
				turnStart--
			}
		}
	}
	callNames := map[string]string{}
	for _, msg := range messages {
		for _, call := range toolCallsOf(msg) {
			fn, _ := call["function"].(map[string]any)
			if fn == nil {
				continue
			}
			id, _ := call["id"].(string)
			name, _ := fn["name"].(string)
			if id != "" && name != "" {
				callNames[id] = name
			}
		}
	}
	var blocks, sys []string
	seenNonSystem := false
	for idx, msg := range messages {
		role := lastRole(msg)
		if role == "" {
			role = "user"
		}
		content := msg["content"]
		if role == "system" || role == "developer" {
			if text := renderParts(content, false, &images, nil); text != "" {
				sys = append(sys, text)
			}
			continue
		}
		seenNonSystem = true
		current := idx >= turnStart
		switch role {
		case "user":
			blocks = append(blocks, "User: "+renderParts(content, current, &images, nil))
		case "assistant":
			text := renderParts(content, false, &images, nil)
			out := "Assistant:"
			if text != "" {
				out = "Assistant: " + text
			}
			for _, call := range toolCallsOf(msg) {
				fn, _ := call["function"].(map[string]any)
				name := ""
				if fn != nil {
					name, _ = fn["name"].(string)
				}
				if name == "" {
					name, _ = call["name"].(string)
				}
				args := ""
				if fn != nil {
					switch a := fn["arguments"].(type) {
					case string:
						args = a
					case nil:
					default:
						b, _ := json.Marshal(a)
						args = string(b)
					}
				}
				cid, _ := call["id"].(string)
				out += fmt.Sprintf("\n[Assistant called tool %s (call_id=%s) with arguments: %s]", name, cid, args)
			}
			blocks = append(blocks, out)
		case "tool", "function":
			text := renderParts(content, false, &images, nil)
			cid, _ := msg["tool_call_id"].(string)
			name, _ := msg["name"].(string)
			if name == "" {
				name = callNames[cid]
			}
			label := fmt.Sprintf("Tool result (call_id=%s", cid)
			if name != "" {
				label += ", name=" + name
			}
			label += ")"
			blocks = append(blocks, label+":\n"+text)
		default:
			blocks = append(blocks, role+": "+renderParts(content, false, &images, nil))
		}
	}
	if !seenNonSystem || len(blocks) == 0 {
		return "", nil, "", fmt.Errorf("messages must contain a non-system message")
	}
	return strings.Join(blocks, "\n\n"), images, strings.Join(sys, "\n\n"), nil
}

func lastRole(msg map[string]any) string {
	role, _ := msg["role"].(string)
	return strings.ToLower(strings.TrimSpace(role))
}

func toolCallsOf(msg map[string]any) []map[string]any {
	raw, ok := msg["tool_calls"].([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// renderParts renders message content to text. Images in the current turn are
// decoded (data: URLs only) and appended to images with an [Image #N] marker;
// other images become HistoricalImagePlaceholder.
func renderParts(content any, current bool, images *[]agentV3Image, _ any) string {
	var pieces []string
	for _, part := range contentParts(content) {
		if url, ok := partImageURL(part); ok {
			if current {
				data, mime, err := parseInlineImage(url)
				if err == nil {
					*images = append(*images, agentV3Image{Data: data, Mime: mime})
					pieces = append(pieces, fmt.Sprintf("[Image #%d]", len(*images)))
					continue
				}
				pieces = append(pieces, "[image omitted: "+err.Error()+"]")
			} else {
				pieces = append(pieces, HistoricalImagePlaceholder)
			}
			continue
		}
		if text := partText(part); text != "" {
			pieces = append(pieces, text)
		}
	}
	return strings.TrimSpace(strings.Join(pieces, "\n"))
}

func contentParts(content any) []any {
	switch c := content.(type) {
	case string:
		return []any{c}
	case []any:
		return c
	case map[string]any:
		return []any{c}
	case nil:
		return nil
	default:
		return []any{fmt.Sprint(c)}
	}
}

func partText(part any) string {
	switch p := part.(type) {
	case string:
		return p
	case map[string]any:
		ptype, _ := p["type"].(string)
		ptype = strings.ToLower(ptype)
		if ptype == "text" || ptype == "input_text" || ptype == "output_text" || ptype == "" {
			if v, ok := p["text"].(string); ok {
				return v
			}
			if v, ok := p["text"]; ok && v != nil {
				return fmt.Sprint(v)
			}
			if ptype == "" {
				if v, ok := p["content"].(string); ok {
					return v
				}
			}
		}
		if ptype == "text" {
			if v, ok := p["content"].(string); ok {
				return v
			}
		}
	}
	return ""
}

func partImageURL(part any) (string, bool) {
	p, ok := part.(map[string]any)
	if !ok {
		return "", false
	}
	if img, ok := p["image_url"].(map[string]any); ok {
		if u, ok := img["url"].(string); ok {
			return u, true
		}
	}
	if img, ok := p["image_url"].(string); ok {
		return img, true
	}
	ptype, _ := p["type"].(string)
	ptype = strings.ToLower(ptype)
	if ptype == "image_url" || ptype == "image" || ptype == "input_image" {
		for _, k := range []string{"url", "image", "data"} {
			if u, ok := p[k].(string); ok && u != "" {
				return u, true
			}
			if m, ok := p[k].(map[string]any); ok {
				if u, ok := m["url"].(string); ok {
					return u, true
				}
			}
		}
	}
	if _, has := p["image_url"]; has {
		return "", false
	}
	return "", false
}

var imageMimeExt = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpg",
	"image/webp": "webp",
	"image/gif":  "gif",
}

func parseInlineImage(url string) ([]byte, string, error) {
	if !strings.HasPrefix(url, "data:") {
		return nil, "", fmt.Errorf("only inline base64 data URLs are supported")
	}
	header, encoded, ok := strings.Cut(url, ",")
	if !ok || encoded == "" {
		return nil, "", fmt.Errorf("invalid data URL")
	}
	mime := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(header), "data:"), ";base64"))
	if _, ok := imageMimeExt[mime]; !ok {
		return nil, "", fmt.Errorf("unsupported image type")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return nil, "", fmt.Errorf("invalid base64 image")
	}
	if len(data) > 8*1024*1024 {
		return nil, "", fmt.Errorf("image too large")
	}
	return data, mime, nil
}

// agentV3ToolSpecs builds the mcp_tool_list / mcp_tool_name for the payload's
// tools; returns the client tool names too (for run_mcp unwrapping).
func agentV3ToolSpecs(payload map[string]any) (toolServers []any, toolNames map[string]any, names []string) {
	var choiceName string
	if c, ok := payload["tool_choice"].(string); ok {
		low := strings.ToLower(strings.TrimSpace(c))
		if low == "none" {
			return nil, map[string]any{}, nil
		}
		if low != "" && low != "auto" && low != "required" && low != "any" {
			choiceName = strings.TrimSpace(c)
		}
	} else if m, ok := payload["tool_choice"].(map[string]any); ok {
		if fn, ok := m["function"].(map[string]any); ok {
			choiceName, _ = fn["name"].(string)
		} else {
			choiceName, _ = m["name"].(string)
		}
		choiceName = strings.TrimSpace(choiceName)
	}
	tools, _ := payload["tools"].([]any)
	specs := []any{}
	seen := map[string]bool{}
	for _, item := range tools {
		t, ok := item.(map[string]any)
		if !ok {
			continue
		}
		fn := t
		if f, ok := t["function"].(map[string]any); ok {
			fn = f
		}
		name, _ := fn["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || seen[name] || (choiceName != "" && name != choiceName) {
			continue
		}
		desc, _ := fn["description"].(string)
		params := fn["parameters"]
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		var schema string
		if s, ok := params.(string); ok {
			if json.Valid([]byte(s)) {
				schema = s
			} else {
				schema = `{"type":"object","properties":{}}`
			}
		} else {
			b, _ := json.Marshal(params)
			schema = string(b)
		}
		specs = append(specs, map[string]any{
			"name":         name,
			"full_label":   "client_" + name,
			"description":  desc,
			"input_schema": schema,
		})
		names = append(names, name)
		seen[name] = true
	}
	if len(specs) == 0 {
		return nil, map[string]any{}, nil
	}
	servers := []any{map[string]any{
		"server_name":               "client",
		"defer_loading_server_name": "client",
		"tools":                     specs,
	}}
	return servers, map[string]any{"client": names}, names
}

// agentV3ConversationKey derives the stable conversation identity from an
// explicit session or the first user text.
func agentV3ConversationKey(messages []map[string]any, explicitSession, scope string) string {
	if explicitSession != "" {
		return "agent-v3-session|" + scope + "|" + explicitSession
	}
	first := ""
	for _, msg := range messages {
		if lastRole(msg) != "user" {
			continue
		}
		switch c := msg["content"].(type) {
		case string:
			first = strings.TrimSpace(c)
		case []any:
			var parts []string
			for _, part := range c {
				if t := partText(part); t != "" {
					parts = append(parts, t)
				}
			}
			first = strings.TrimSpace(strings.Join(parts, "\n"))
		case map[string]any:
			first = strings.TrimSpace(partText(c))
		}
		if first != "" {
			break
		}
	}
	if first == "" {
		head := messages
		if len(head) > 1 {
			head = head[:1]
		}
		b, _ := json.Marshal(head)
		first = string(b)
	}
	return "agent-v3-first|" + scope + "|" + first
}

// AgentV3ConversationID hashes the conversation key into a stable UUID.
func AgentV3ConversationID(messages []map[string]any, explicitSession, scope string) string {
	sum := sha256.Sum256([]byte(agentV3ConversationKey(messages, explicitSession, scope)))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// AgentV3Effort maps an OpenAI reasoning effort onto the Trae-native level the
// 1214 model accepts (light / high / extra_high); default high.
func AgentV3Effort(payload map[string]any) string {
	req := ""
	if v, ok := payload["reasoning_effort"].(string); ok {
		req = v
	}
	if req == "" {
		if m, ok := payload["reasoning"].(map[string]any); ok {
			req, _ = m["effort"].(string)
		}
	}
	if req == "" {
		if m, ok := payload["thinking"].(map[string]any); ok {
			req, _ = m["effort"].(string)
			if req == "" {
				req, _ = m["level"].(string)
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(req)) {
	case "":
		return "high"
	case "none", "off", "disabled":
		return ""
	case "light", "low":
		return "light"
	case "high", "medium":
		return "high"
	case "extra_high", "xhigh", "max":
		return "extra_high"
	default:
		return "high"
	}
}

func agentV3Variables(uid, deviceID, modelKey, prompt, systemPrompt string) map[string]any {
	now := time.Now()
	weekday := now.Weekday().String()
	var custom any
	if systemPrompt != "" {
		custom = systemPrompt
	}
	return map[string]any{
		"agent_name":                      "Agent",
		"agent_type":                      "solo_agent",
		"is_solo_mode":                    true,
		"is_in_chat_mode":                 false,
		"is_in_plan_v2":                   true,
		"finish_tool_name":                "finish",
		"response_can_be_text":            true,
		"native_function_call":            true,
		"is_auto_mode":                    false,
		"powered_by":                      modelKey,
		"date":                            now.Format("2006-01-02"),
		"current_time":                    now.Format("20060102") + " 00:00:00, " + weekday,
		"user_timezone":                   "Asia/Shanghai",
		"workspace_folder":                "",
		"workspace_folders":               "",
		"workspace_rule":                  "",
		"global_rule":                     "",
		"left_turns":                      nil,
		"enable_multi_agent_reader":       false,
		"sub_agents":                      nil,
		"parent_agent_instruction":        nil,
		"user_auto_run_prompt":            nil,
		"custom_agent_prompt":             custom,
		"system_type":                     "Windows",
		"locale":                          "zh-cn",
		"language_settings":               "zh-cn",
		"environment_context":             "",
		"os_version":                      OSVersion,
		"available_commands":              nil,
		"actived_environments":            "",
		"supported_environments":          "",
		"init_env_enabled":                "true",
		"has_terminal_info":               true,
		"max_terminals_count":             5,
		"available_terminals_count":       0,
		"available_terminals":             "<available_terminal>\nNo available terminals. Running command will automatically create a new terminal.\n</available_terminal>",
		"terminal_shell_type":             "powershell7+",
		"memory_info":                     nil,
		"project_chat_memory_folder":      "",
		"chat_memory_folder":              "",
		"project_id_for_chat_memory":      "",
		"enable_chat_memory_with_history": false,
		"enable_todo_list":                true,
		"empty_todo_list":                 true,
		"current_filename":                "",
		"brand":                           "Trae",
		"hash_workspace":                  false,
		"hash_code":                       0,
		"hash_file":                       0,
		"hash_folder":                     0,
		"is_command":                      false,
		"identifier":                      "",
		"is_inline_chat":                  false,
		"badge_clickable":                 true,
		"workspace_path":                  "",
		"file_path":                       nil,
		"is_workspace_folder_changed":     false,
		"is_worktree":                     false,
		"home_dir":                        "",
		"unique_user_id":                  firstNonEmptyStr(deviceID, uid),
		"workspace_id":                    "",
		"user_data_dir":                   "",
		"skills_dir":                      nil,
		"vm_session_base_dir":             nil,
		"work_dir":                        nil,
		"upload_dir":                      nil,
		"design_libraries_dir":            nil,
		"enable_terminal_tool":            nil,
		"enable_plan_mode":                nil,
		"language":                        "",
		"raw_input":                       prompt,
		"input":                           prompt,
		"doc_type":                        "",
		"sandbox_mode_enabled":            "true",
		"sandbox_filesystem_config":       "",
		"sandbox_network_config":          nil,
		"ralph_loop_context":              nil,
		"is_scheduled_task":               nil,
	}
}

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// AgentV3Uploader uploads an image for the task and returns its image_id.
type AgentV3Uploader func(data []byte, mime string) (string, error)

// BuildAgentV3TaskBody builds the create_agent_task JSON body (trae2api-hub
// build_task_body). uploader may be nil when the request has no images.
func BuildAgentV3TaskBody(sa *StoredAuth, payload map[string]any, modelKey, effort, scope, explicitSession, conversationID string, uploader AgentV3Uploader) (map[string]any, error) {
	uid := sa.Account.UID
	deviceID, _ := AgentV3Device(uid, sa.Auth.DeviceID, sa.Auth.MachineID)
	var messages []map[string]any
	if raw, ok := payload["messages"].([]any); ok {
		for _, m := range raw {
			if mm, ok := m.(map[string]any); ok {
				messages = append(messages, mm)
			}
		}
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("messages must be an array")
	}
	prompt, images, systemPrompt, err := FlattenAgentV3Messages(messages)
	if err != nil {
		return nil, err
	}
	var imageIDs []string
	for _, img := range images {
		if uploader == nil {
			return nil, fmt.Errorf("image uploader unavailable")
		}
		id, err := uploader(img.Data, img.Mime)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("image upload returned an empty image_id")
		}
		imageIDs = append(imageIDs, strings.TrimSpace(id))
	}
	userMessages := []any{map[string]any{"type": "text", "text_content": prompt}}
	queryItems := []any{map[string]any{"type": "text", "data": map[string]any{"content": prompt}}}
	for _, id := range imageIDs {
		userMessages = append(userMessages, map[string]any{"type": "image", "image_id": id})
		queryItems = append(queryItems, map[string]any{"type": "image", "data": map[string]any{"image_id": id}})
	}
	queryBytes, _ := json.Marshal(queryItems)
	query := string(queryBytes)
	toolServers, toolNames, _ := agentV3ToolSpecs(payload)
	var rawRules []any
	if systemPrompt != "" {
		rawRules = append(rawRules, map[string]any{
			"file_path": "SYSTEM_INSTRUCTIONS.md",
			"content":   systemPrompt,
			"rule_type": "always_apply",
		})
	}
	convID := conversationID
	if convID == "" {
		convID = AgentV3ConversationID(messages, explicitSession, scope)
	}
	variables := agentV3Variables(uid, deviceID, modelKey, prompt, systemPrompt)
	varsBytes, _ := json.Marshal(variables)
	body := map[string]any{
		"agent_id":              nil,
		"tunnel_id":             nil,
		"is_custom_model":       false,
		"provider":              "",
		"conversation_id":       convID,
		"session_id":            randomHex(24),
		"user_id":               uid,
		"device_id":             deviceID,
		"ide_version":           AgentV3ClientVersion,
		"plugin_channel":        "stable_cn",
		"agent_type":            "solo_agent",
		"function":              "solo_agent",
		"config_name":           modelKey,
		"model_name":            modelKey,
		"config_source":         1,
		"agent_version":         "v3",
		"mode_type":             2,
		"is_solo_mode":          true,
		"session_type":          "side_chat",
		"permission_profile_id": "auto_approval",
		"extra":                 map[string]any{"auth_token": sa.Auth.AccessToken, "user_scope": "marscode"},
		"query":                 query,
		"user_input": map[string]any{
			"id":       randomHex(24),
			"messages": userMessages,
			"query":    query,
		},
		"history_id_list":     []any{},
		"missing_history":     nil,
		"available_tool_list": []any{},
		"mcp_tool_list":       toolServers,
		"mcp_tool_name":       toolNames,
		"render_context": map[string]any{
			"variables":  string(varsBytes),
			"references": map[string]any{},
		},
		"request_seq":          1,
		"queue_id":             nil,
		"custom_agent_list":    []any{},
		"custom_subagent_info": map[string]any{},
		"extra_config": map[string]any{
			"disable_parallel_agent":                    true,
			"enable_todo_list":                          true,
			"enable_core_memory":                        false,
			"enable_ask_user_question_tool_user_config": true,
			"enable_init_command_user_config":           false,
			"enable_chat_memory_user_config":            false,
			"enable_cloud_memory_client_config":         false,
			"disable_exit_plan_mode_tool":               true,
			"visible_session_ids":                       nil,
			"hooks_configured":                          false,
		},
		"skill_list":                         []any{},
		"skill_list_changed":                 false,
		"access_type":                        0,
		"is_remote_req":                      false,
		"mcp_folder_base_path":               "",
		"enable_decouple_model_extra_config": true,
		"history_message_limit":              600,
		"raw_rules":                          rawRulesOrEmpty(rawRules),
	}
	if effort != "" {
		body["reasoning_effort_level"] = effort
	}
	return body, nil
}

func rawRulesOrEmpty(r []any) []any {
	if r == nil {
		return []any{}
	}
	return r
}

// OpenAgentV3Task encrypts bodyBytes and POSTs it to create_agent_task; the
// caller owns closing the returned body.
func OpenAgentV3Task(client *http.Client, sa *StoredAuth, bodyBytes []byte) (*http.Response, error) {
	enc, err := EncryptAgentV3Payload(bodyBytes, nil, nil, "")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(AgentV3Origin, "/")+EpCreateAgentTask, strings.NewReader(enc.Body))
	if err != nil {
		return nil, err
	}
	AgentV3Headers(req, sa, enc.RequestPin, enc.RequestedAt)
	return client.Do(req)
}

// ---------------------------------------------------------------------------
// SSE parsing
// ---------------------------------------------------------------------------

type AgentV3Event struct {
	Event string
	Data  map[string]any
	Raw   string
}

// AgentV3StreamError is an upstream business error delivered in the stream.
type AgentV3StreamError struct {
	Code int64
	Msg  string
}

func (e *AgentV3StreamError) Error() string {
	return fmt.Sprintf("agent-v3 error %d: %s", e.Code, e.Msg)
}

// ScanAgentV3 reads the create_agent_task SSE stream and calls onEvent per
// event; onEvent returning an error stops the scan.
func ScanAgentV3(r io.Reader, onEvent func(AgentV3Event) error) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var event string
	var dataLines []string
	emit := func() (AgentV3Event, bool) {
		if event == "" && len(dataLines) == 0 {
			return AgentV3Event{}, false
		}
		ev := AgentV3Event{Event: strings.TrimSpace(event), Raw: strings.Join(dataLines, "\n")}
		event = ""
		dataLines = nil
		if strings.TrimSpace(ev.Raw) != "" {
			var m map[string]any
			if json.Unmarshal([]byte(ev.Raw), &m) == nil {
				ev.Data = m
			}
		}
		return ev, true
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if ev, ok := emit(); ok {
				if e := onEvent(ev); e != nil {
					return e
				}
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		default:
			if event == "" && len(dataLines) == 0 && strings.HasPrefix(strings.TrimSpace(line), "{") {
				dataLines = append(dataLines, strings.TrimSpace(line))
			}
		}
		if err == io.EOF {
			if ev, ok := emit(); ok {
				if e := onEvent(ev); e != nil {
					return e
				}
			}
			return nil
		}
	}
}

func eventErrCode(m map[string]any) (int64, string) {
	code := asInt64(m["code"])
	msg, _ := m["message"].(string)
	if msg == "" {
		msg, _ = m["msg"].(string)
	}
	if e, ok := m["error"].(map[string]any); ok {
		if code == 0 {
			code = asInt64(e["code"])
		}
		if msg == "" {
			msg, _ = e["message"].(string)
		}
	}
	return code, msg
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	}
	return 0
}

// AgentV3Delta is one piece of output mapped to OpenAI delta shape.
type AgentV3Delta struct {
	Content   string
	Reasoning string
}

// AgentV3Result is the folded result of one agent-v3 turn.
type AgentV3Result struct {
	Content      string
	Reasoning    string
	ToolCalls    []map[string]any
	FinishReason string
	Usage        map[string]any
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func normalizeFinish(r string) string {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "end_turn":
		return "stop"
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	case "stop", "tool_calls", "length", "content_filter":
		return strings.ToLower(strings.TrimSpace(r))
	}
	return ""
}

// CollectAgentV3 consumes a create_agent_task SSE stream into one result,
// calling onDelta (optional) for each text/reasoning piece as it arrives.
func CollectAgentV3(r io.Reader, onDelta func(AgentV3Delta) error) (AgentV3Result, error) {
	var res AgentV3Result
	res.FinishReason = "stop"
	// collect tool call slots
	type slotT struct {
		id        string
		name      string
		fragments []any
	}
	order := []string{}
	slots := map[string]*slotT{}
	finish := ""
	taskCompletion := true
	sawCompletion := false
	hasText := false
	usageRaw := map[string]any{}
	err := ScanAgentV3(r, func(ev AgentV3Event) error {
		d := ev.Data
		switch ev.Event {
		case "error":
			code, msg := eventErrCode(d)
			if d == nil {
				msg = ev.Raw
			}
			return &AgentV3StreamError{Code: code, Msg: msg}
		case "thought":
			reasoning, _ := d["reasoning_content"].(string)
			thought, _ := d["thought"].(string)
			if thought != "" {
				hasText = true
				res.Content += thought
			}
			res.Reasoning += reasoning
			if (reasoning != "" || thought != "") && onDelta != nil {
				return onDelta(AgentV3Delta{Content: thought, Reasoning: reasoning})
			}
		case "output", "message":
			reasoning, _ := d["reasoning_content"].(string)
			text, _ := d["response"].(string)
			if text == "" {
				text, _ = d["content"].(string)
			}
			if text != "" {
				hasText = true
				res.Content += text
			}
			res.Reasoning += reasoning
			if (reasoning != "" || text != "") && onDelta != nil {
				return onDelta(AgentV3Delta{Content: text, Reasoning: reasoning})
			}
		case "tool_call":
			tcid := firstStr(d, "toolcall_id", "tool_call_id", "toolCallId")
			name := firstStr(d, "tool_name", "name")
			if tcid == "" && name == "" {
				return nil
			}
			key := tcid
			if key == "" {
				key = "name:" + name
			}
			s := slots[key]
			if s == nil {
				id := tcid
				if id == "" {
					id = "call_" + randomHex(24)
				}
				s = &slotT{id: id}
				slots[key] = s
				order = append(order, key)
			}
			if name != "" {
				s.name = name
			}
			if args, ok := d["arguments"]; ok && args != nil && args != "" {
				s.fragments = append(s.fragments, args)
			} else if args, ok := d["args"]; ok && args != nil {
				s.fragments = append(s.fragments, args)
			}
		case "token_usage":
			src := d
			if u, ok := d["usage"].(map[string]any); ok {
				src = u
			}
			for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "reasoning_tokens",
				"cache_creation_input_tokens", "cache_read_input_tokens", "cached_tokens",
				"prompt_cache_hit_tokens", "prompt_cache_miss_tokens", "credits", "credit"} {
				if v, ok := src[k]; ok && v != nil {
					usageRaw[k] = v
				}
			}
			if _, ok := src["prompt_tokens"]; !ok && src["input_tokens"] != nil {
				usageRaw["prompt_tokens"] = asInt64(src["input_tokens"])
			}
			if _, ok := src["completion_tokens"]; !ok && src["output_tokens"] != nil {
				usageRaw["completion_tokens"] = asInt64(src["output_tokens"])
			}
			if _, ok := usageRaw["total_tokens"]; !ok {
				usageRaw["total_tokens"] = asInt64(usageRaw["prompt_tokens"]) + asInt64(usageRaw["completion_tokens"])
			}
		case "turn_completion":
			sawCompletion = true
			if v, ok := d["task_completion"].(bool); ok {
				taskCompletion = v
			}
			if r := normalizeFinish(firstStr(d, "finish_reason", "stop_reason")); r != "" {
				finish = r
			}
		case "done", "chat_done":
			sawCompletion = true
			if r := normalizeFinish(firstStr(d, "finish_reason", "stop_reason")); r != "" {
				finish = r
			}
		}
		return nil
	})
	if err != nil {
		return AgentV3Result{}, err
	}
	for i, key := range order {
		s := slots[key]
		name, args := unwrapRunMCP(s.name, mergeToolArgs(s.fragments))
		if name == "" {
			continue
		}
		argsJSON, _ := json.Marshal(args)
		res.ToolCalls = append(res.ToolCalls, map[string]any{
			"index": i, "id": s.id, "type": "function",
			"function": map[string]any{"name": name, "arguments": string(argsJSON)},
		})
	}
	if len(res.ToolCalls) > 0 {
		if !sawCompletion {
			return AgentV3Result{}, fmt.Errorf("agent-v3 stream ended before turn_completion")
		}
		if finish == "" || finish == "stop" || finish == "tool_calls" {
			res.FinishReason = "tool_calls"
		} else {
			res.FinishReason = finish
		}
	} else {
		if !sawCompletion {
			return AgentV3Result{}, fmt.Errorf("agent-v3 stream ended before turn_completion")
		}
		if !hasText {
			if !taskCompletion {
				return AgentV3Result{}, fmt.Errorf("agent-v3 turn ended with task_completion=false and no content")
			}
			return AgentV3Result{}, fmt.Errorf("agent-v3 returned empty content")
		}
		if finish != "" {
			res.FinishReason = finish
		}
	}
	if len(usageRaw) > 0 {
		res.Usage = agentV3UsageToOpenAI(usageRaw)
	}
	return res, nil
}

// mergeToolArgs merges create_agent_task argument fragments (cumulative
// snapshots or per-key deltas) into a JSON object.
func mergeToolArgs(fragments []any) map[string]any {
	type slot struct {
		s     string
		raw   any
		isStr bool
	}
	acc := map[string]*slot{}
	var order []string
	for _, fr := range fragments {
		obj, ok := fr.(map[string]any)
		if !ok {
			if s, isStr := fr.(string); isStr {
				var m map[string]any
				if json.Unmarshal([]byte(s), &m) == nil {
					obj, ok = m, true
				}
			}
		}
		if !ok {
			continue
		}
		for k, v := range obj {
			sl := acc[k]
			if sl == nil {
				sl = &slot{}
				acc[k] = sl
				order = append(order, k)
			}
			if s, isStr := v.(string); isStr {
				if s == "" {
					continue
				}
				sl.isStr = true
				if sl.s != "" && strings.HasPrefix(s, sl.s) {
					sl.s = s
				} else {
					sl.s += s
				}
			} else {
				sl.raw = v
			}
		}
	}
	out := map[string]any{}
	for _, k := range order {
		sl := acc[k]
		if sl.isStr {
			out[k] = sl.s
		} else if sl.raw != nil {
			out[k] = sl.raw
		}
	}
	return out
}

// unwrapRunMCP turns run_mcp{server_name,tool_name,args} into the real name/args.
func unwrapRunMCP(name string, args map[string]any) (string, map[string]any) {
	if name == "run_mcp" {
		inner := firstStr(args, "tool_name", "name")
		if inner != "" {
			if strings.HasPrefix(inner, "client_") && len(inner) > len("client_") {
				inner = inner[len("client_"):]
			}
			a, ok := args["args"]
			if !ok || a == nil {
				a = args["arguments"]
			}
			var m map[string]any
			switch x := a.(type) {
			case map[string]any:
				m = x
			case string:
				if json.Unmarshal([]byte(x), &m) != nil {
					m = map[string]any{"arguments": x}
				}
			}
			if m == nil {
				m = map[string]any{}
			}
			return inner, m
		}
	}
	return name, args
}

// agentV3UsageToOpenAI normalises the merged token_usage into OpenAI usage.
func agentV3UsageToOpenAI(u map[string]any) map[string]any {
	prompt := asInt64(u["prompt_tokens"])
	completion := asInt64(u["completion_tokens"])
	total := asInt64(u["total_tokens"])
	if total == 0 {
		total = prompt + completion
	}
	out := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      total,
	}
	cached := int64(0)
	reported := false
	for _, k := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_cache_hit_tokens"} {
		if _, ok := u[k]; ok {
			reported = true
			cached = asInt64(u[k])
			break
		}
	}
	if reported {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
	}
	if cr, ok := u["cache_creation_input_tokens"]; ok {
		out["cache_creation_input_tokens"] = asInt64(cr)
	}
	if r, ok := u["reasoning_tokens"]; ok {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": asInt64(r)}
	}
	if c, ok := u["credits"]; ok {
		out["credits"] = asInt64(c)
	}
	return out
}
