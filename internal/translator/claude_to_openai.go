package translator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ClaudeToOpenAIRequest converts an Anthropic /v1/messages JSON payload into an OpenAI /v1/chat/completions JSON payload.
func ClaudeToOpenAIRequest(claudeBody map[string]any) (map[string]any, error) {
	result := make(map[string]any)

	// Model
	if m, ok := claudeBody["model"].(string); ok {
		result["model"] = m
	}

	// Stream
	if stream, ok := claudeBody["stream"].(bool); ok {
		result["stream"] = stream
	}

	// Temperature
	if temp, ok := claudeBody["temperature"]; ok && temp != nil {
		result["temperature"] = temp
	}

	// TopP
	if topP, ok := claudeBody["top_p"]; ok && topP != nil {
		result["top_p"] = topP
	}

	// MaxTokens
	if maxTokens, ok := claudeBody["max_tokens"]; ok && maxTokens != nil {
		result["max_tokens"] = maxTokens
	}

	// StopSequences
	if stop, ok := claudeBody["stop_sequences"]; ok && stop != nil {
		result["stop"] = stop
	}

	// Reasoning effort & thinking conversion
	if oc, ok := claudeBody["output_config"].(map[string]any); ok {
		if eff, ok := oc["effort"].(string); ok && eff != "" {
			result["reasoning_effort"] = eff
		}
	}
	if _, hasEffort := result["reasoning_effort"]; !hasEffort {
		if eff, ok := claudeBody["effort"].(string); ok && eff != "" {
			result["reasoning_effort"] = eff
		}
	}
	if th, ok := claudeBody["thinking"].(map[string]any); ok {
		if _, hasEffort := result["reasoning_effort"]; !hasEffort {
			tType, _ := th["type"].(string)
			switch tType {
			case "disabled":
				result["reasoning_effort"] = "none"
			case "adaptive":
				if eff, ok := th["effort"].(string); ok && eff != "" {
					result["reasoning_effort"] = eff
				} else {
					result["reasoning_effort"] = "medium"
				}
			case "enabled":
				if b, ok := th["budget_tokens"].(float64); ok {
					if b <= 2048 {
						result["reasoning_effort"] = "low"
					} else if b <= 8192 {
						result["reasoning_effort"] = "medium"
					} else {
						result["reasoning_effort"] = "high"
					}
				} else {
					result["reasoning_effort"] = "medium"
				}
			}
		}
		result["thinking"] = th
	}

	// Messages conversion
	var openAIMessages []any

	// 1. System prompt
	if sysRaw, ok := claudeBody["system"]; ok {
		switch sys := sysRaw.(type) {
		case string:
			if sys != "" {
				openAIMessages = append(openAIMessages, map[string]any{
					"role":    "system",
					"content": sys,
				})
			}
		case []any:
			var parts []string
			for _, item := range sys {
				if m, ok := item.(map[string]any); ok {
					if text, ok := m["text"].(string); ok && text != "" {
						parts = append(parts, text)
					}
				}
			}
			if len(parts) > 0 {
				openAIMessages = append(openAIMessages, map[string]any{
					"role":    "system",
					"content": strings.Join(parts, "\n\n"),
				})
			}
		}
	}

	// 2. Chat messages
	if msgsRaw, ok := claudeBody["messages"].([]any); ok {
		for _, mRaw := range msgsRaw {
			m, ok := mRaw.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if role == "" {
				role = "user"
			}

			contentRaw := m["content"]
			switch content := contentRaw.(type) {
			case string:
				openAIMessages = append(openAIMessages, map[string]any{
					"role":    role,
					"content": content,
				})
			case []any:
				// Content blocks
				var textParts []string
				var reasoningParts []string
				var openAIParts []any
				var toolCalls []any
				var toolResults []map[string]any
				for _, blockRaw := range content {
					block, ok := blockRaw.(map[string]any)
					if !ok {
						continue
					}
					bType, _ := block["type"].(string)
					switch bType {
					case "text":
						if t, ok := block["text"].(string); ok {
							textParts = append(textParts, t)
							openAIParts = append(openAIParts, map[string]any{
								"type": "text",
								"text": t,
							})
						}
					case "image":
						if src, ok := block["source"].(map[string]any); ok {
							srcType, _ := src["type"].(string)
							mediaType, _ := src["media_type"].(string)
							data, _ := src["data"].(string)
							if srcType == "base64" && data != "" {
								dataURL := fmt.Sprintf("data:%s;base64,%s", mediaType, data)
								openAIParts = append(openAIParts, map[string]any{
									"type": "image_url",
									"image_url": map[string]any{
										"url": dataURL,
									},
								})
							} else if srcType == "url" {
								if url, _ := src["url"].(string); url != "" {
									openAIParts = append(openAIParts, map[string]any{
										"type": "image_url",
										"image_url": map[string]any{
											"url": url,
										},
									})
								}
							}
						}
					case "tool_use":
						id, _ := block["id"].(string)
						name, _ := block["name"].(string)
						inputRaw := block["input"]
						argsStr := "{}"
						if inputRaw != nil {
							if bytes, err := json.Marshal(inputRaw); err == nil {
								argsStr = string(bytes)
							}
						}
						toolCalls = append(toolCalls, map[string]any{
							"id":   id,
							"type": "function",
							"function": map[string]any{
								"name":      name,
								"arguments": argsStr,
							},
						})
					case "tool_result":
						toolCallID, _ := block["tool_use_id"].(string)
						resContent := extractText(block["content"])
						if isErr, ok := block["is_error"].(bool); ok && isErr {
							// OpenAI tool messages have no error channel; fold the
							// flag into the text so the model still sees failure.
							resContent = "[tool_use_error] " + resContent
						}
						toolResults = append(toolResults, map[string]any{
							"role":         "tool",
							"tool_call_id": toolCallID,
							"content":      resContent,
						})
					case "thinking":
						if th, ok := block["thinking"].(string); ok && th != "" {
							reasoningParts = append(reasoningParts, th)
						}
					}
				}

				for _, tr := range toolResults {
					openAIMessages = append(openAIMessages, tr)
				}
				if len(toolCalls) > 0 || len(openAIParts) > 0 || len(reasoningParts) > 0 {
					msgObj := map[string]any{"role": role}
					if len(toolCalls) > 0 {
						msgObj["tool_calls"] = toolCalls
					}
					if len(reasoningParts) > 0 {
						msgObj["reasoning_content"] = strings.Join(reasoningParts, "\n\n")
					}
					if len(openAIParts) > len(textParts) {
						msgObj["content"] = openAIParts
					} else if len(textParts) > 0 {
						msgObj["content"] = strings.Join(textParts, "\n\n")
					} else if len(toolCalls) == 0 {
						msgObj["content"] = ""
					}
					openAIMessages = append(openAIMessages, msgObj)
				}
			}
		}
	}

	result["messages"] = openAIMessages

	// 3. Tools conversion
	if toolsRaw, ok := claudeBody["tools"].([]any); ok {
		var openAITools []any
		for _, tRaw := range toolsRaw {
			t, ok := tRaw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := t["name"].(string)
			desc, _ := t["description"].(string)
			schema, _ := t["input_schema"]
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			openAITools = append(openAITools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        name,
					"description": desc,
					"parameters":  schema,
				},
			})
		}
		if len(openAITools) > 0 {
			result["tools"] = openAITools
		}
	}

	// 4. Tool Choice conversion
	if tcRaw, ok := claudeBody["tool_choice"].(map[string]any); ok {
		tcType, _ := tcRaw["type"].(string)
		switch tcType {
		case "auto":
			result["tool_choice"] = "auto"
		case "any":
			result["tool_choice"] = "required"
		case "none":
			result["tool_choice"] = "none"
		case "tool":
			if name, ok := tcRaw["name"].(string); ok && name != "" {
				result["tool_choice"] = map[string]any{
					"type": "function",
					"function": map[string]any{
						"name": name,
					},
				}
			}
		}
		if disableParallel, ok := tcRaw["disable_parallel_tool_use"].(bool); ok && disableParallel {
			result["parallel_tool_calls"] = false
		}
	}

	return result, nil
}

func extractOpenAICachedTokens(usageMap map[string]any) int {
	if usageMap == nil {
		return 0
	}
	if details, ok := usageMap["prompt_tokens_details"].(map[string]any); ok {
		if cached := anyToInt(details["cached_tokens"]); cached > 0 {
			return cached
		}
	}
	if cached := anyToInt(usageMap["prompt_cache_hit_tokens"]); cached > 0 {
		return cached
	}
	return 0
}

func buildClaudeUsage(promptTokens, cachedTokens, outputTokens int) map[string]any {
	inputTokens := promptTokens - cachedTokens
	if inputTokens < 0 {
		inputTokens = 0
	}
	usage := map[string]any{
		"input_tokens":  inputTokens,
		"output_tokens": outputTokens,
	}
	if cachedTokens > 0 {
		usage["cache_read_input_tokens"] = cachedTokens
	}
	return usage
}

// OpenAIToClaudeResponse converts an OpenAI ChatCompletion JSON response into an Anthropic Message JSON response.
func OpenAIToClaudeResponse(data []byte, model string) ([]byte, error) {
	var openAIResp map[string]any
	if err := json.Unmarshal(data, &openAIResp); err != nil {
		return nil, err
	}

	id, _ := openAIResp["id"].(string)
	if id == "" {
		id = fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	if !strings.HasPrefix(id, "msg_") {
		id = "msg_" + id
	}

	respModel, _ := openAIResp["model"].(string)
	if respModel == "" {
		respModel = model
	}

	var contentBlocks []any
	stopReason := "end_turn"

	if choices, ok := openAIResp["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if fr, ok := choice["finish_reason"].(string); ok {
				switch fr {
				case "stop":
					stopReason = "end_turn"
				case "length":
					stopReason = "max_tokens"
				case "tool_calls", "function_call":
					stopReason = "tool_use"
				case "content_filter":
					stopReason = "refusal"
				default:
					stopReason = "end_turn"
				}
			}

			if msg, ok := choice["message"].(map[string]any); ok {
				rText, _ := msg["reasoning_content"].(string)
				text, _ := msg["content"].(string)
				if rText == "" && strings.Contains(text, "<think>") {
					rText, text = StripThinkTags(text)
				}
				if rText != "" {
					contentBlocks = append(contentBlocks, map[string]any{
						"type":     "thinking",
						"thinking": rText,
					})
				}
				if text != "" {
					contentBlocks = append(contentBlocks, map[string]any{
						"type": "text",
						"text": text,
					})
				}
				if tcList, ok := msg["tool_calls"].([]any); ok {
					for _, tcRaw := range tcList {
						if tc, ok := tcRaw.(map[string]any); ok {
							tcID, _ := tc["id"].(string)
							if tcID == "" {
								// Anthropic requires tool_use.id: Field required.
								tcID = fmt.Sprintf("toolu_%d", len(contentBlocks)+1)
							}
							if fn, ok := tc["function"].(map[string]any); ok {
								fnName, _ := fn["name"].(string)
								argsStr, _ := fn["arguments"].(string)
								var parsedArgs any
								if err := UnmarshalJSONPreserveNumbers([]byte(argsStr), &parsedArgs); err != nil || parsedArgs == nil {
									parsedArgs = map[string]any{}
								}
								contentBlocks = append(contentBlocks, map[string]any{
									"type":  "tool_use",
									"id":    tcID,
									"name":  fnName,
									"input": parsedArgs,
								})
							}
						}
					}
				}
			}
		}
	}
	if len(contentBlocks) == 0 {
		contentBlocks = append(contentBlocks, map[string]any{
			"type": "text",
			"text": "",
		})
	}

	inTokens := 0
	cachedTokens := 0
	outTokens := 0
	if usageMap, ok := openAIResp["usage"].(map[string]any); ok {
		inTokens = anyToInt(usageMap["prompt_tokens"])
		cachedTokens = extractOpenAICachedTokens(usageMap)
		outTokens = anyToInt(usageMap["completion_tokens"])
	}

	claudeResp := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         respModel,
		"content":       contentBlocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         buildClaudeUsage(inTokens, cachedTokens, outTokens),
	}

	return json.Marshal(claudeResp)
}

// OpenAIToClaudeSSETranslator manages streaming state to translate OpenAI SSE lines into Anthropic SSE lines.
type OpenAIToClaudeSSETranslator struct {
	Model            string
	msgID            string
	finishReason     string
	blockIndex       int
	nextBlockIndex   int
	outputTokens     int
	inTokens         int
	cachedTokens     int
	outputUsageKnown bool
	started          bool
	ended            bool
	blockStarted     bool
	blockType        string
	hasToolCalls     bool
	toolBlockIndices map[int]int
	toolBlockStarted map[int]bool
	thinkTags        ThinkTagState
}

// NewOpenAIToClaudeSSETranslator creates a new stateful translator.
func NewOpenAIToClaudeSSETranslator(model string) *OpenAIToClaudeSSETranslator {
	return &OpenAIToClaudeSSETranslator{
		Model:            model,
		msgID:            fmt.Sprintf("msg_%d", time.Now().UnixNano()),
		toolBlockIndices: make(map[int]int),
		toolBlockStarted: make(map[int]bool),
	}
}

func (t *OpenAIToClaudeSSETranslator) emitThinking(out *bytes.Buffer, reasoning string) {
	if reasoning == "" {
		return
	}
	if t.blockStarted && t.blockType != "thinking" {
		out.WriteString(fmt.Sprintf("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", t.blockIndex))
		t.blockStarted = false
	}
	if !t.blockStarted {
		t.blockStarted = true
		t.blockType = "thinking"
		t.blockIndex = t.nextBlockIndex
		t.nextBlockIndex++
		startBlock := map[string]any{
			"type":  "content_block_start",
			"index": t.blockIndex,
			"content_block": map[string]any{
				"type":     "thinking",
				"thinking": "",
			},
		}
		blockBytes, _ := json.Marshal(startBlock)
		out.WriteString(fmt.Sprintf("event: content_block_start\ndata: %s\n\n", string(blockBytes)))
	}
	deltaEvent := map[string]any{
		"type":  "content_block_delta",
		"index": t.blockIndex,
		"delta": map[string]any{
			"type":     "thinking_delta",
			"thinking": reasoning,
		},
	}
	deltaBytes, _ := json.Marshal(deltaEvent)
	out.WriteString(fmt.Sprintf("event: content_block_delta\ndata: %s\n\n", string(deltaBytes)))
}

func (t *OpenAIToClaudeSSETranslator) emitText(out *bytes.Buffer, text string) {
	if text == "" {
		return
	}
	if t.blockStarted && t.blockType != "text" {
		out.WriteString(fmt.Sprintf("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", t.blockIndex))
		t.blockStarted = false
	}
	if !t.blockStarted {
		t.blockStarted = true
		t.blockType = "text"
		t.blockIndex = t.nextBlockIndex
		t.nextBlockIndex++
		startBlock := map[string]any{
			"type":  "content_block_start",
			"index": t.blockIndex,
			"content_block": map[string]any{
				"type": "text",
				"text": "",
			},
		}
		blockBytes, _ := json.Marshal(startBlock)
		out.WriteString(fmt.Sprintf("event: content_block_start\ndata: %s\n\n", string(blockBytes)))
	}
	if !t.outputUsageKnown {
		t.outputTokens++
	}
	deltaEvent := map[string]any{
		"type":  "content_block_delta",
		"index": t.blockIndex,
		"delta": map[string]any{
			"type": "text_delta",
			"text": text,
		},
	}
	deltaBytes, _ := json.Marshal(deltaEvent)
	out.WriteString(fmt.Sprintf("event: content_block_delta\ndata: %s\n\n", string(deltaBytes)))
}

// TranslateChunk takes an OpenAI SSE data payload (e.g. `{"id":"...","choices":[{"delta":{"content":"hi"}}]}` or `[DONE]`)
// and returns the corresponding Anthropic SSE events formatted as raw SSE text.
func (t *OpenAIToClaudeSSETranslator) TranslateChunk(data []byte) ([]byte, bool, error) {
	if t.ended {
		return nil, true, nil
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		t.ended = true
		var out bytes.Buffer

		// Strict Anthropic contract: message_start MUST ALWAYS precede message_delta or message_stop.
		// If no chunks containing content or choices were received before [DONE], synthesize message_start now.
		if !t.started {
			t.started = true
			startEvent := map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id":      t.msgID,
					"type":    "message",
					"role":    "assistant",
					"content": []any{},
					"model":   t.Model,
					"usage":   buildClaudeUsage(t.inTokens, t.cachedTokens, 0),
				},
			}
			startBytes, _ := json.Marshal(startEvent)
			out.WriteString(fmt.Sprintf("event: message_start\ndata: %s\n\n", string(startBytes)))
		}

		for _, fragment := range t.thinkTags.Flush() {
			if fragment.Type == DeltaThinking {
				t.emitThinking(&out, fragment.Delta)
			} else {
				t.emitText(&out, fragment.Delta)
			}
		}
		if t.blockStarted {
			out.WriteString(fmt.Sprintf("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", t.blockIndex))
			t.blockStarted = false
			t.blockType = ""
		}

		// Stop any started tool call content blocks in ascending order of block index
		if len(t.toolBlockIndices) > 0 {
			var stopIndices []int
			for _, bIdx := range t.toolBlockIndices {
				stopIndices = append(stopIndices, bIdx)
			}
			sort.Ints(stopIndices)
			for _, bIdx := range stopIndices {
				out.WriteString(fmt.Sprintf("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", bIdx))
			}
		}

		stopReason := "end_turn"
		if t.finishReason == "length" {
			stopReason = "max_tokens"
		} else if t.hasToolCalls || t.finishReason == "tool_calls" || t.finishReason == "function_call" {
			stopReason = "tool_use"
		} else if t.finishReason == "content_filter" {
			stopReason = "refusal"
		}
		msgDeltaEvent := map[string]any{
			"type": "message_delta",
			"delta": map[string]any{
				"stop_reason":   stopReason,
				"stop_sequence": nil,
			},
			"usage": buildClaudeUsage(t.inTokens, t.cachedTokens, t.outputTokens),
		}
		msgDeltaBytes, _ := json.Marshal(msgDeltaEvent)
		out.WriteString(fmt.Sprintf("event: message_delta\ndata: %s\n\n", string(msgDeltaBytes)))
		out.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		return out.Bytes(), true, nil
	}

	var chunk map[string]any
	if err := json.Unmarshal(data, &chunk); err != nil {
		return nil, false, nil
	}

	if upstreamError := chunk["error"]; upstreamError != nil {
		t.ended = true
		var out bytes.Buffer
		// A mid-stream failure must not leave content blocks open: close the
		// active and any started tool blocks, then render the error as the
		// terminal frame (no stop_reason — the error itself is terminal).
		if t.blockStarted {
			out.WriteString(fmt.Sprintf("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", t.blockIndex))
			t.blockStarted = false
			t.blockType = ""
		}
		if len(t.toolBlockIndices) > 0 {
			stopIndices := make([]int, 0, len(t.toolBlockIndices))
			for _, bIdx := range t.toolBlockIndices {
				stopIndices = append(stopIndices, bIdx)
			}
			sort.Ints(stopIndices)
			for _, bIdx := range stopIndices {
				out.WriteString(fmt.Sprintf("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", bIdx))
			}
		}
		message := "Upstream stream failed"
		errType := "api_error"
		if detail, ok := upstreamError.(map[string]any); ok {
			if text, ok := detail["message"].(string); ok {
				message = text
			}
			switch tp, _ := detail["type"].(string); tp {
			case "invalid_request_error", "authentication_error", "permission_error",
				"not_found_error", "request_too_large", "rate_limit_error",
				"overloaded_error", "api_error":
				errType = tp
			}
		} else if text, ok := upstreamError.(string); ok {
			message = text
		}
		payload, err := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": errType, "message": message}})
		out.WriteString(fmt.Sprintf("event: error\ndata: %s\n\n", payload))
		return out.Bytes(), true, err
	}
	var out bytes.Buffer

	// Check for custom id or usage
	if id, ok := chunk["id"].(string); ok && id != "" && !t.started {
		t.msgID = "msg_" + id
	}

	if usageMap, ok := chunk["usage"].(map[string]any); ok {
		if pt := anyToInt(usageMap["prompt_tokens"]); pt > 0 {
			t.inTokens = pt
		}
		if cached := extractOpenAICachedTokens(usageMap); cached > 0 {
			t.cachedTokens = cached
		}
		if _, hasCT := usageMap["completion_tokens"]; hasCT {
			t.outputTokens = anyToInt(usageMap["completion_tokens"])
			t.outputUsageKnown = true
		}
	}

	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return out.Bytes(), false, nil
	}

	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil, false, nil
	}

	if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
		t.finishReason = fr
	}

	delta, ok := choice["delta"].(map[string]any)
	if !ok {
		return nil, false, nil
	}

	// 1. If this is the very first event, send message_start
	if !t.started {
		t.started = true
		startEvent := map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":      t.msgID,
				"type":    "message",
				"role":    "assistant",
				"content": []any{},
				"model":   t.Model,
				"usage":   buildClaudeUsage(t.inTokens, t.cachedTokens, 0),
			},
		}
		startBytes, _ := json.Marshal(startEvent)
		out.WriteString(fmt.Sprintf("event: message_start\ndata: %s\n\n", string(startBytes)))
	}

	// 2. Text delta or reasoning delta
	text, _ := delta["content"].(string)
	reasoning, _ := delta["reasoning_content"].(string)

	if reasoning != "" {
		t.emitThinking(&out, reasoning)
	}

	if text != "" {
		for _, fragment := range t.thinkTags.ProcessFeed(text) {
			if fragment.Type == DeltaThinking {
				t.emitThinking(&out, fragment.Delta)
			} else {
				t.emitText(&out, fragment.Delta)
			}
		}
	}

	// 3. Tool calls streaming
	if tcList, ok := delta["tool_calls"].([]any); ok && len(tcList) > 0 {
		t.hasToolCalls = true
		for _, fragment := range t.thinkTags.Flush() {
			if fragment.Type == DeltaThinking {
				t.emitThinking(&out, fragment.Delta)
			} else {
				t.emitText(&out, fragment.Delta)
			}
		}
		if t.blockStarted {
			out.WriteString(fmt.Sprintf("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", t.blockIndex))
			t.blockStarted = false
			t.blockType = ""
		}

		for _, tcRaw := range tcList {
			tc, ok := tcRaw.(map[string]any)
			if !ok {
				continue
			}
			tcIdx := 0
			if rawIdx, ok := tc["index"]; ok {
				if f, ok := rawIdx.(float64); ok {
					tcIdx = int(f)
				}
			}

			fn, _ := tc["function"].(map[string]any)
			fnName := ""
			fnArgs := ""
			if fn != nil {
				fnName, _ = fn["name"].(string)
				fnArgs, _ = fn["arguments"].(string)
			}

			if !t.toolBlockStarted[tcIdx] {
				t.toolBlockStarted[tcIdx] = true
				cIdx := t.nextBlockIndex
				t.nextBlockIndex++
				t.toolBlockIndices[tcIdx] = cIdx

				tcID, _ := tc["id"].(string)
				if tcID == "" {
					tcID = fmt.Sprintf("toolu_%d_%d", time.Now().UnixNano(), tcIdx)
				}

				startBlock := map[string]any{
					"type":  "content_block_start",
					"index": cIdx,
					"content_block": map[string]any{
						"type":  "tool_use",
						"id":    tcID,
						"name":  fnName,
						"input": map[string]any{},
					},
				}
				sbBytes, _ := json.Marshal(startBlock)
				out.WriteString(fmt.Sprintf("event: content_block_start\ndata: %s\n\n", string(sbBytes)))
			}

			if fnArgs != "" {
				cIdx := t.toolBlockIndices[tcIdx]
				if !t.outputUsageKnown {
					t.outputTokens++
				}
				deltaEvent := map[string]any{
					"type":  "content_block_delta",
					"index": cIdx,
					"delta": map[string]any{
						"type":         "input_json_delta",
						"partial_json": fnArgs,
					},
				}
				dBytes, _ := json.Marshal(deltaEvent)
				out.WriteString(fmt.Sprintf("event: content_block_delta\ndata: %s\n\n", string(dBytes)))
			}
		}
	}

	return out.Bytes(), false, nil
}
