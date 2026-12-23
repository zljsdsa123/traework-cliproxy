package trae

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestAgentV3EncryptRoundTrip(t *testing.T) {
	salt := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	nonce := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	plain := []byte(`{"hello":"world"}`)
	enc, err := EncryptAgentV3Payload(plain, salt, nonce, "1700000000")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if enc.RequestPin != "0001020304050607" || enc.RequestedAt != "1700000000" {
		t.Fatalf("pin/at = %q/%q", enc.RequestPin, enc.RequestedAt)
	}
	blob, _ := base64.StdEncoding.DecodeString(enc.Body)
	if string(blob[:12]) != string(nonce) {
		t.Fatalf("blob does not start with nonce")
	}
	got, err := DecryptAgentV3Payload(enc.Body, enc.RequestPin, enc.RequestedAt)
	if err != nil || string(got) != string(plain) {
		t.Fatalf("decrypt = %q, %v", got, err)
	}
	// Wrong AAD must fail authentication.
	if _, err := DecryptAgentV3Payload(enc.Body, enc.RequestPin, "1700000001"); err == nil {
		t.Fatal("tampered AAD decrypted")
	}
	// Tampered ciphertext must fail.
	blob[len(blob)-1] ^= 1
	if _, err := DecryptAgentV3Payload(base64.StdEncoding.EncodeToString(blob), enc.RequestPin, enc.RequestedAt); err == nil {
		t.Fatal("tampered ciphertext decrypted")
	}
}

func TestAgentV3DeviceShape(t *testing.T) {
	dev, mach := AgentV3Device("uid-1", "abc", "xyz")
	if len(dev) != 15 || !isAllDigits(dev) {
		t.Errorf("device = %q, want 15 digits", dev)
	}
	if len(mach) != 64 || !isHex(mach) {
		t.Errorf("machine = %q, want 64 hex", mach)
	}
	// Stable derivation, and a well-shaped device passes through.
	dev2, mach2 := AgentV3Device("uid-1", "abc", "xyz")
	if dev != dev2 || mach != mach2 {
		t.Error("device derivation not stable")
	}
	d, m := AgentV3Device("uid-1", "465892670905876", strings.Repeat("A", 64))
	if d != "465892670905876" || m != strings.Repeat("a", 64) {
		t.Errorf("passthrough = %q/%q", d, m)
	}
}

func TestAgentV3BuildBody(t *testing.T) {
	sa := &StoredAuth{
		Auth:    StoredTokens{AccessToken: "tok", DeviceID: "123456789012345", MachineID: strings.Repeat("a", 64)},
		Account: StoredAccount{UID: "uid-9"},
	}
	payload := map[string]any{
		"model": ModelDeepSeekV41Flash1214,
		"messages": []any{
			map[string]any{"role": "system", "content": "be brief"},
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": "yo",
				"tool_calls": []any{map[string]any{"id": "c1", "type": "function",
					"function": map[string]any{"name": "bash", "arguments": `{"cmd":"ls"}`}}}},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": "ok"},
			map[string]any{"role": "user", "content": "again"},
		},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "bash", "description": "run", "parameters": map[string]any{"type": "object"}}}},
	}
	body, err := BuildAgentV3TaskBody(sa, payload, ModelDeepSeekV41Flash1214, "high", "scope", "", "", nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if body["config_name"] != ModelDeepSeekV41Flash1214 || body["model_name"] != ModelDeepSeekV41Flash1214 {
		t.Errorf("config/model = %v/%v", body["config_name"], body["model_name"])
	}
	if body["agent_type"] != "solo_agent" || body["ide_version"] != AgentV3ClientVersion {
		t.Errorf("agent_type/ide_version = %v/%v", body["agent_type"], body["ide_version"])
	}
	if body["reasoning_effort_level"] != "high" {
		t.Errorf("effort = %v", body["reasoning_effort_level"])
	}
	extra := body["extra"].(map[string]any)
	if extra["auth_token"] != "tok" {
		t.Errorf("extra.auth_token = %v", extra["auth_token"])
	}
	if servers, _ := body["mcp_tool_list"].([]any); len(servers) != 1 {
		t.Errorf("mcp_tool_list = %v", body["mcp_tool_list"])
	}
	vars := body["render_context"].(map[string]any)["variables"].(string)
	for _, want := range []string{"User: again", "Assistant called tool bash", "Tool result (call_id=c1, name=bash)", "be brief"} {
		if !strings.Contains(vars, want) {
			t.Errorf("variables missing %q", want)
		}
	}
	// Same conversation → same conversation_id; new one → different.
	id1, _ := BuildAgentV3TaskBody(sa, payload, ModelDeepSeekV41Flash1214, "", "scope", "", "", nil)
	if id1["conversation_id"] != body["conversation_id"] {
		t.Error("conversation_id not stable")
	}
	other := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "other"}}}
	id2, _ := BuildAgentV3TaskBody(sa, other, ModelDeepSeekV41Flash1214, "", "scope", "", "", nil)
	if id2["conversation_id"] == body["conversation_id"] {
		t.Error("different conversation shared id")
	}
}

func TestAgentV3Collect(t *testing.T) {
	stream := "" +
		"event: task_created\ndata: {\"task_id\":\"t1\"}\n\n" +
		"event: thought\ndata: {\"thought\":\"OK\",\"reasoning_content\":\"hmm\"}\n\n" +
		"event: output\ndata: {\"response\":\"OK\"}\n\n" +
		"event: token_usage\ndata: {\"prompt_tokens\":5073,\"completion_tokens\":2,\"total_tokens\":5075,\"cache_read_input_tokens\":100,\"reasoning_tokens\":1}\n\n" +
		"event: turn_completion\ndata: {\"task_completion\":true}\n\n"
	var deltas []AgentV3Delta
	res, err := CollectAgentV3(strings.NewReader(stream), func(d AgentV3Delta) error {
		deltas = append(deltas, d)
		return nil
	})
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if res.Content != "OKOK" || res.Reasoning != "hmm" || res.FinishReason != "stop" {
		t.Errorf("result = %+v", res)
	}
	if len(deltas) != 2 {
		t.Errorf("deltas = %d, want 2", len(deltas))
	}
	if res.Usage["prompt_tokens"] != int64(5073) || res.Usage["total_tokens"] != int64(5075) {
		t.Errorf("usage = %v", res.Usage)
	}
	if _, ok := res.Usage["prompt_tokens_details"]; !ok {
		t.Errorf("cached detail missing: %v", res.Usage)
	}
}

func TestAgentV3CollectToolCallAndError(t *testing.T) {
	stream := "" +
		"event: tool_call\ndata: {\"toolcall_id\":\"tc1\",\"tool_name\":\"run_mcp\",\"arguments\":\"{\\\"tool_name\\\":\\\"client_bash\\\",\\\"args\\\":{\\\"cmd\\\":\\\"ls\\\"}}\"}\n\n" +
		"event: turn_completion\ndata: {\"task_completion\":false}\n\n"
	res, err := CollectAgentV3(strings.NewReader(stream), nil)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if res.FinishReason != "tool_calls" || len(res.ToolCalls) != 1 {
		t.Fatalf("result = %+v", res)
	}
	fn := res.ToolCalls[0]["function"].(map[string]any)
	if fn["name"] != "bash" {
		t.Errorf("tool name = %v, want bash", fn["name"])
	}
	if args, _ := fn["arguments"].(string); !strings.Contains(args, `"cmd":"ls"`) {
		t.Errorf("args = %v", fn["arguments"])
	}

	errStream := "event: error\ndata: {\"code\":4011,\"message\":\"rate limited\"}\n\n"
	_, err = CollectAgentV3(strings.NewReader(errStream), nil)
	se, ok := err.(*AgentV3StreamError)
	if !ok || se.Code != 4011 {
		t.Fatalf("err = %v, want AgentV3StreamError 4011", err)
	}
}
