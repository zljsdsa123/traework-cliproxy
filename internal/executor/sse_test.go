package executor

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// soloStream 组装一条完整的 SOLO SSE：两个 output + token_usage + done。
func soloStream(body ...string) string {
	return "" +
		"event:metadata\n" +
		"data:{\"model\":\"\",\"session_id\":\"s1\"}\n\n" +
		"event:output\n" +
		"data:{\"response\":\"hel\"}\n\n" +
		"event:output\n" +
		"data:{\"response\":\"lo\",\"reasoning_content\":\"think\"}\n\n" +
		"event:token_usage\n" +
		"data:{\"prompt_tokens\":5,\"completion_tokens\":7,\"total_tokens\":12}\n\n" +
		"event:done\n" +
		"data:{\"finish_reason\":\"stop\"}\n\n"
}

func TestParseSOLOLine(t *testing.T) {
	ev, err := parseSOLOLine("output", `{"response":"hello","reasoning_content":"r","tool_calls":null}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ev.Response != "hello" || ev.Reasoning != "r" || string(ev.ToolCalls) != "null" {
		t.Fatalf("ev = %+v", ev)
	}
	evErr, err := parseSOLOLine("error", `{"code":1005,"message":"plan exhausted"}`)
	if err != nil {
		t.Fatalf("parse error event: %v", err)
	}
	if evErr.ErrorCode != 1005 || evErr.ErrorMessage != "plan exhausted" {
		t.Fatalf("evErr = %+v", evErr)
	}
}

func TestScanLineBuildsEventAcrossLines(t *testing.T) {
	st := &sseState{}
	lines := []string{
		"event: output",
		`data:{"response":"hi"}`,
		"",
	}
	var got *soloEvent
	for _, l := range lines {
		if ev := scanLine(st, l); ev != nil {
			got = ev
		}
	}
	if got == nil || got.Event != "output" || got.Response != "hi" {
		t.Fatalf("got = %+v", got)
	}
}

func TestSoloToOpenAIDeltaConvertsFunctionCall(t *testing.T) {
	ev, err := parseSOLOLine("output", `{"response":"","tool_calls":[{"id":"c1","type":"function","function_call":{"name":"f","arguments":"{\"a\":1}"},"namespace":"n","partial_arguments":"x"}]}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	delta, ok := soloToOpenAIDelta(ev)
	if !ok {
		t.Fatal("expected a delta")
	}
	tcs := delta["tool_calls"].([]map[string]any)
	tc := tcs[0]
	if _, has := tc["function_call"]; has {
		t.Error("upstream function_call not removed")
	}
	fn := tc["function"].(map[string]any)
	if fn["name"] != "f" {
		t.Errorf("function.name = %v", fn["name"])
	}
	if _, has := fn["namespace"]; has {
		t.Error("SOLO-only namespace field leaked through")
	}
	if _, has := fn["partial_arguments"]; has {
		t.Error("SOLO-only partial_arguments field leaked through")
	}
}

func TestAggregateSOLOFoldsStream(t *testing.T) {
	payload, err := aggregateSOLO(strings.NewReader(soloStream()), "glm-5.3")
	if err != nil {
		t.Fatalf("aggregateSOLO: %v", err)
	}
	var resp map[string]any
	if err := json.Unmarshal(payload, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp["model"] != "glm-5.3" {
		t.Errorf("model = %v, want glm-5.3", resp["model"])
	}
	if resp["object"] != "chat.completion" {
		t.Errorf("object = %v", resp["object"])
	}
	msg := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "hello" {
		t.Errorf("content = %v, want hello", msg["content"])
	}
	if msg["reasoning_content"] != "think" {
		t.Errorf("reasoning_content = %v, want think", msg["reasoning_content"])
	}
	finish := resp["choices"].([]any)[0].(map[string]any)["finish_reason"]
	if finish != "stop" {
		t.Errorf("finish_reason = %v, want stop", finish)
	}
	if _, ok := resp["usage"]; !ok {
		t.Error("usage missing")
	}
}

func TestAggregateSOLOReturnsStreamError(t *testing.T) {
	stream := "event:error\n" +
		"data:{\"code\":1005,\"message\":\"plan limit\"}\n\n"
	_, err := aggregateSOLO(strings.NewReader(stream), "glm-5.3")
	if err == nil {
		t.Fatal("expected stream error")
	}
	var se *soloStreamError
	if !errors.As(err, &se) || !se.planExhausted() {
		t.Fatalf("err = %v, want plan-exhausted soloStreamError", err)
	}
}

func TestBuildOpenAIChunkCarriesUsageOnFinish(t *testing.T) {
	chunk := buildOpenAIChunk("id", 1, "glm-5.3", map[string]any{"content": "hi"}, "stop", map[string]any{"total_tokens": 3})
	var obj map[string]any
	if err := json.Unmarshal(chunk, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if obj["id"] != "id" || obj["object"] != "chat.completion.chunk" {
		t.Errorf("id/object = %v/%v", obj["id"], obj["object"])
	}
	choice := obj["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "stop" {
		t.Errorf("finish_reason = %v", choice["finish_reason"])
	}
	if _, ok := obj["usage"]; !ok {
		t.Error("usage not attached to finish chunk")
	}
}

func TestCleanChunkJSONStripsEmptyDeltaFields(t *testing.T) {
	chunk := `{"id":"x","object":"chat.completion.chunk","created":1,"model":"glm-5.3",` +
		`"choices":[{"index":0,"delta":{"content":"","tool_calls":[],"function_call":null,"reasoning_content":"think"}}]}`
	out := cleanChunkJSON(chunk)
	if strings.Contains(out, "tool_calls") {
		t.Errorf("empty tool_calls[] not stripped: %s", out)
	}
	if strings.Contains(out, "function_call") {
		t.Errorf("null function_call not stripped: %s", out)
	}
	if strings.Contains(out, `"content":""`) {
		t.Errorf("empty content not stripped: %s", out)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	delta := obj["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if delta["reasoning_content"] != "think" {
		t.Errorf("real reasoning_content dropped: %v", delta)
	}
	if _, present := delta["content"]; present {
		t.Errorf("empty content left in delta: %v", delta)
	}
}

func TestCleanChunkJSONKeepsNonEmptyFields(t *testing.T) {
	chunk := `{"id":"x","choices":[{"index":0,"delta":{"content":"hi",` +
		`"tool_calls":[{"index":0,"function":{"name":"f","arguments":"{}"}}]}}]}`
	out := cleanChunkJSON(chunk)
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	delta := obj["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if delta["content"] != "hi" {
		t.Errorf("content = %v, want hi", delta["content"])
	}
	if _, ok := delta["tool_calls"]; !ok {
		t.Error("non-empty tool_calls was stripped")
	}
}

func TestCleanChunkJSONNonJSONPassthrough(t *testing.T) {
	if out := cleanChunkJSON("not json"); out != "not json" {
		t.Fatalf("non-JSON input modified: %s", out)
	}
}
