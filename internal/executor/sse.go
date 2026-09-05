// sse.go SOLO 自定义 SSE 解析 → OpenAI 事件。移植自 traework2api
// internal/upstream/solosse.go，去掉了 HTTP 层（writeResponse/flusher），保留
// 事件解析与 OpenAI 转换，供 executor 的流式 pump / 非流式聚合复用。
//
// SOLO 事件序列（traework2api SPEC §4.6，实测）：
//
//	id:1
//	event:metadata
//	data:{"model":"","session_id":"...",...}
//
//	event:output                          ← ×N，核心内容
//	data:{"response":"<content 增量>",
//	      "reasoning_content":"<思考链增量>",
//	      "tool_calls":<null 或工具调用>}
//
//	event:token_usage
//	data:{"prompt_tokens":21,"completion_tokens":142,"total_tokens":163,...}
//
//	event:done
//	data:{"finish_reason":"stop"}
//
//	event:error
//	data:{"code":1005,"message":"..."}
package executor

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// soloEvent 单条 SOLO SSE 事件（归一化）。
type soloEvent struct {
	Event        string          // metadata | timing_cost | output | extra_info | token_usage | done | error
	Response     string          // output: content 增量
	Reasoning    string          // output: 思考链增量
	ToolCalls    json.RawMessage // output: 工具调用（null 或对象/数组）
	Usage        map[string]any  // token_usage
	FinishReason string          // done
	ErrorCode    int64           // error
	ErrorMessage string          // error
}

// soloStreamError 上游 SSE 流内的业务错误（event:error）。1005 → plan 权益不足。
type soloStreamError struct {
	Code int64
	Msg  string
}

func (e *soloStreamError) Error() string {
	return fmt.Sprintf("solo error code=%d msg=%s", e.Code, e.Msg)
}

func (e *soloStreamError) planExhausted() bool { return e.Code == 1005 }

// parseSOLOLine 解析一条事件（eventName 为 event 行值，dataLine 为 data 行值）。
func parseSOLOLine(eventName, dataLine string) (*soloEvent, error) {
	ev := &soloEvent{Event: strings.TrimSpace(eventName)}
	if dataLine == "" {
		return ev, nil
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(dataLine), &raw); err != nil {
		return nil, err
	}
	switch ev.Event {
	case "output":
		if v, ok := raw["response"].(string); ok {
			ev.Response = v
		}
		if v, ok := raw["reasoning_content"].(string); ok {
			ev.Reasoning = v
		}
		if tc, ok := raw["tool_calls"]; ok {
			ev.ToolCalls, _ = json.Marshal(tc)
		}
	case "token_usage":
		ev.Usage = raw
	case "done":
		if v, ok := raw["finish_reason"].(string); ok {
			ev.FinishReason = v
		}
	case "error":
		if v, ok := raw["code"].(float64); ok {
			ev.ErrorCode = int64(v)
		}
		if v, ok := raw["message"].(string); ok {
			ev.ErrorMessage = v
		}
	}
	return ev, nil
}

// sseState 维护一行 SSE 的 event/data 跨行累积。
type sseState struct {
	event string
	data  strings.Builder
}

func (s *sseState) reset() {
	s.event = ""
	s.data.Reset()
}

// scanLine 处理一行；事件边界（空行）时解析并返回触发的事件。
func scanLine(st *sseState, line string) *soloEvent {
	switch {
	case line == "":
		if st.event == "" {
			st.reset()
			return nil
		}
		ev, err := parseSOLOLine(st.event, st.data.String())
		st.reset()
		if err != nil {
			return nil
		}
		return ev
	case strings.HasPrefix(line, "event:"):
		st.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
	case strings.HasPrefix(line, "data:"):
		st.data.WriteString(strings.TrimPrefix(line, "data:"))
	case strings.HasPrefix(line, ":"):
		// 注释行忽略
	}
	return nil
}

// scanSOLO 逐事件遍历一条 SOLO SSE 流；onEvent 返回 error 时立即中止。
func scanSOLO(r io.Reader, onEvent func(*soloEvent) error) error {
	br := bufio.NewReaderSize(r, 64*1024)
	st := &sseState{}
	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		if ev := scanLine(st, strings.TrimRight(line, "\r\n")); ev != nil {
			if errEmit := onEvent(ev); errEmit != nil {
				return errEmit
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

// soloToOpenAIDelta 把 output 事件转成 OpenAI chunk 的 delta 字段。
// SOLO tool_call 的 `function_call` 字段 → OpenAI 标准 `function`。
func soloToOpenAIDelta(ev *soloEvent) (map[string]any, bool) {
	if ev.Event != "output" {
		return nil, false
	}
	delta := map[string]any{}
	if ev.Response != "" {
		delta["content"] = ev.Response
	}
	if ev.Reasoning != "" {
		delta["reasoning_content"] = ev.Reasoning
	}
	if len(ev.ToolCalls) > 0 && string(ev.ToolCalls) != "null" {
		var tc []map[string]any
		if err := json.Unmarshal(ev.ToolCalls, &tc); err == nil {
			for _, call := range tc {
				if fc, ok := call["function_call"].(map[string]any); ok {
					call["function"] = fc
					delete(call, "function_call")
				}
				// 清理 SOLO 专属字段，只保留标准 function{name,arguments}
				if fn, ok := call["function"].(map[string]any); ok {
					delete(fn, "namespace")
					delete(fn, "partial_arguments")
				}
			}
			delta["tool_calls"] = tc
		}
	}
	return delta, len(delta) > 0
}

// buildOpenAIChunk 组装一条 OpenAI chat.completion.chunk JSON；pendingUsage 在
// 非空时挂在 chunk 上（finish 事件带 usage 的上游行为）。
func buildOpenAIChunk(id string, created int64, model string, delta map[string]any, finish string, pendingUsage map[string]any) []byte {
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{
			map[string]any{
				"index": 0,
				"delta": delta,
			},
		},
	}
	choice := chunk["choices"].([]any)[0].(map[string]any)
	if finish != "" {
		choice["finish_reason"] = finish
	}
	if pendingUsage != nil {
		chunk["usage"] = pendingUsage
	}
	out, _ := json.Marshal(chunk)
	return out
}

// cleanChunkJSON strips empty-valued fields (null/""/[]/{}) from a chunk's
// choice deltas, so strict cross-format translators (the Anthropic message
// protocol Claude Code uses, via CPA) don't trip on empty fields SOLO may echo,
// e.g. {"tool_calls":[],"content":""}. Ported from workbuddy-cliproxy
// cleanChunkJSON minus the credit extraction (TRAE usage carries tokens only).
// Returns the input unchanged when it isn't JSON or has nothing to clean.
func cleanChunkJSON(s string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(s), &obj) != nil {
		return s
	}
	if choices, ok := obj["choices"].([]any); ok {
		for _, c := range choices {
			choice, ok := c.(map[string]any)
			if !ok {
				continue
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				for k, v := range delta {
					if isEmptyValue(v) {
						delete(delta, k)
					}
				}
			}
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return s
	}
	return string(out)
}

func isEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// aggregateSOLO 读取完整 SOLO SSE，聚合 response + reasoning + tool_calls + usage，
// 产出单个 OpenAI chat.completion（executor 非流式路径）。event:error 返回
// *soloStreamError。
func aggregateSOLO(r io.Reader, model string) ([]byte, error) {
	var (
		content      strings.Builder
		reasoning    strings.Builder
		finishReason = "stop"
		usage        map[string]any
		toolCalls    = map[int]map[string]any{}
		toolOrder    []int
		upstreamErr  error
	)
	err := scanSOLO(r, func(ev *soloEvent) error {
		switch ev.Event {
		case "output":
			content.WriteString(ev.Response)
			reasoning.WriteString(ev.Reasoning)
			mergeToolCallJSON(toolCalls, &toolOrder, ev.ToolCalls)
		case "token_usage":
			usage = ev.Usage
		case "done":
			if ev.FinishReason != "" {
				finishReason = ev.FinishReason
			}
		case "error":
			upstreamErr = &soloStreamError{Code: ev.ErrorCode, Msg: ev.ErrorMessage}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if upstreamErr != nil {
		return nil, upstreamErr
	}
	id := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	message := map[string]any{
		"role":    "assistant",
		"content": content.String(),
	}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolOrder) > 0 {
		sortInts(toolOrder)
		calls := make([]map[string]any, 0, len(toolOrder))
		for _, idx := range toolOrder {
			calls = append(calls, toolCalls[idx])
		}
		message["tool_calls"] = calls
	}
	resp := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
			},
		},
	}
	if usage != nil {
		resp["usage"] = usage
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// mergeToolCallJSON 把 SOLO output.tool_calls（可能 null/对象/数组）合并进
// toolCalls（按 index）。
func mergeToolCallJSON(toolCalls map[int]map[string]any, toolOrder *[]int, raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		var one map[string]any
		if json.Unmarshal(raw, &one) != nil {
			return
		}
		arr = []map[string]any{one}
	}
	for _, call := range arr {
		if call == nil {
			continue
		}
		idx := 0
		if v, ok := call["index"].(float64); ok {
			idx = int(v)
		}
		merged, seen := toolCalls[idx]
		if !seen {
			merged = map[string]any{"index": idx}
			toolCalls[idx] = merged
			*toolOrder = append(*toolOrder, idx)
		}
		mergeToolCallDelta(merged, call)
	}
}

// mergeToolCallDelta 把流式 tool_call 片段合并到累计对象：
// id/type/function.name 直覆盖，arguments 拼接；兼容上游 function_call 字段。
func mergeToolCallDelta(merged, delta map[string]any) {
	if v, ok := delta["id"].(string); ok && v != "" {
		merged["id"] = v
	}
	if v, ok := delta["type"].(string); ok && v != "" {
		merged["type"] = v
	}
	df, _ := delta["function"].(map[string]any)
	if df == nil {
		df, _ = delta["function_call"].(map[string]any)
	}
	if df == nil {
		return
	}
	delete(df, "namespace")
	delete(df, "partial_arguments")
	mf, _ := merged["function"].(map[string]any)
	if mf == nil {
		mf = map[string]any{}
		merged["function"] = mf
	}
	if v, ok := df["name"].(string); ok && v != "" {
		mf["name"] = v
	}
	if v, ok := df["arguments"].(string); ok && v != "" {
		if prev, _ := mf["arguments"].(string); prev != "" {
			mf["arguments"] = prev + v
		} else {
			mf["arguments"] = v
		}
	}
}

// sortInts 升序排序（避免为三行引入 sort 包）。
func sortInts(a []int) {
	for i := 0; i < len(a)-1; i++ {
		for j := i + 1; j < len(a); j++ {
			if a[j] < a[i] {
				a[i], a[j] = a[j], a[i]
			}
		}
	}
}
