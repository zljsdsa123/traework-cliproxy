package executor

import (
	"encoding/json"
	"testing"
)

func TestPrepareBodySetsSOLOMapping(t *testing.T) {
	in := `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"stream":false,"tools":[]}`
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
	if obj["config_name"] != "glm-5.3-flash" || obj["model"] != "glm-5.3-flash" {
		t.Errorf("config_name/model = %v/%v, want glm-5.3-flash", obj["config_name"], obj["model"])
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
