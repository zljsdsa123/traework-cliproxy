package executor

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/hostrpc"
	"github.com/zljsdsa123/traework-cliproxy/internal/quota"
	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

func executorRequest(model string, payload []byte, streamID string) []byte {
	sa := &trae.StoredAuth{
		Auth: trae.StoredTokens{
			AccessToken:  "tok-123",
			RefreshToken: "ref-123",
			ExpiresAt:    4_100_000_000,
			Domain:       "trae.cn",
			ApiHost:      "https://api.trae.com.cn",
			MachineID:    "m1",
			DeviceID:     "d1",
		},
		Account: trae.StoredAccount{UID: "u1", EnterpriseID: "e1", Nickname: "tester"},
	}
	storage, _ := json.Marshal(sa)
	req := streamRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthID:       "traework-u1",
			AuthProvider: "traework",
			Model:        model,
			Payload:      payload,
			StorageJSON:  storage,
			Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
		},
		StreamID: streamID,
	}
	raw, _ := json.Marshal(req)
	return raw
}

func newSoloServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	oldHost := trae.AgentHost
	trae.AgentHost = srv.URL
	trae.SetChatClientForTest(srv.Client())
	stubCreditsProbe(t)
	t.Cleanup(func() {
		trae.AgentHost = oldHost
		trae.ResetChatClientForTest()
		srv.Close()
	})
	return srv
}

// stubCreditsProbe points the credits API at a local server reporting a funded
// account, so quota.Gate lets the request through and these tests exercise the
// chat path rather than the balance probe. Without it the probe would reach the
// real api.trae.cn.
func stubCreditsProbe(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_entitlement_pack_list":[
			{"entitlement_base_info":{"quota":{"credits_limit":1000}},"usage":{"credits_amount":19.3}}]}`))
	}))
	oldUg := trae.UgHost
	trae.UgHost = srv.URL
	t.Cleanup(func() {
		trae.UgHost = oldUg
		srv.Close()
		// The cache is process-wide and keyed by AuthID, which these tests share.
		quota.ResetForTest()
	})
}

var soloSSE = "" +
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

func sseHandler(stream string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(stream))
	}
}

func openAIPayload() []byte {
	return []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}],"stream":true}`)
}

func unwrapEnvelope(t *testing.T, raw []byte) *Envelope {
	t.Helper()
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("envelope parse: %v", err)
	}
	return &env
}

// Envelope 仅在测试内复刻 wire 结构，避免测试依赖内部字段。
type Envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *wire.EnvelopeError
}

func TestExecuteNonStreamAggregates(t *testing.T) {
	srv := newSoloServer(t, sseHandler(soloSSE))
	defer srv.Close()

	out, err := Execute(executorRequest("glm-5.3", openAIPayload(), ""))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	env := unwrapEnvelope(t, out)
	if !env.OK {
		t.Fatalf("envelope not ok: %s", out)
	}
	var resp pluginapi.ExecutorResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("response parse: %v", err)
	}
	var completion map[string]any
	if err := json.Unmarshal(resp.Payload, &completion); err != nil {
		t.Fatalf("completion parse: %v", err)
	}
	if completion["object"] != "chat.completion" {
		t.Errorf("object = %v", completion["object"])
	}
	if completion["model"] != "glm-5.3" {
		t.Errorf("model = %v, want glm-5.3", completion["model"])
	}
	msg := completion["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "hello" {
		t.Errorf("content = %v, want hello", msg["content"])
	}
	if msg["reasoning_content"] != "think" {
		t.Errorf("reasoning_content = %v", msg["reasoning_content"])
	}
}

func TestExecuteStreamSyncCollectsChunks(t *testing.T) {
	srv := newSoloServer(t, sseHandler(soloSSE))
	defer srv.Close()

	out, err := ExecuteStream(executorRequest("glm-5.3", openAIPayload(), ""))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	env := unwrapEnvelope(t, out)
	if !env.OK {
		t.Fatalf("envelope not ok: %s", out)
	}
	var resp streamResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("response parse: %v", err)
	}
	if resp.Headers.Get("Content-Type") != "text/event-stream" {
		t.Errorf("content-type = %q", resp.Headers.Get("Content-Type"))
	}
	if len(resp.Chunks) != 3 { // hel / lo(+reasoning) / finish
		t.Fatalf("chunks = %d, want 3", len(resp.Chunks))
	}
	var first map[string]any
	if err := json.Unmarshal(resp.Chunks[0].Payload, &first); err != nil {
		t.Fatalf("first chunk parse: %v", err)
	}
	delta := first["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if delta["content"] != "hel" {
		t.Errorf("first delta.content = %v, want hel", delta["content"])
	}
	var last map[string]any
	if err := json.Unmarshal(resp.Chunks[2].Payload, &last); err != nil {
		t.Fatalf("last chunk parse: %v", err)
	}
	choice := last["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "stop" {
		t.Errorf("finish_reason = %v, want stop", choice["finish_reason"])
	}
	if _, ok := last["usage"]; !ok {
		t.Error("usage missing on finish chunk")
	}
}

// hostRecorder 记录 executor 经 hostrpc 推给宿主的流事件。
type hostRecorder struct {
	mu       sync.Mutex
	emitted  []string
	closedCh chan struct{}
}

func newHostRecorder() *hostRecorder {
	return &hostRecorder{closedCh: make(chan struct{})}
}

func (r *hostRecorder) call(method string, request []byte) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch method {
	case pluginabi.MethodHostStreamEmit:
		var body struct {
			Payload []byte `json:"payload"`
		}
		_ = json.Unmarshal(request, &body)
		r.emitted = append(r.emitted, string(body.Payload))
	case pluginabi.MethodHostStreamClose:
		select {
		case <-r.closedCh:
		default:
			close(r.closedCh)
		}
	}
	return []byte("{}"), nil
}

func (r *hostRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.emitted))
	copy(out, r.emitted)
	return out
}

func TestExecuteStreamAsyncPumpEmitsToHost(t *testing.T) {
	srv := newSoloServer(t, sseHandler(soloSSE))
	defer srv.Close()

	rec := newHostRecorder()
	hostrpc.SetTransport(rec.call)

	out, err := ExecuteStream(executorRequest("glm-5.3", openAIPayload(), "stream-1"))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	env := unwrapEnvelope(t, out)
	if !env.OK {
		t.Fatalf("envelope not ok: %s", out)
	}
	// 流式 RPC 同步返回后 pump 在后台推送，等待 stream close。
	select {
	case <-rec.closedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("stream was never closed by pump")
	}
	emitted := rec.snapshot()
	if len(emitted) != 3 {
		t.Fatalf("emitted %d chunks, want 3: %v", len(emitted), emitted)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(emitted[0]), &first); err != nil {
		t.Fatalf("emit[0] parse: %v (%q)", err, emitted[0])
	}
	delta := first["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if !reflect.DeepEqual(delta["content"], "hel") {
		t.Errorf("delta.content = %v, want hel", delta["content"])
	}
}

func TestExecuteStreamHTTPErrors(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		retryable  bool
	}{
		{name: "401 session dead", status: 401, body: "login required", wantStatus: 401},
		{name: "429 rate limit", status: 429, body: "too many", wantStatus: 429},
		{name: "500 server error", status: 500, body: "boom", wantStatus: 500, retryable: true},
		{name: "503 upstream down", status: 503, body: "down", wantStatus: 503, retryable: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newSoloServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			defer srv.Close()
			_, err := ExecuteStream(executorRequest("glm-5.3", openAIPayload(), ""))
			if err == nil {
				t.Fatal("expected error")
			}
			var ue *wire.UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %v, want *wire.UpstreamError", err)
			}
			if ue.Status != tc.wantStatus {
				t.Errorf("status = %d, want %d", ue.Status, tc.wantStatus)
			}
			if ue.Retryable != tc.retryable {
				t.Errorf("retryable = %v, want %v", ue.Retryable, tc.retryable)
			}
		})
	}
}

func TestExecuteStreamCarriesAuthHeaders(t *testing.T) {
	var gotAuthz string
	srv := newSoloServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuthz = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(soloSSE))
	})
	defer srv.Close()
	_, err := ExecuteStream(executorRequest("glm-5.3", openAIPayload(), ""))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	if gotAuthz != "Cloud-IDE-JWT tok-123" {
		t.Errorf("Authorization = %q, want Cloud-IDE-JWT tok-123", gotAuthz)
	}
}

func TestExecutePlanLimitMapsTo429(t *testing.T) {
	stream := "event:error\n" +
		"data:{\"code\":1005,\"message\":\"plan exhausted\"}\n\n"
	srv := newSoloServer(t, sseHandler(stream))
	defer srv.Close()

	_, err := Execute(executorRequest("glm-5.3", openAIPayload(), ""))
	if err == nil {
		t.Fatal("expected error")
	}
	var ue *wire.UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v, want *wire.UpstreamError", err)
	}
	if ue.Status != http.StatusTooManyRequests || ue.Code != "credits_exhausted" {
		t.Errorf("ue = %+v, want 429/credits_exhausted", ue)
	}
}

func TestClientNeedsSSEFrame(t *testing.T) {
	if clientNeedsSSEFrame(map[string]any{"request_path": "/v1/chat/completions"}) {
		t.Error("chat/completions should not need framing")
	}
	if !clientNeedsSSEFrame(map[string]any{"request_path": "/v1/messages"}) {
		t.Error("cross-format path should need framing")
	}
	// 无 metadata 时按保守处理：跨格式亦逐帧。
	if !clientNeedsSSEFrame(nil) {
		t.Error("no metadata should assume framing needed")
	}
}

// 保证测试包编译时 pluginapi 的 ExecutorRequest 序列化字段名与宿主一致。
func TestExecutorRequestFieldNames(t *testing.T) {
	raw := executorRequest("glm-5.3", openAIPayload(), "")
	if !strings.Contains(string(raw), `"AuthID"`) || !strings.Contains(string(raw), `"StorageJSON"`) {
		t.Fatalf("unexpected request JSON: %s", raw)
	}
}

// withRequestPath re-marshals an executorRequest raw with a different entry path,
// so tests can exercise the cross-format (Anthropic message) framing path.
func withRequestPath(raw []byte, path string) []byte {
	var req streamRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		panic(err)
	}
	req.Metadata = map[string]any{"request_path": path}
	out, _ := json.Marshal(req)
	return out
}

func TestExecuteStreamMessageProtocolFramesChunks(t *testing.T) {
	srv := newSoloServer(t, sseHandler(soloSSE))
	defer srv.Close()

	// Claude Code 走 Anthropic message 协议：request_path=/v1/messages，逐 chunk
	// 必须自带 data: 前缀（chat-completions 直通才会由宿主补前缀）。
	out, err := ExecuteStream(withRequestPath(executorRequest("glm-5.3", openAIPayload(), ""), "/v1/messages"))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	env := unwrapEnvelope(t, out)
	if !env.OK {
		t.Fatalf("envelope not ok: %s", out)
	}
	var resp streamResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("response parse: %v", err)
	}
	if len(resp.Chunks) != 3 {
		t.Fatalf("chunks = %d, want 3", len(resp.Chunks))
	}
	for i, c := range resp.Chunks {
		if !strings.HasPrefix(string(c.Payload), "data: ") {
			t.Errorf("chunk[%d] not SSE framed: %q", i, c.Payload)
		}
		var first map[string]any
		trimmed := strings.TrimPrefix(string(c.Payload), "data: ")
		if err := json.Unmarshal([]byte(trimmed), &first); err != nil {
			t.Fatalf("framed chunk[%d] is not valid JSON: %v", i, err)
		}
	}
}

func TestExecuteStreamAsyncMessageProtocolEmitsFramed(t *testing.T) {
	srv := newSoloServer(t, sseHandler(soloSSE))
	defer srv.Close()

	rec := newHostRecorder()
	hostrpc.SetTransport(rec.call)

	out, err := ExecuteStream(withRequestPath(executorRequest("glm-5.3", openAIPayload(), "stream-msg"), "/v1/messages"))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	env := unwrapEnvelope(t, out)
	if !env.OK {
		t.Fatalf("envelope not ok: %s", out)
	}
	select {
	case <-rec.closedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("stream was never closed by pump")
	}
	for i, p := range rec.snapshot() {
		if !strings.HasPrefix(p, "data: ") {
			t.Errorf("emit[%d] not SSE framed: %q", i, p)
		}
	}
}

func TestExecuteStreamCleansEmptyToolCallsChunk(t *testing.T) {
	stream := "event:output\n" +
		"data:{\"response\":\"hi\",\"tool_calls\":[]}\n\n" +
		"event:done\n" +
		"data:{\"finish_reason\":\"stop\"}\n\n"
	srv := newSoloServer(t, sseHandler(stream))
	defer srv.Close()

	out, err := ExecuteStream(executorRequest("glm-5.3", openAIPayload(), ""))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	env := unwrapEnvelope(t, out)
	if !env.OK {
		t.Fatalf("envelope not ok: %s", out)
	}
	var resp streamResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("response parse: %v", err)
	}
	if len(resp.Chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(resp.Chunks))
	}
	var first map[string]any
	if err := json.Unmarshal(resp.Chunks[0].Payload, &first); err != nil {
		t.Fatalf("chunk[0] parse: %v", err)
	}
	delta := first["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if delta["content"] != "hi" {
		t.Errorf("delta.content = %v, want hi", delta["content"])
	}
	if _, has := delta["tool_calls"]; has {
		t.Errorf("empty tool_calls[] not cleaned before emit: %v", delta)
	}
}

func TestExecuteStreamSanitizesClaudeTemplatesUpstream(t *testing.T) {
	var gotUpstream string
	srv := newSoloServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotUpstream = string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(soloSSE))
	})
	defer srv.Close()

	payload := []byte(`{"model":"glm-5.3","messages":[{"role":"system","content":"` + claudeIdentity + `"}],"stream":true}`)
	if _, err := ExecuteStream(executorRequest("glm-5.3", payload, "")); err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	if !strings.Contains(gotUpstream, "CLI tool for Claude.") {
		t.Errorf("rewritten identity not sent upstream: %s", gotUpstream)
	}
	if strings.Contains(gotUpstream, "CLI for Claude.") {
		t.Errorf("blocked identity leaked upstream: %s", gotUpstream)
	}
}
