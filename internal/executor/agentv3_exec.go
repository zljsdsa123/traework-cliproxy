// agentv3_exec.go routes agent-v3 models (deepseek-v4.1-flash-1214) through
// POST /api/agent/v3/create_agent_task instead of llm_utils_chat. The body is
// built from the ORIGINAL OpenAI payload (not the SOLO PrepareBody rewrite),
// AES-256-GCM encrypted, and the agent-v3 SSE stream is folded into OpenAI
// chunks / a chat.completion exactly like the SOLO path.
package executor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/hostrpc"
	"github.com/zljsdsa123/traework-cliproxy/internal/quota"
	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

// agentV3ErrorClassify maps an agent-v3 business error code onto a
// status-carrying upstream error. 1005 (plan 权益不足) / 4008 → quota
// exhaustion (credential cooldown); others → 400 stream error.
func agentV3ErrorClassify(code int64, msg string, sa *trae.StoredAuth, authID string) *wire.UpstreamError {
	if code == 1005 || code == 4008 {
		return quota.ClassifyStream(1005, msg, sa, authID)
	}
	return quota.ClassifyStream(code, msg, sa, authID)
}

// openAgentV3 builds, encrypts and sends the create_agent_task request.
// Returns the response with a 2xx status; non-2xx are classified here.
func openAgentV3(src []byte, sa *trae.StoredAuth, proxy, model, authID string) (*http.Response, error) {
	var payload map[string]any
	if err := json.Unmarshal(src, &payload); err != nil {
		return nil, fmt.Errorf("invalid request payload: %w", err)
	}
	if payload == nil {
		return nil, fmt.Errorf("invalid request payload: empty")
	}
	effort := trae.AgentV3Effort(payload)
	scope := sessionScope(sa, src)
	body, err := trae.BuildAgentV3TaskBody(sa, payload, model, effort, scope, "", "", nil)
	if err != nil {
		return nil, fmt.Errorf("agent-v3 request: %w", err)
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp, err := trae.OpenAgentV3Task(trae.ChatClient(proxy), sa, bodyBytes)
	if err != nil {
		return nil, fmt.Errorf("http_error: %w", err)
	}
	if resp.StatusCode >= 400 {
		errPayload, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, quota.Classify(resp.StatusCode, errPayload, sa, authID)
	}
	return resp, nil
}

// sessionScope keeps each credential's conversation ids apart (mirrors
// trae2api-hub session_scope = API key / account).
func sessionScope(sa *trae.StoredAuth, _ []byte) string {
	if sa == nil {
		return ""
	}
	return trae.ProviderName + ":" + sa.Account.UID
}

func executeAgentV3(src []byte, sa *trae.StoredAuth, proxy, model, authID string) ([]byte, error) {
	resp, err := openAgentV3(src, sa, proxy, model, authID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	result, errAgg := trae.CollectAgentV3(resp.Body, nil)
	if errAgg != nil {
		var se *trae.AgentV3StreamError
		if errors.As(errAgg, &se) {
			return nil, agentV3ErrorClassify(se.Code, se.Msg, sa, authID)
		}
		return nil, &wire.UpstreamError{Status: http.StatusBadGateway, Code: "upstream_error", Message: errAgg.Error(), Retryable: true}
	}
	message := map[string]any{"role": "assistant", "content": result.Content}
	if result.Reasoning != "" {
		message["reasoning_content"] = result.Reasoning
	}
	if len(result.ToolCalls) > 0 {
		message["tool_calls"] = result.ToolCalls
	}
	completion := map[string]any{
		"id":      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": result.FinishReason}},
	}
	if result.Usage != nil {
		completion["usage"] = result.Usage
	}
	out, err := json.Marshal(completion)
	if err != nil {
		return nil, err
	}
	return wire.OKEnvelope(pluginapi.ExecutorResponse{Payload: out})
}

func executeAgentV3Stream(src []byte, sa *trae.StoredAuth, proxy, model, authID, streamID string, sseFramed bool) ([]byte, error) {
	headers := streamHeaders()
	resp, err := openAgentV3(src, sa, proxy, model, authID)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())

	if streamID == "" {
		var chunks []pluginapi.ExecutorStreamChunk
		emit := func(delta map[string]any, finish string, usage map[string]any) {
			chunk := []byte(cleanChunkJSON(string(buildOpenAIChunk(id, time.Now().Unix(), model, delta, finish, usage))))
			if sseFramed {
				chunk = append([]byte("data: "), chunk...)
			}
			chunks = append(chunks, pluginapi.ExecutorStreamChunk{Payload: chunk})
		}
		emitRaw := func(raw []byte) {
			chunk := []byte(raw)
			if sseFramed {
				chunk = append([]byte("data: "), chunk...)
			}
			chunks = append(chunks, pluginapi.ExecutorStreamChunk{Payload: chunk})
		}
		result, errAgg := trae.CollectAgentV3(resp.Body, func(d trae.AgentV3Delta) error {
			delta := map[string]any{}
			if d.Content != "" {
				delta["content"] = d.Content
			}
			if d.Reasoning != "" {
				delta["reasoning_content"] = d.Reasoning
			}
			if len(delta) > 0 {
				emit(delta, "", nil)
			}
			return nil
		})
		_ = resp.Body.Close()
		if errAgg != nil {
			var se *trae.AgentV3StreamError
			if errors.As(errAgg, &se) {
				if se.Code == 1005 || se.Code == 4008 {
					return nil, agentV3ErrorClassify(se.Code, se.Msg, sa, authID)
				}
				errJSON, _ := json.Marshal(map[string]any{"error": map[string]any{"message": errAgg.Error()}})
				emitRaw(errJSON)
				return wire.OKEnvelope(streamResponse{Headers: headers, Chunks: chunks})
			}
			return nil, &wire.UpstreamError{Status: http.StatusBadGateway, Code: "upstream_error", Message: errAgg.Error(), Retryable: true}
		}
		if len(result.ToolCalls) > 0 {
			emit(map[string]any{"tool_calls": result.ToolCalls}, "", nil)
		}
		emit(map[string]any{}, result.FinishReason, result.Usage)
		return wire.OKEnvelope(streamResponse{Headers: headers, Chunks: chunks})
	}

	go pumpAgentV3Stream(resp, streamID, sseFramed, model, sa, authID, id)
	return wire.OKEnvelope(streamResponse{Headers: headers})
}

func pumpAgentV3Stream(resp *http.Response, streamID string, sseFramed bool, model string, sa *trae.StoredAuth, authID, id string) {
	defer func() { _ = resp.Body.Close() }()
	emit := func(delta map[string]any, finish string, usage map[string]any) error {
		return emitChunk(streamID, buildOpenAIChunk(id, time.Now().Unix(), model, delta, finish, usage), sseFramed)
	}
	result, errAgg := trae.CollectAgentV3(resp.Body, func(d trae.AgentV3Delta) error {
		delta := map[string]any{}
		if d.Content != "" {
			delta["content"] = d.Content
		}
		if d.Reasoning != "" {
			delta["reasoning_content"] = d.Reasoning
		}
		if len(delta) == 0 {
			return nil
		}
		return emit(delta, "", nil)
	})
	if errAgg != nil {
		var se *trae.AgentV3StreamError
		if errors.As(errAgg, &se) && se.Code == 1005 {
			quota.NoteExhausted(sa, authID)
		}
		hostrpc.StreamEmitError(streamID, "agent-v3: "+errAgg.Error())
		hostrpc.StreamClose(streamID)
		return
	}
	if len(result.ToolCalls) > 0 {
		if err := emit(map[string]any{"tool_calls": result.ToolCalls}, "", nil); err != nil {
			hostrpc.StreamEmitError(streamID, err.Error())
			hostrpc.StreamClose(streamID)
			return
		}
	}
	if err := emit(map[string]any{}, result.FinishReason, result.Usage); err != nil {
		hostrpc.StreamEmitError(streamID, err.Error())
	}
	hostrpc.StreamClose(streamID)
}
