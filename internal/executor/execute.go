// execute.go executor 的 HTTP 层：把宿主下发的 OpenAI chat-completions 请求
// 改写后转发到 TRAE SOLO llm_utils_chat，并把 SOLO 自定义 SSE 转回 OpenAI
// 事件流。结构照 workbuddy-cliproxy internal/executor/execute.go；上游协议取
// traework2api internal/upstream（ChatHeaders / PrepareBody / solosse）。
//
// 与 SOLO 的约定（traework2api SPEC §4.6）：上游只接受 stream:true，所以无
// 论宿主是否流式，本包一律流式打上游；非流式路径把 SSE 折叠回单个聊天对象。
package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/hostrpc"
	"github.com/zljsdsa123/traework-cliproxy/internal/quota"
	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

type streamResponse struct {
	Headers http.Header                     `json:"headers,omitempty"`
	Chunks  []pluginapi.ExecutorStreamChunk `json:"chunks,omitempty"`
}

// Execute is the non-streaming entry: it always streams upstream and folds the
// SOLO SSE stream back into a single chat.completion object.
func Execute(raw []byte) ([]byte, error) {
	var req pluginapi.ExecutorRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	sa, err := trae.ParseStored(req.StorageJSON)
	if err != nil {
		return nil, err
	}
	if errQuota := quota.Gate(sa, req.AuthID); errQuota != nil {
		return nil, errQuota
	}
	proxy := trae.EffectiveProxy(req.AuthMetadata, sa)
	if trae.IsAgentV3Model(req.Model) {
		return executeAgentV3(requestBody(req), sa, proxy, req.Model, req.AuthID)
	}
	// sanitizeAgentPrompts 在 PrepareBody 之前跑（后者把 content 折叠成数组）。
	body := PrepareBody(sanitizeAgentPrompts(requestBody(req)))

	httpReq, err := http.NewRequest(http.MethodPost, trae.AgentHost+trae.EpChat, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	trae.ChatHeaders(httpReq, sa, true)
	resp, err := trae.ChatClient(proxy).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http_error: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		payload, _ := io.ReadAll(resp.Body)
		return nil, quota.Classify(resp.StatusCode, payload, sa, req.AuthID)
	}
	completion, errAgg := aggregateSOLO(resp.Body, req.Model)
	if errAgg != nil {
		var se *soloStreamError
		if errors.As(errAgg, &se) {
			return nil, quota.ClassifyStream(se.Code, se.Msg, sa, req.AuthID)
		}
		return nil, errAgg
	}
	return wire.OKEnvelope(pluginapi.ExecutorResponse{Payload: completion})
}

// streamRequest wraps the host's executor.execute_stream RPC: the
// ExecutorRequest plus the async stream id the host uses to receive chunks.
type streamRequest struct {
	pluginapi.ExecutorRequest
	StreamID string `json:"stream_id,omitempty"`
}

func ExecuteStream(raw []byte) ([]byte, error) {
	var req streamRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	sa, err := trae.ParseStored(req.StorageJSON)
	if err != nil {
		return nil, err
	}
	if errQuota := quota.Gate(sa, req.AuthID); errQuota != nil {
		return nil, errQuota
	}
	proxy := trae.EffectiveProxy(req.AuthMetadata, sa)
	headers := streamHeaders()
	sseFramed := clientNeedsSSEFrame(req.Metadata)
	if trae.IsAgentV3Model(req.Model) {
		return executeAgentV3Stream(requestBody(req.ExecutorRequest), sa, proxy, req.Model, req.AuthID, req.StreamID, sseFramed)
	}
	body := PrepareBody(sanitizeAgentPrompts(requestBody(req.ExecutorRequest)))

	// No async stream id → fall back to synchronous chunk collection.
	if req.StreamID == "" {
		chunks, errCollect := collectSOLOStream(body, sa, proxy, sseFramed, req.Model, req.AuthID)
		if errCollect != nil {
			return nil, errCollect
		}
		return wire.OKEnvelope(streamResponse{Headers: headers, Chunks: chunks})
	}

	// Async streaming still opens the upstream connection synchronously so an
	// error status can be returned through the RPC envelope; emitting it as a
	// chunk instead would hide the failure from the host (it would have already
	// returned OK and never cooled the credential down).
	httpReq, err := http.NewRequest(http.MethodPost, trae.AgentHost+trae.EpChat, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	trae.ChatHeaders(httpReq, sa, true)
	resp, errDo := trae.ChatClient(proxy).Do(httpReq)
	if errDo != nil {
		return nil, fmt.Errorf("http_error: %w", errDo)
	}
	if resp.StatusCode >= 400 {
		errPayload, _ := io.ReadAll(resp.Body)
		if errClose := resp.Body.Close(); errClose != nil {
			return nil, fmt.Errorf("traework: close upstream error body: %w", errClose)
		}
		return nil, quota.Classify(resp.StatusCode, errPayload, sa, req.AuthID)
	}

	// Status is good: hand the open body to the pump, which emits each chunk via
	// host.stream.emit so the client sees true streaming.
	go pumpSOLOStream(resp, req.StreamID, sseFramed, req.Model, sa, req.AuthID)
	return wire.OKEnvelope(streamResponse{Headers: headers})
}

func streamHeaders() http.Header {
	h := http.Header{}
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	return h
}

// requestBody prefers the translated provider payload, falling back to the raw
// client request (mirrors workbuddy).
func requestBody(req pluginapi.ExecutorRequest) []byte {
	if len(req.Payload) > 0 {
		return req.Payload
	}
	return req.OriginalRequest
}

// clientNeedsSSEFrame reports whether chunk payloads must carry their own
// "data: " SSE framing. CPA's chat-completions passthrough adds the prefix
// itself, but cross-format response translators (claude/gemini/codex/...) only
// consume payloads already framed as "data: " lines.
func clientNeedsSSEFrame(metadata map[string]any) bool {
	path, _ := metadata["request_path"].(string)
	switch strings.ToLower(strings.TrimSpace(path)) {
	case "/v1/chat/completions", "/v1/completions":
		return false
	default:
		return true
	}
}

// pumpSOLOStream reads an already-open SOLO SSE response in the background and
// emits OpenAI chunks to the host stream, closing it when done. The caller has
// already validated the status, so any failure here is mid-stream and can only
// be surfaced as a stream error.
func pumpSOLOStream(resp *http.Response, streamID string, sseFramed bool, model string, sa *trae.StoredAuth, authID string) {
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			hostrpc.StreamEmitError(streamID, fmt.Sprintf("close upstream body: %v", errClose))
		}
	}()
	id := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	var pendingUsage map[string]any

	err := scanSOLO(resp.Body, func(ev *soloEvent) error {
		switch ev.Event {
		case "output":
			delta, ok := soloToOpenAIDelta(ev)
			if !ok {
				return nil
			}
			return emitChunk(streamID, buildOpenAIChunk(id, time.Now().Unix(), model, delta, "", nil), sseFramed)
		case "token_usage":
			pendingUsage = ev.Usage
			return nil
		case "done":
			if err := emitChunk(streamID, buildOpenAIChunk(id, time.Now().Unix(), model, map[string]any{}, ev.FinishReason, pendingUsage), sseFramed); err != nil {
				return err
			}
			return io.EOF // 到达终态，停止扫描
		case "error":
			// The status was already returned OK, so this can only reach the
			// client as a stream error — but the credential state is still worth
			// updating so the next request is gated instead of burning another
			// round trip.
			se := &soloStreamError{Code: ev.ErrorCode, Msg: ev.ErrorMessage}
			if se.planExhausted() {
				quota.NoteExhausted(sa, authID)
			}
			hostrpc.StreamEmitError(streamID, fmt.Sprintf("solo error code=%d msg=%s", ev.ErrorCode, ev.ErrorMessage))
			return io.EOF
		}
		return nil
	})
	if err != nil && !errors.Is(err, io.EOF) {
		// 没有 done/error 就 EOF：上游中断，向客户端报告。
		hostrpc.StreamEmitError(streamID, fmt.Sprintf("read upstream stream: %v", err))
	}
	hostrpc.StreamClose(streamID)
}

// collectSOLOStream is the synchronous fallback (no async stream id): drain the
// upstream, convert each SOLO event to an OpenAI chunk, return them as a slice.
func collectSOLOStream(body []byte, sa *trae.StoredAuth, proxy string, sseFramed bool, model, authID string) ([]pluginapi.ExecutorStreamChunk, error) {
	httpReq, err := http.NewRequest(http.MethodPost, trae.AgentHost+trae.EpChat, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	trae.ChatHeaders(httpReq, sa, true)
	resp, err := trae.ChatClient(proxy).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http_error: %w", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			hostrpc.Log("warn", "traework: close upstream body failed", map[string]any{"error": errClose.Error()})
		}
	}()
	if resp.StatusCode >= 400 {
		errPayload, _ := io.ReadAll(resp.Body)
		return nil, quota.Classify(resp.StatusCode, errPayload, sa, authID)
	}

	id := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	var chunks []pluginapi.ExecutorStreamChunk
	var pendingUsage map[string]any
	emit := func(chunk []byte) error {
		chunk = []byte(cleanChunkJSON(string(chunk)))
		if sseFramed {
			chunk = append([]byte("data: "), chunk...)
		}
		chunks = append(chunks, pluginapi.ExecutorStreamChunk{Payload: chunk})
		return nil
	}

	errScan := scanSOLO(resp.Body, func(ev *soloEvent) error {
		switch ev.Event {
		case "output":
			delta, ok := soloToOpenAIDelta(ev)
			if !ok {
				return nil
			}
			return emit(buildOpenAIChunk(id, time.Now().Unix(), model, delta, "", nil))
		case "token_usage":
			pendingUsage = ev.Usage
			return nil
		case "done":
			if err := emit(buildOpenAIChunk(id, time.Now().Unix(), model, map[string]any{}, ev.FinishReason, pendingUsage)); err != nil {
				return err
			}
			return io.EOF
		case "error":
			// 1005 (plan 权益不足) must fail the RPC rather than be emitted as a
			// chunk: only a returned error carries a status the host can act on,
			// and without it the exhausted credential is never cooled down.
			se := &soloStreamError{Code: ev.ErrorCode, Msg: ev.ErrorMessage}
			if se.planExhausted() {
				return quota.ClassifyStream(se.Code, se.Msg, sa, authID)
			}
			errJSON, _ := json.Marshal(map[string]any{"error": map[string]any{"message": fmt.Sprintf("solo error code=%d msg=%s", ev.ErrorCode, ev.ErrorMessage)}})
			return emit(errJSON)
		}
		return nil
	})
	if errScan != nil && !errors.Is(errScan, io.EOF) {
		return nil, errScan
	}
	return chunks, nil
}

func emitChunk(streamID string, chunk []byte, sseFramed bool) error {
	chunk = []byte(cleanChunkJSON(string(chunk)))
	if sseFramed {
		chunk = append([]byte("data: "), chunk...)
	}
	return hostrpc.StreamEmit(streamID, chunk)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
