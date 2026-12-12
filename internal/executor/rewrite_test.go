package executor

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPrepareBodySetsSOLOMapping(t *testing.T) {
	in := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":false,"tools":[]}`
	out := PrepareBody([]byte(in))
	if string(out) == in {
		t.Fatal("PrepareBody returned input unchanged")
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if obj["stream"] != true {
		t.Errorf("stream = %v, want true", obj["stream"])
	}
	if obj["function"] != "solo_work_lite" {
		t.Errorf("function = %v, want solo_work_lite", obj["function"])
	}
	if obj["config_name"] != "deepseek-v4.1-flash" || obj["model"] != "deepseek-v4.1-flash" {
		t.Errorf("config_name/model = %v/%v, want deepseek-v4.1-flash", obj["config_name"], obj["model"])
	}
	msgs := obj["messages"].([]any)
	m0 := msgs[0].(map[string]any)
	content, ok := m0["content"].([]any)
	if !ok {
		t.Fatalf("content was not rewritten to array: %v", m0["content"])
	}
	part := content[0].(map[string]any)
	if part["type"] != "text" || part["text"] != "hi" {
		t.Errorf("content part = %v, want {type:text text:hi}", part)
	}
}

func TestPrepareBodyDefaultModel(t *testing.T) {
	out := PrepareBody([]byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if obj["config_name"] != DefaultSOLOModel {
		t.Errorf("config_name = %v, want %s", obj["config_name"], DefaultSOLOModel)
	}
}

func TestPrepareBodyAssistantToolCallsToFunctionCall(t *testing.T) {
	in := `{"model":"glm-5.3","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"hz\"}"}}]},{"role":"tool","tool_call_id":"call_1","content":"sunny"}]}`
	out := PrepareBody([]byte(in))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj["messages"].([]any)
	assistant := msgs[0].(map[string]any)
	tcs := assistant["tool_calls"].([]any)
	tc := tcs[0].(map[string]any)
	if _, hasFn := tc["function"]; hasFn {
		t.Error("OpenAI `function` was not removed")
	}
	fc, ok := tc["function_call"].(map[string]any)
	if !ok {
		t.Fatalf("function_call not present: %v", tc)
	}
	if fc["name"] != "get_weather" {
		t.Errorf("function_call.name = %v, want get_weather", fc["name"])
	}
	// 无 name 的 tool_call 剔除
	inBad := `{"model":"glm-5.3","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"x","type":"function","function":{"name":""}}]}]}`
	outBad := PrepareBody([]byte(inBad))
	var objBad map[string]any
	_ = json.Unmarshal(outBad, &objBad)
	msgBad := objBad["messages"].([]any)[0].(map[string]any)
	if _, has := msgBad["tool_calls"]; has {
		t.Errorf("nameless tool_call was not dropped: %v", msgBad["tool_calls"])
	}
}

func TestPrepareBodyToolChoiceAndToolsNormalization(t *testing.T) {
	in := `{"model":"glm-5.3","tool_choice":"none","tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}}],"messages":[{"role":"user","content":"x"}]}`
	out := PrepareBody([]byte(in))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, has := obj["tool_choice"]; has {
		t.Error("tool_choice none should be deleted")
	}
	if _, has := obj["tools"]; has {
		t.Error("tools should be deleted when tool_choice is none")
	}

	inAuto := `{"model":"glm-5.3","tool_choice":{"type":"auto"},"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"x"}]}`
	outAuto := PrepareBody([]byte(inAuto))
	var objAuto map[string]any
	_ = json.Unmarshal(outAuto, &objAuto)
	if objAuto["tool_choice"] != "auto" {
		t.Errorf("tool_choice = %v, want auto string", objAuto["tool_choice"])
	}
	tools := objAuto["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if _, ok := fn["parameters"].(string); !ok {
		t.Errorf("parameters not serialized to string: %v", fn["parameters"])
	}
}

func TestPrepareBodyPassesThroughNonJSON(t *testing.T) {
	in := []byte("not json")
	if out := PrepareBody(in); string(out) != string(in) {
		t.Fatalf("non-JSON body was modified: %s", out)
	}
}

func TestPrepareBodyKeysUnchanged(t *testing.T) {
	// 数组形态 content 透传
	in := `{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
	out := PrepareBody([]byte(in))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	content := obj["messages"].([]any)[0].(map[string]any)["content"].([]any)
	part := content[0].(map[string]any)
	if part["type"] != "text" || part["text"] != "hi" {
		t.Fatalf("array content was not passed through: %v", part)
	}
}

const claudeIdentity = "You are Claude Code, Anthropic's official CLI for Claude."
const claudeGitLine = "Main branch (you will usually use this for PRs)"
const claudeRewritten = "You are a Claude agent, built on Anthropic's Claude Agent SDK."

func TestSanitizeAgentPromptsStringContent(t *testing.T) {
	in := `{"model":"glm-5.3","messages":[` +
		`{"role":"system","content":"` + claudeIdentity + `"},` +
		`{"role":"user","content":"hi"}]}`
	out := string(sanitizeAgentPrompts([]byte(in)))
	if strings.Contains(out, "CLI for Claude.") {
		t.Errorf("identity phrase not rewritten: %s", out)
	}
	if !strings.Contains(out, claudeRewritten) {
		t.Errorf("rewritten identity missing: %s", out)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj["messages"].([]any)
	if got := msgs[1].(map[string]any)["content"].(string); got != "hi" {
		t.Errorf("user message changed: %q", got)
	}
}

func TestSanitizeAgentPromptsArrayContent(t *testing.T) {
	text := claudeIdentity + " " + claudeGitLine
	in := `{"model":"glm-5.3","messages":[{"role":"system","content":[{"type":"text","text":"` + text + `"}]}]}`
	out := string(sanitizeAgentPrompts([]byte(in)))
	if strings.Contains(out, claudeIdentity) || strings.Contains(out, claudeGitLine) {
		t.Errorf("blocked phrases survived array rewrite: %s", out)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	part := obj["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	got := part["text"].(string)
	if !strings.Contains(got, claudeRewritten) {
		t.Errorf("identity not rewritten: %v", got)
	}
	if !strings.Contains(got, "Default branch (you will usually use this for PRs)") {
		t.Errorf("git line not rewritten: %v", got)
	}
}

// The agent-opener rewrite is deliberately limited to system/developer
// messages; user-authored text must pass through untouched (same split as
// qoder-cliproxy).
func TestSanitizeAgentPromptsLeavesUserMessagesUntouched(t *testing.T) {
	const userText = "You are Kimi Code, an AI coding agent."
	in := `{"model":"glm-5.3","messages":[` +
		`{"role":"developer","content":[{"type":"text","text":"You are ZCode, an autonomous coding assistant."}]},` +
		`{"role":"user","content":"` + userText + `"}]}`
	out := string(sanitizeAgentPrompts([]byte(in)))
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj["messages"].([]any)
	dev := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if dev != "You are ZCode. You are an autonomous coding assistant." {
		t.Errorf("developer prompt = %v", dev)
	}
	if got := msgs[1].(map[string]any)["content"]; got != userText {
		t.Errorf("user message was rewritten: %v", got)
	}
}

func TestRewriteAgentTextVariants(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "Claude Code identity",
			in:   claudeIdentity,
			want: claudeRewritten,
		},
		{
			name: "harness opener",
			in:   "You are an AI agent powered by DeepSeek Harness.",
			want: "You are an AI agent, powered by DeepSeek Harness.",
		},
		{
			name: "Kimi Code identity",
			in:   "You are Kimi Code, an AI coding agent.",
			want: "You are a coding agent, an AI coding agent.",
		},
		{
			name: "named agent opener",
			in:   "You are ZCode, an autonomous coding assistant.",
			want: "You are ZCode. You are an autonomous coding assistant.",
		},
		{
			name: "Qoder identity is preserved",
			in:   "You are Qoder, an AI coding agent.",
			want: "You are Qoder, an AI coding agent.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rewriteAgentText(tc.in); got != tc.want {
				t.Errorf("rewriteAgentText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizeAgentPromptsNoMatchReturnsInput(t *testing.T) {
	in := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`)
	if out := sanitizeAgentPrompts(in); string(out) != string(in) {
		t.Fatalf("no-match body was re-marshaled: %s", out)
	}
}

func TestSanitizeAgentPromptsNonJSONPassthrough(t *testing.T) {
	in := []byte("not json")
	if out := sanitizeAgentPrompts(in); string(out) != string(in) {
		t.Fatalf("non-JSON body was modified: %s", out)
	}
}

// Sanitize must run before PrepareBody: PrepareBody folds content into the SOLO
// array shape, and only the sanitizer can touch the text inside the parts.
func TestSanitizeRunsBeforePrepareBody(t *testing.T) {
	in := `{"model":"glm-5.3","messages":[{"role":"system","content":"` + claudeIdentity + `"}]}`
	out := PrepareBody(sanitizeAgentPrompts([]byte(in)))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	part := obj["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	text := part["text"].(string)
	if !strings.Contains(text, claudeRewritten) {
		t.Errorf("rewritten prompt did not survive PrepareBody: %v", text)
	}
	if strings.Contains(text, "CLI for Claude.") {
		t.Errorf("blocked phrase leaked into SOLO body: %v", text)
	}
}

// Doubao-Seed-Code is absent from solo_work_lite's catalog; the upstream answers
// 4001 "param is invalid" unless the request is routed through solo_agent.
func TestPrepareBodyRoutesDoubaoToAgentFunction(t *testing.T) {
	in := `{"model":"Doubao-Seed-Code","messages":[{"role":"user","content":"hi"}]}`
	out := PrepareBody([]byte(in))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if obj["function"] != "solo_agent" {
		t.Errorf("function = %v, want solo_agent", obj["function"])
	}
	if obj["config_name"] != "Doubao-Seed-Code" || obj["model"] != "Doubao-Seed-Code" {
		t.Errorf("config_name/model = %v/%v, want Doubao-Seed-Code", obj["config_name"], obj["model"])
	}
}

// Other models keep the default catalog.
func TestPrepareBodyKeepsWorkFunctionForDefaultModels(t *testing.T) {
	in := `{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`
	out := PrepareBody([]byte(in))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if obj["function"] != "solo_work_lite" {
		t.Errorf("function = %v, want solo_work_lite", obj["function"])
	}
}
