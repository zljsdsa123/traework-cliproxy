package executor

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/hostrpc"
	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

const agentV3SSE = "" +
	"event: task_created\ndata: {\"task_id\":\"t1\"}\n\n" +
	"event: thought\ndata: {\"thought\":\"\",\"reasoning_content\":\"think\"}\n\n" +
	"event: output\ndata: {\"response\":\"hel\"}\n\n" +
	"event: output\ndata: {\"response\":\"lo\"}\n\n" +
	"event: token_usage\ndata: {\"prompt_tokens\":5,\"completion_tokens\":7,\"total_tokens\":12}\n\n" +
	"event: turn_completion\ndata: {\"task_completion\":true}\n\n"

func newAgentV3Server(t *testing.T, handler http.HandlerFunc) *httpAlways {
	t.Helper()
	a := &httpAlways{}
	srv := newSoloServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == trae.EpCreateAgentTask {
			handler(w, r)
			return
		}
		t.Errorf("unexpected upstream path %s", r.URL.Path)
	})
	a.srv = srv
	old := trae.AgentV3Origin
	trae.AgentV3Origin = srv.URL
	t.Cleanup(func() { trae.AgentV3Origin = old })
	return a
}

type httpAlways struct{ srv interface{ Close() } }

func agentV3Payload() []byte {
	return []byte(`{"model":"deepseek-v4.1-flash-1214","messages":[{"role":"user","content":"hi"}],"stream":true}`)
}

func TestExecuteAgentV3NonStream(t *testing.T) {
	var gotBody map[string]any
	var gotHeaders http.Header
	newAgentV3Server(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		var enc struct{ Body, Pin, At string }
		enc.Body = string(raw)
		enc.Pin = r.Header.Get("X-Request-Pin")
		enc.At = r.Header.Get("X-Requested-At")
		plain, err := trae.DecryptAgentV3Payload(enc.Body, enc.Pin, enc.At)
		if err != nil {
			t.Errorf("decrypt upstream body: %v", err)
		}
		_ = json.Unmarshal(plain, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(agentV3SSE))
	})

	out, err := Execute(executorRequest("deepseek-v4.1-flash-1214", agentV3Payload(), ""))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	env := unwrapEnvelope(t, out)
	if !env.OK {
		t.Fatalf("not ok: %s", out)
	}
	if gotHeaders.Get("X-Request-Pin") == "" || gotHeaders.Get("X-Requested-At") == "" {
		t.Error("encryption headers missing")
	}
	if gotHeaders.Get("X-Ide-Version") != trae.AgentV3ClientVersion {
		t.Errorf("X-Ide-Version = %q", gotHeaders.Get("X-Ide-Version"))
	}
	if gotBody["config_name"] != "deepseek-v4.1-flash-1214" || gotBody["conversation_id"] == "" {
		t.Errorf("body = %v / %v", gotBody["config_name"], gotBody["conversation_id"])
	}
	if gotBody["reasoning_effort_level"] != "high" {
		t.Errorf("effort = %v", gotBody["reasoning_effort_level"])
	}

	var resp pluginapi.ExecutorResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("executor response: %v", err)
	}
	var completion map[string]any
	_ = json.Unmarshal(resp.Payload, &completion)
	if completion["model"] != "deepseek-v4.1-flash-1214" {
		t.Errorf("model = %v", completion["model"])
	}
	msg := completion["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "hello" || msg["reasoning_content"] != "think" {
		t.Errorf("message = %v", msg)
	}
}

func TestExecuteStreamAgentV3Sync(t *testing.T) {
	newAgentV3Server(t, sseHandler(agentV3SSE))
	out, err := ExecuteStream(executorRequest("deepseek-v4.1-flash-1214", agentV3Payload(), ""))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	env := unwrapEnvelope(t, out)
	if !env.OK {
		t.Fatalf("not ok: %s", out)
	}
	var resp streamResponse
	_ = json.Unmarshal(env.Result, &resp)
	// think / hel / lo / finish
	if len(resp.Chunks) != 4 {
		t.Fatalf("chunks = %d, want 4", len(resp.Chunks))
	}
	var first map[string]any
	_ = json.Unmarshal(resp.Chunks[0].Payload, &first)
	if first["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["reasoning_content"] != "think" {
		t.Errorf("first chunk = %s", resp.Chunks[0].Payload)
	}
	var last map[string]any
	_ = json.Unmarshal(resp.Chunks[3].Payload, &last)
	if last["choices"].([]any)[0].(map[string]any)["finish_reason"] != "stop" {
		t.Errorf("last chunk = %s", resp.Chunks[3].Payload)
	}
	if _, ok := last["usage"]; !ok {
		t.Error("usage missing on finish chunk")
	}
}

func TestExecuteStreamAgentV3Async(t *testing.T) {
	newAgentV3Server(t, sseHandler(agentV3SSE))
	rec := newHostRecorder()
	hostrpc.SetTransport(rec.call)
	out, err := ExecuteStream(executorRequest("deepseek-v4.1-flash-1214", agentV3Payload(), "av3-1"))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	if env := unwrapEnvelope(t, out); !env.OK {
		t.Fatalf("not ok: %s", out)
	}
	<-rec.closedCh
	emitted := rec.snapshot()
	if len(emitted) != 4 {
		t.Fatalf("emitted = %d, want 4", len(emitted))
	}
	if !strings.Contains(emitted[3], `"finish_reason":"stop"`) {
		t.Errorf("last chunk = %s", emitted[3])
	}
}

func TestExecuteAgentV3StreamError(t *testing.T) {
	newAgentV3Server(t, sseHandler("event: error\ndata: {\"code\":1005,\"message\":\"plan exhausted\"}\n\n"))
	_, err := Execute(executorRequest("deepseek-v4.1-flash-1214", agentV3Payload(), ""))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "credits") {
		t.Errorf("err = %v, want credits exhaustion", err)
	}
}
