package translator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// GeminiToOpenAIRequest converts a Google Gemini generateContent JSON payload
// into an OpenAI /v1/chat/completions JSON payload.
// Accepts both camelCase REST fields and snake_case google-genai Python SDK / ADK fields.
func getMapKeyAny(m map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v, true
		}
	}
	return nil, false
}

func GeminiToOpenAIRequest(geminiBody map[string]any, model string) (map[string]any, error) {
	result := make(map[string]any)
	result["model"] = model

	var messages []any

	// 1. System instruction
	sysRaw, _ := getMapKeyAny(geminiBody, "systemInstruction", "system_instruction")
	if sys, ok := sysRaw.(map[string]any); ok {
		var sysText strings.Builder
		if parts, ok := sys["parts"].([]any); ok {
			for _, p := range parts {
				if pm, ok := p.(map[string]any); ok {
					if t, ok := pm["text"].(string); ok {
						sysText.WriteString(t)
					}
				}
			}
		}
		if sysText.Len() > 0 {
			messages = append(messages, map[string]any{
				"role":    "system",
				"content": sysText.String(),
			})
		}
	} else if sysStr, ok := sysRaw.(string); ok && sysStr != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": sysStr,
		})
	}

	// 2. Contents (multi-turn history)
	if contents, ok := geminiBody["contents"].([]any); ok {
		pendingToolIDs := make(map[string][]string)
		for _, c := range contents {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			role, _ := cm["role"].(string)
			if role == "" || role == "user" {
				role = "user"
			} else if role == "model" {
				role = "assistant"
			}

			parts, _ := cm["parts"].([]any)
			explicitResponseIDs := make(map[string]bool)
			for _, p := range parts {
				if part, ok := p.(map[string]any); ok {
					frRaw, _ := getMapKeyAny(part, "functionResponse", "function_response")
					if response, ok := frRaw.(map[string]any); ok {
						if id, _ := response["id"].(string); id != "" {
							explicitResponseIDs[id] = true
						}
					}
				}
			}
			var textParts []string
			var reasoningParts []string
			var toolCalls []any
			var hasComplexParts bool
			var contentBlocks []any
			for _, p := range parts {
				pm, ok := p.(map[string]any)
				if !ok {
					continue
				}

				if t, ok := pm["text"].(string); ok {
					if thought, _ := pm["thought"].(bool); thought {
						reasoningParts = append(reasoningParts, t)
					} else {
						textParts = append(textParts, t)
						contentBlocks = append(contentBlocks, map[string]any{
							"type": "text",
							"text": t,
						})
					}
				} else if fcRaw, ok := getMapKeyAny(pm, "functionCall", "function_call"); ok {
					fc, ok := fcRaw.(map[string]any)
					if !ok {
						continue
					}
					name, _ := fc["name"].(string)
					argsMap, _ := fc["args"].(map[string]any)
					argsBytes, _ := MarshalJSONNoEscape(argsMap)
					callID, _ := fc["id"].(string)
					if callID == "" {
						callID = "call_" + uuid.New().String()
					}
					if name != "" {
						pendingToolIDs[name] = append(pendingToolIDs[name], callID)
					}
					toolCalls = append(toolCalls, map[string]any{
						"id":   callID,
						"type": "function",
						"function": map[string]any{
							"name":      name,
							"arguments": string(argsBytes),
						},
					})
				} else if frRaw, ok := getMapKeyAny(pm, "functionResponse", "function_response"); ok {
					fr, ok := frRaw.(map[string]any)
					if !ok {
						continue
					}
					// Tool response turn (OpenAI requires tool_call_id on every role:tool message)
					name, _ := fr["name"].(string)
					callID, _ := fr["id"].(string)
					if callID == "" {
						for _, id := range pendingToolIDs[name] {
							if !explicitResponseIDs[id] {
								callID = id
								break
							}
						}
					}
					if callID != "" {
						for pendingName, ids := range pendingToolIDs {
							for i, id := range ids {
								if id == callID {
									pendingToolIDs[pendingName] = append(ids[:i], ids[i+1:]...)
									break
								}
							}
						}
					} else {
						callID = "call_" + uuid.New().String()
					}
					respData := fr["response"]
					var respStr string
					if s, ok := respData.(string); ok {
						respStr = s
					} else {
						b, _ := MarshalJSONNoEscape(respData)
						respStr = string(b)
					}
					messages = append(messages, map[string]any{
						"role":         "tool",
						"tool_call_id": callID,
						"name":         name,
						"content":      respStr,
					})
				} else if inlineRaw, ok := getMapKeyAny(pm, "inlineData", "inline_data"); ok {
					inline, ok := inlineRaw.(map[string]any)
					if !ok {
						continue
					}
					hasComplexParts = true
					mimeRaw, _ := getMapKeyAny(inline, "mimeType", "mime_type")
					mimeType, _ := mimeRaw.(string)
					dataStr, _ := inline["data"].(string)
					contentBlocks = append(contentBlocks, map[string]any{
						"type": "image_url",
						"image_url": map[string]any{
							"url": fmt.Sprintf("data:%s;base64,%s", mimeType, dataStr),
						},
					})
				}
			}
			if len(toolCalls) > 0 {
				msg := map[string]any{
					"role":       "assistant",
					"tool_calls": toolCalls,
				}
				if len(textParts) > 0 {
					msg["content"] = strings.Join(textParts, "\n")
				}
				if role == "assistant" && len(reasoningParts) > 0 {
					msg["reasoning_content"] = strings.Join(reasoningParts, "\n")
				}
				messages = append(messages, msg)
			} else if hasComplexParts {
				msg := map[string]any{
					"role":    role,
					"content": contentBlocks,
				}
				if role == "assistant" && len(reasoningParts) > 0 {
					msg["reasoning_content"] = strings.Join(reasoningParts, "\n")
				}
				messages = append(messages, msg)
			} else if len(textParts) > 0 || (role == "assistant" && len(reasoningParts) > 0) {
				msg := map[string]any{
					"role":    role,
					"content": strings.Join(textParts, "\n"),
				}
				if role == "assistant" && len(reasoningParts) > 0 {
					msg["reasoning_content"] = strings.Join(reasoningParts, "\n")
				}
				messages = append(messages, msg)
			}
		}
	}

	result["messages"] = messages

	// 3. Generation config
	gcRaw, _ := getMapKeyAny(geminiBody, "generationConfig", "generation_config")
	if gc, ok := gcRaw.(map[string]any); ok {
		if temp, ok := gc["temperature"]; ok {
			result["temperature"] = temp
		}
		if topP, ok := getMapKeyAny(gc, "topP", "top_p"); ok {
			result["top_p"] = topP
		}
		if maxTok, ok := getMapKeyAny(gc, "maxOutputTokens", "max_output_tokens"); ok {
			result["max_tokens"] = maxTok
		}
		if stop, ok := getMapKeyAny(gc, "stopSequences", "stop_sequences"); ok {
			result["stop"] = stop
		}
		tcRaw, _ := getMapKeyAny(gc, "thinkingConfig", "thinking_config")
		if tc, ok := tcRaw.(map[string]any); ok {
			var budget float64
			var hasBudget bool
			budgetRaw, _ := getMapKeyAny(tc, "thinkingBudget", "thinking_budget")
			switch b := budgetRaw.(type) {
			case float64:
				budget = b
				hasBudget = true
			case int:
				budget = float64(b)
				hasBudget = true
			case int64:
				budget = float64(b)
				hasBudget = true
			case json.Number:
				if f, err := b.Float64(); err == nil {
					budget = f
					hasBudget = true
				}
			}
			if hasBudget {
				switch {
				case budget == 0:
					result["reasoning_effort"] = "none"
				case budget < 0:
					// Gemini -1 enables dynamic automatic thinking.
					result["reasoning_effort"] = "medium"
				case budget <= 2048:
					result["reasoning_effort"] = "low"
				case budget <= 8192:
					result["reasoning_effort"] = "medium"
				case budget <= 16384:
					result["reasoning_effort"] = "high"
				default:
					result["reasoning_effort"] = "max"
				}
			} else if rawLevel, exists := getMapKeyAny(tc, "thinkingLevel", "thinking_level"); exists {
				switch lv := rawLevel.(type) {
				case string:
					switch strings.ToLower(strings.TrimSpace(lv)) {
					case "minimal", "low", "medium", "high", "xhigh":
						result["reasoning_effort"] = strings.ToLower(strings.TrimSpace(lv))
					}
				case float64, int, int64:
					n := anyToInt(lv)
					switch {
					case n >= 100:
						result["reasoning_effort"] = "xhigh"
					case n >= 3:
						result["reasoning_effort"] = "high"
					case n == 2:
						result["reasoning_effort"] = "medium"
					case n == 1:
						result["reasoning_effort"] = "low"
					}
				}
			}
		}
	}

	// 4. Tools (functionDeclarations / function_declarations)
	if toolsRaw, ok := geminiBody["tools"].([]any); ok {
		var openAITools []any
		for _, tItem := range toolsRaw {
			if tm, ok := tItem.(map[string]any); ok {
				declsRaw, _ := getMapKeyAny(tm, "functionDeclarations", "function_declarations")
				if decls, ok := declsRaw.([]any); ok {
					for _, d := range decls {
						if dm, ok := d.(map[string]any); ok {
							fnObj := map[string]any{
								"name": dm["name"],
							}
							if desc, ok := dm["description"]; ok {
								fnObj["description"] = desc
							}
							if params, ok := dm["parameters"]; ok {
								fnObj["parameters"] = params
							}
							openAITools = append(openAITools, map[string]any{
								"type":     "function",
								"function": fnObj,
							})
						}
					}
				}
			}
		}
		if len(openAITools) > 0 {
			result["tools"] = openAITools
		}
	}

	// 5. Tool config (toolConfig / tool_config)
	tcCfgRaw, _ := getMapKeyAny(geminiBody, "toolConfig", "tool_config")
	if tc, ok := tcCfgRaw.(map[string]any); ok {
		fccRaw, _ := getMapKeyAny(tc, "functionCallingConfig", "function_calling_config")
		if fcc, ok := fccRaw.(map[string]any); ok {
			if mode, ok := fcc["mode"].(string); ok {
				switch strings.ToUpper(mode) {
				case "AUTO":
					result["tool_choice"] = "auto"
				case "ANY":
					allowedRaw, _ := getMapKeyAny(fcc, "allowedFunctionNames", "allowed_function_names")
					if allowed, ok := allowedRaw.([]any); ok && len(allowed) == 1 {
						if name, ok := allowed[0].(string); ok && name != "" {
							result["tool_choice"] = map[string]any{
								"type":     "function",
								"function": map[string]any{"name": name},
							}
							break
						}
					}
					result["tool_choice"] = "required"
				case "NONE":
					result["tool_choice"] = "none"
				}
			}
		}
	}

	return result, nil
}

// OpenAIToGeminiResponse converts an OpenAI ChatCompletion JSON response
// into a Google Gemini generateContent response object.
func OpenAIToGeminiResponse(data []byte, model string) ([]byte, error) {
	var openAIResp map[string]any
	if err := json.Unmarshal(data, &openAIResp); err != nil {
		return nil, err
	}

	var parts []any
	var finishReason = "STOP"

	if choices, ok := openAIResp["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if msg, ok := choice["message"].(map[string]any); ok {
				reasoningText, _ := msg["reasoning_content"].(string)
				if reasoningText == "" {
					reasoningText, _ = msg["reasoning"].(string)
				}
				text, _ := msg["content"].(string)
				if reasoningText == "" && text != "" {
					reasoningText, text = StripThinkTags(text)
				}
				if reasoningText != "" {
					parts = append(parts, map[string]any{"text": reasoningText, "thought": true})
				}
				if text != "" {
					parts = append(parts, map[string]any{"text": text})
				}
				if toolCalls, ok := msg["tool_calls"].([]any); ok {
					for _, tcRaw := range toolCalls {
						if tc, ok := tcRaw.(map[string]any); ok {
							if fn, ok := tc["function"].(map[string]any); ok {
								name, _ := fn["name"].(string)
								argsStr, _ := fn["arguments"].(string)
								var argsMap map[string]any
								if strings.TrimSpace(argsStr) == "" {
									argsMap = map[string]any{}
								} else if err := json.Unmarshal([]byte(argsStr), &argsMap); err != nil || argsMap == nil {
									argsMap = map[string]any{"input": argsStr}
								}
								fc := map[string]any{"name": name, "args": argsMap}
								if id, ok := tc["id"].(string); ok && id != "" {
									fc["id"] = id
								}
								parts = append(parts, map[string]any{"functionCall": fc})
							}
						}
					}
				}
			}
			if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
				switch fr {
				case "length":
					finishReason = "MAX_TOKENS"
				case "content_filter":
					finishReason = "SAFETY"
				default:
					finishReason = "STOP"
				}
			}
		}
	}

	if parts == nil {
		parts = []any{map[string]any{"text": ""}}
	}

	candidate := map[string]any{
		"content": map[string]any{
			"role":  "model",
			"parts": parts,
		},
		"finishReason": finishReason,
		"index":        0,
	}

	geminiResp := map[string]any{
		"candidates":   []any{candidate},
		"modelVersion": model,
	}

	if usage, ok := openAIResp["usage"].(map[string]any); ok {
		pt, _ := usage["prompt_tokens"].(float64)
		ct, _ := usage["completion_tokens"].(float64)
		tt, _ := usage["total_tokens"].(float64)
		geminiResp["usageMetadata"] = map[string]any{
			"promptTokenCount":     int(pt),
			"candidatesTokenCount": int(ct),
			"totalTokenCount":      int(tt),
		}
	}

	return json.Marshal(geminiResp)
}

type geminiStreamingToolCall struct {
	id   string
	name string
	args strings.Builder
}

// OpenAIToGeminiSSETranslator translates OpenAI ChatCompletion SSE chunks
// into Google Gemini streamGenerateContent SSE chunks.
type OpenAIToGeminiSSETranslator struct {
	toolCalls    map[int]*geminiStreamingToolCall
	Model        string
	toolOrder    []int
	thinkTags    ThinkTagState
	done         bool
	failed       bool
	toolsEmitted bool
}

// NewOpenAIToGeminiSSETranslator creates a new streaming translator for Gemini.
func NewOpenAIToGeminiSSETranslator(model string) *OpenAIToGeminiSSETranslator {
	return &OpenAIToGeminiSSETranslator{
		Model:     model,
		toolCalls: make(map[int]*geminiStreamingToolCall),
	}
}

func appendGeminiThinkDeltas(parts []any, deltas []StreamDelta) []any {
	for _, d := range deltas {
		if d.Delta == "" {
			continue
		}
		if d.Type == DeltaThinking {
			parts = append(parts, map[string]any{"text": d.Delta, "thought": true})
		} else {
			parts = append(parts, map[string]any{"text": d.Delta})
		}
	}
	return parts
}

// TranslateChunk converts a single OpenAI SSE chunk into a Gemini SSE chunk.
func (t *OpenAIToGeminiSSETranslator) TranslateChunk(data []byte) ([]byte, bool, error) {
	if t.failed {
		return nil, true, nil
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		if t.done {
			return nil, true, nil
		}
		t.done = true
		var candidates []any
		parts := appendGeminiThinkDeltas(nil, t.thinkTags.Flush())
		if len(t.toolCalls) > 0 && !t.toolsEmitted {
			t.toolsEmitted = true
			for _, idx := range t.toolOrder {
				tc := t.toolCalls[idx]
				var argsMap map[string]any
				argsStr := tc.args.String()
				if strings.TrimSpace(argsStr) == "" {
					argsMap = map[string]any{}
				} else if err := json.Unmarshal([]byte(argsStr), &argsMap); err != nil || argsMap == nil {
					argsMap = map[string]any{"input": argsStr}
				}
				parts = append(parts, map[string]any{
					"functionCall": map[string]any{
						"id":   tc.id,
						"name": tc.name,
						"args": argsMap,
					},
				})
			}
		}
		if len(parts) > 0 {
			candidates = append(candidates, map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": parts,
				},
				"finishReason": "STOP",
				"index":        0,
			})
		} else {
			candidates = append(candidates, map[string]any{
				"finishReason": "STOP",
				"index":        0,
			})
		}
		donePayload := map[string]any{
			"candidates":   candidates,
			"modelVersion": t.Model,
		}
		b, _ := json.Marshal(donePayload)
		return []byte(fmt.Sprintf("data: %s\n\n", string(b))), true, nil
	}

	var chunk map[string]any
	if err := json.Unmarshal(data, &chunk); err != nil {
		return nil, false, nil
	}

	if upstreamError := chunk["error"]; upstreamError != nil {
		t.failed, t.done = true, true
		message := "Upstream stream failed"
		if detail, ok := upstreamError.(map[string]any); ok {
			if text, ok := detail["message"].(string); ok {
				message = text
			}
		} else if text, ok := upstreamError.(string); ok {
			message = text
		}
		payload, err := json.Marshal(map[string]any{"error": map[string]any{"code": 502, "status": "UNAVAILABLE", "message": message}})
		return []byte(fmt.Sprintf("data: %s\n\n", payload)), true, err
	}
	choices, _ := chunk["choices"].([]any)
	var usageMetadata map[string]any
	if usage, ok := chunk["usage"].(map[string]any); ok {
		pt, _ := usage["prompt_tokens"].(float64)
		ct, _ := usage["completion_tokens"].(float64)
		tt, _ := usage["total_tokens"].(float64)
		usageMetadata = map[string]any{
			"promptTokenCount":     int(pt),
			"candidatesTokenCount": int(ct),
			"totalTokenCount":      int(tt),
		}
	}

	if len(choices) == 0 {
		if usageMetadata != nil {
			geminiChunk := map[string]any{
				"candidates":    []any{},
				"usageMetadata": usageMetadata,
				"modelVersion":  t.Model,
			}
			b, _ := json.Marshal(geminiChunk)
			return []byte(fmt.Sprintf("data: %s\n\n", string(b))), false, nil
		}
		return nil, false, nil
	}

	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil, false, nil
	}

	delta, ok := choice["delta"].(map[string]any)
	if !ok {
		return nil, false, nil
	}

	// Accumulate streaming tool call deltas
	if tcList, ok := delta["tool_calls"].([]any); ok {
		for _, tcRaw := range tcList {
			if tc, ok := tcRaw.(map[string]any); ok {
				idx := 0
				if rawIdx, ok := tc["index"]; ok {
					if f, ok := rawIdx.(float64); ok {
						idx = int(f)
					}
				}
				st, exists := t.toolCalls[idx]
				if !exists {
					st = &geminiStreamingToolCall{}
					t.toolCalls[idx] = st
					t.toolOrder = append(t.toolOrder, idx)
				}
				if callID, ok := tc["id"].(string); ok && callID != "" {
					st.id = callID
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					if name, ok := fn["name"].(string); ok && name != "" {
						st.name = name
					}
					if args, ok := fn["arguments"].(string); ok && args != "" {
						st.args.WriteString(args)
					}
				}
			}
		}
	}

	var parts []any
	if reasoningText, _ := delta["reasoning_content"].(string); reasoningText != "" {
		parts = append(parts, map[string]any{"text": reasoningText, "thought": true})
	} else if reasoningText, _ := delta["reasoning"].(string); reasoningText != "" {
		parts = append(parts, map[string]any{"text": reasoningText, "thought": true})
	}
	if text, ok := delta["content"].(string); ok && text != "" {
		parts = appendGeminiThinkDeltas(parts, t.thinkTags.ProcessFeed(text))
	}

	fr, _ := choice["finish_reason"].(string)
	geminiReason := "STOP"
	switch fr {
	case "length":
		geminiReason = "MAX_TOKENS"
	case "content_filter":
		geminiReason = "SAFETY"
	}
	if fr != "" {
		t.done = true
		parts = appendGeminiThinkDeltas(parts, t.thinkTags.Flush())
	}

	// If tool calls were accumulated and finishReason arrived, flush the functionCalls
	if fr != "" && len(t.toolCalls) > 0 && !t.toolsEmitted {
		t.toolsEmitted = true
		t.done = true
		for _, idx := range t.toolOrder {
			tc := t.toolCalls[idx]
			var argsMap map[string]any
			argsStr := tc.args.String()
			if strings.TrimSpace(argsStr) == "" {
				argsMap = map[string]any{}
			} else if err := json.Unmarshal([]byte(argsStr), &argsMap); err != nil || argsMap == nil {
				argsMap = map[string]any{"input": argsStr}
			}
			parts = append(parts, map[string]any{
				"functionCall": map[string]any{
					"id":   tc.id,
					"name": tc.name,
					"args": argsMap,
				},
			})
		}
	}

	if len(parts) == 0 {
		if fr != "" {
			donePayload := map[string]any{
				"candidates": []any{
					map[string]any{
						"finishReason": geminiReason,
						"index":        0,
					},
				},
				"modelVersion": t.Model,
			}
			if usageMetadata != nil {
				donePayload["usageMetadata"] = usageMetadata
			}
			b, _ := json.Marshal(donePayload)
			return []byte(fmt.Sprintf("data: %s\n\n", string(b))), true, nil
		}
		return nil, false, nil
	}

	candidate := map[string]any{
		"content": map[string]any{
			"role":  "model",
			"parts": parts,
		},
		"index": 0,
	}
	if fr != "" {
		candidate["finishReason"] = geminiReason
	}

	geminiChunk := map[string]any{
		"candidates":   []any{candidate},
		"modelVersion": t.Model,
	}
	if usageMetadata != nil {
		geminiChunk["usageMetadata"] = usageMetadata
	}

	b, _ := json.Marshal(geminiChunk)
	return []byte(fmt.Sprintf("data: %s\n\n", string(b))), fr != "", nil
}
