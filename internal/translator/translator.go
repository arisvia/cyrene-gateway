package translator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Format represents an API format type.
type Format string

const (
	FormatOpenAI    Format = "openai"
	FormatAnthropic Format = "anthropic"
	FormatGemini    Format = "gemini"
	FormatResponses Format = "responses"
)

// TranslateRequest converts an OpenAI-format request body to the target provider format.
// Returns the translated body as a map, ready for JSON marshaling.
func TranslateRequest(targetFormat Format, model string, body map[string]any, stream bool) (map[string]any, error) {
	switch targetFormat {
	case FormatOpenAI:
		// Already OpenAI format, just set model
		body["model"] = model
		return body, nil
	case FormatAnthropic:
		return openAIToClaude(model, body, stream)
	case FormatGemini:
		return openAIToGemini(model, body, stream)
	case FormatResponses:
		return OpenAIToResponsesRequest(model, body, stream)
	default:
		return nil, fmt.Errorf("unsupported target format: %s", targetFormat)
	}
}

// TranslateResponse converts a provider response body back to OpenAI format.
func TranslateResponse(sourceFormat Format, data []byte, model string) ([]byte, error) {
	switch sourceFormat {
	case FormatOpenAI:
		return data, nil
	case FormatAnthropic:
		return claudeToOpenAI(data, model)
	case FormatGemini:
		return geminiToOpenAI(data, model)
	case FormatResponses:
		return ResponsesToOpenAIResponse(data, model)
	default:
		return data, nil
	}
}

// SSETranslator holds provider-to-OpenAI streaming state for one request.
type SSETranslator struct {
	format            Format
	model             string
	responses         *ResponsesSSEToOpenAITranslator
	claudeUsage       map[string]any
	claudeToolIndices map[int]int
	geminiToolIndices map[string]int
	nextToolIndex     int
	done              bool
}

// NewSSETranslator creates a translator that must be reused for all chunks of one request.
func NewSSETranslator(format Format, model string) *SSETranslator {
	t := &SSETranslator{format: format, model: model}
	switch format {
	case FormatResponses:
		t.responses = NewResponsesSSEToOpenAITranslator(model)
	case FormatAnthropic:
		t.claudeUsage = make(map[string]any)
		t.claudeToolIndices = make(map[int]int)
	case FormatGemini:
		t.geminiToolIndices = make(map[string]int)
	}
	return t
}

// TranslateChunk returns an OpenAI data payload without SSE framing, including terminal errors.
func (t *SSETranslator) TranslateChunk(data []byte) ([]byte, bool, error) {
	if t.done {
		return nil, true, nil
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		t.done = true
		return []byte("[DONE]"), true, nil
	}
	var event map[string]any
	if err := json.Unmarshal(data, &event); err != nil {
		return nil, false, fmt.Errorf("invalid %s SSE payload: %w", t.format, err)
	}
	if event == nil {
		return nil, false, fmt.Errorf("SSE payload must be an object")
	}
	if payload := openAISSEError(event); payload != nil {
		t.done = true
		return payload, true, nil
	}

	var out []byte
	var done bool
	var err error
	switch t.format {
	case FormatAnthropic:
		out, done, err = t.translateClaude(event)
	case FormatGemini:
		out, done, err = t.translateGemini(event)
	case FormatResponses:
		out, done, err = t.responses.TranslateChunk(data)
	default:
		return data, false, nil
	}
	t.done = done
	return out, done, err
}

func openAISSEError(event map[string]any) []byte {
	raw := event["error"]
	if event["type"] == "response.failed" {
		if response, ok := event["response"].(map[string]any); ok {
			raw = response["error"]
		}
		if raw == nil {
			raw = map[string]any{"message": "Upstream response failed"}
		}
	} else if event["type"] == "error" && raw == nil {
		raw = event
	}
	if raw == nil {
		return nil
	}
	detail := map[string]any{"type": "upstream_error", "message": "Upstream stream failed"}
	switch upstream := raw.(type) {
	case map[string]any:
		for _, key := range []string{"message", "type", "code", "param"} {
			if value, ok := upstream[key]; ok && value != nil {
				detail[key] = value
			}
		}
		if status, ok := upstream["status"].(string); ok && upstream["type"] == nil {
			detail["type"] = status
		}
	case string:
		detail["message"] = upstream
	}
	out, _ := json.Marshal(map[string]any{"error": detail})
	return out
}

// ParseSSEDataLine parses a single line from an SSE stream.
// It handles optional leading "data:" with or without space ("data: " or "data:"),
// strips trailing \r / whitespace, and reports whether the line is [DONE].
// Returns (payload, isDone, ok). If ok is false, the line was not a data line or was empty.
func ParseSSEDataLine(line []byte) (payload []byte, isDone bool, ok bool) {
	line = bytes.TrimSpace(bytes.TrimSuffix(line, []byte("\r")))
	if !bytes.HasPrefix(line, []byte("data:")) {
		return nil, false, false
	}
	payload = bytes.TrimSpace(line[5:])
	if len(payload) == 0 {
		return nil, false, false
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		return nil, true, true
	}
	return payload, false, true
}

// ParseSSEDataLineString is the string variant of ParseSSEDataLine.
func ParseSSEDataLineString(line string) (payload string, isDone bool, ok bool) {
	line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	if !strings.HasPrefix(line, "data:") {
		return "", false, false
	}
	payload = strings.TrimSpace(line[5:])
	if len(payload) == 0 {
		return "", false, false
	}
	if payload == "[DONE]" {
		return "", true, true
	}
	return payload, false, true
}

// --- OpenAI → Claude ---

func openAIToClaude(model string, body map[string]any, stream bool) (map[string]any, error) {
	result := map[string]any{
		"model":      model,
		"max_tokens": getMaxTokens(body),
		"stream":     stream,
	}

	if temp, ok := body["temperature"]; ok {
		result["temperature"] = temp
	}
	if topP, ok := body["top_p"]; ok {
		result["top_p"] = topP
	}
	if stopRaw, ok := body["stop"]; ok {
		switch s := stopRaw.(type) {
		case string:
			if s != "" {
				result["stop_sequences"] = []string{s}
			}
		case []string:
			if len(s) > 0 {
				result["stop_sequences"] = s
			}
		case []any:
			if len(s) > 0 {
				result["stop_sequences"] = s
			}
		}
	}

	// Extract messages
	messages, _ := body["messages"].([]any)
	var systemParts []string
	var claudeMessages []any
	// Index all declared tool_calls in assistant messages to salvage orphaned tool
	// results
	declaredToolIDs := make(map[string]bool)
	for _, m := range messages {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "assistant" {
			if tcList, ok := mm["tool_calls"].([]any); ok {
				for _, tc := range tcList {
					if tcm, ok := tc.(map[string]any); ok {
						if id, _ := tcm["id"].(string); id != "" {
							declaredToolIDs[id] = true
						}
					}
				}
			}
		}
	}

	for _, msgRaw := range messages {
		msg, ok := msgRaw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)

		switch role {
		case "system", "developer":
			text := extractText(msg["content"])
			if text != "" {
				if len(claudeMessages) == 0 {
					// Leading system prompt
					systemParts = append(systemParts, text)
				} else {
					// Mid-conversation system prompt -> wrap as user notice to avoid Anthropic 400
					claudeMessages = append(claudeMessages, map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{
								"type": "text",
								"text": "[System Instruction]: " + text,
							},
						},
					})
				}
			}
		case "user", "assistant":
			claudeMsg := convertMessageToClaude(msg)
			if claudeMsg != nil {
				claudeMessages = append(claudeMessages, claudeMsg)
			}
		case "tool":
			toolCallID, _ := msg["tool_call_id"].(string)
			// Orphaned tool result (call_id truncated away): salvage as user text.
			if len(declaredToolIDs) > 0 && toolCallID != "" && !declaredToolIDs[toolCallID] {
				content := extractText(msg["content"])
				claudeMessages = append(claudeMessages, map[string]any{
					"role": "user",
					"content": []any{
						map[string]any{
							"type": "text",
							"text": fmt.Sprintf("[Tool Result for %s]: %s", toolCallID, content),
						},
					},
				})
				continue
			}
			// Tool results become user messages with tool_result content (supports text + image_url blocks)
			toolBlock := map[string]any{
				"type":        "tool_result",
				"tool_use_id": msg["tool_call_id"],
				"content":     convertToolResultContent(msg["content"]),
			}
			if isError, ok := msg["is_error"].(bool); ok && isError {
				toolBlock["is_error"] = true
			}
			if cc, ok := msg["cache_control"]; ok {
				toolBlock["cache_control"] = cc
			}
			// Merge consecutive tool_result blocks into the preceding user message to ensure strict user/assistant alternation
			merged := false
			if len(claudeMessages) > 0 {
				lastIdx := len(claudeMessages) - 1
				if lastMsg, ok := claudeMessages[lastIdx].(map[string]any); ok && lastMsg["role"] == "user" {
					if contentArr, ok := lastMsg["content"].([]any); ok && len(contentArr) > 0 {
						if firstBlock, ok := contentArr[0].(map[string]any); ok && firstBlock["type"] == "tool_result" {
							lastMsg["content"] = append(contentArr, toolBlock)
							merged = true
						}
					}
				}
			}
			if !merged {
				toolResult := map[string]any{
					"role":    "user",
					"content": []any{toolBlock},
				}
				claudeMessages = append(claudeMessages, toolResult)
			}
		}
	}
	if len(systemParts) > 0 {
		result["system"] = strings.Join(systemParts, "\n")
	}
	if len(claudeMessages) > 0 {
		result["messages"] = claudeMessages
	}

	// Support reasoning_effort & thinking conversion
	if effort, ok := body["reasoning_effort"].(string); ok && effort != "" {
		ApplyClaudeThinkingEffort(result, model, effort)
	} else if thinking, ok := body["thinking"].(map[string]any); ok {
		result["thinking"] = thinking
	}

	thinkingEnabled := enforceClaudeThinkingConstraints(result)

	// Convert tools
	if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
		var claudeTools []any
		for _, t := range tools {
			tool, ok := t.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := tool["function"].(map[string]any)
			if !ok {
				continue
			}
			inputSchema, _ := fn["parameters"].(map[string]any)
			if inputSchema == nil {
				inputSchema = map[string]any{"type": "object", "properties": map[string]any{}}
			} else {
				inputSchema = NormalizeClaudeToolSchema(inputSchema)
			}
			claudeTool := map[string]any{
				"name":         fn["name"],
				"description":  fn["description"],
				"input_schema": inputSchema,
			}
			if cc, ok := tool["cache_control"]; ok {
				claudeTool["cache_control"] = cc
			} else if cc, ok := fn["cache_control"]; ok {
				claudeTool["cache_control"] = cc
			}
			claudeTools = append(claudeTools, claudeTool)
		}
		if len(claudeTools) > 0 {
			result["tools"] = claudeTools
		}
	}

	// Tool choice (Anthropic rejects forced tool_choice any/tool while thinking is active)
	if tc, ok := body["tool_choice"]; ok {
		converted := convertToolChoiceToClaude(tc)
		if thinkingEnabled {
			if tcType, _ := converted["type"].(string); tcType == "any" || tcType == "tool" {
				converted = map[string]any{"type": "auto"}
			}
		}
		result["tool_choice"] = converted
	}

	// Cap cache_control markers at 4 to comply with Anthropic strict budget
	trimClaudeCacheControl(result)
	SanitizeClaude56Request(result, model)

	return result, nil
}

// ApplyClaudeThinkingEffort translates a normalized reasoning_effort string onto an
// Anthropic Messages request body and enforces Claude's thinking parameter constraints.
func ApplyClaudeThinkingEffort(body map[string]any, model, effort string) {
	if body == nil {
		return
	}
	effortLower := strings.ToLower(strings.TrimSpace(effort))
	if effortLower == "" {
		return
	}
	if effortLower == "none" || effortLower == "off" {
		delete(body, "thinking")
		delete(body, "effort")
		if oc, ok := body["output_config"].(map[string]any); ok {
			delete(oc, "effort")
			if len(oc) == 0 {
				delete(body, "output_config")
			}
		}
		return
	}
	if effortLower == "adaptive" || isClaudeAdaptiveThinkingModel(model) {
		// Claude 5.x uses adaptive thinking; legacy manual budget_tokens causes upstream
		// 400.
		body["thinking"] = map[string]any{
			"type": "adaptive",
		}
		if effortLower != "adaptive" {
			switch effortLower {
			case "minimal", "low", "medium", "high", "max", "xhigh":
				if effortLower == "minimal" {
					effortLower = "low"
				} else if effortLower == "max" {
					effortLower = "xhigh"
				}
				body["effort"] = effortLower
				if oc, ok := body["output_config"].(map[string]any); ok {
					oc["effort"] = effortLower
				} else {
					body["output_config"] = map[string]any{"effort": effortLower}
				}
			}
		}
	} else {
		var budget int
		switch effortLower {
		case "minimal":
			budget = 1024
		case "low":
			budget = 2048
		case "medium":
			budget = 8192
		case "high":
			budget = 16384
		case "max", "xhigh":
			budget = 32768
		}
		if budget > 0 {
			body["thinking"] = map[string]any{
				"type":          "enabled",
				"budget_tokens": budget,
			}
		}
	}
	enforceClaudeThinkingConstraints(body)
}

func enforceClaudeThinkingConstraints(body map[string]any) bool {
	thinkingMap, ok := body["thinking"].(map[string]any)
	if !ok {
		return false
	}
	if tType, _ := thinkingMap["type"].(string); tType == "disabled" {
		return false
	}
	delete(body, "temperature")
	delete(body, "top_p")
	if budget := anyToInt(thinkingMap["budget_tokens"]); budget > 0 {
		if maxTokens := anyToInt(body["max_tokens"]); maxTokens <= budget {
			body["max_tokens"] = budget + 4096
		}
	}
	if tc, ok := body["tool_choice"].(map[string]any); ok {
		if tcType, _ := tc["type"].(string); tcType == "any" || tcType == "tool" {
			body["tool_choice"] = map[string]any{"type": "auto"}
		}
	}
	return true
}

// isClaudeAdaptiveThinkingModel reports whether model is a Claude 5.x model using adaptive thinking.
func isClaudeAdaptiveThinkingModel(model string) bool {
	m := strings.ToLower(model)
	if slash := strings.LastIndex(m, "/"); slash >= 0 {
		m = m[slash+1:]
	}
	if !strings.HasPrefix(m, "claude-") {
		return false
	}
	rest := strings.TrimPrefix(m, "claude-")
	parts := strings.Split(rest, "-")
	if len(parts) == 0 || parts[0] == "" {
		return false
	}
	// Format A: claude-<major>-... (e.g. claude-5-sonnet, claude-3-5-sonnet, claude-5.5-haiku)
	if parts[0][0] >= '0' && parts[0][0] <= '9' {
		return strings.HasPrefix(parts[0], "5")
	}
	// Format B: claude-<family>-<major>... (e.g. claude-opus-5, claude-sonnet-5, claude-haiku-5-5)
	if len(parts) > 1 && len(parts[1]) > 0 && parts[1][0] >= '0' && parts[1][0] <= '9' {
		return strings.HasPrefix(parts[1], "5")
	}
	return false
}

// CountClaudeCacheControl counts the total number of cache_control markers across system, tools and messages.
func CountClaudeCacheControl(result map[string]any) int {
	if result == nil {
		return 0
	}
	count := 0
	if sys, ok := result["system"].([]any); ok {
		for _, s := range sys {
			if sm, ok := s.(map[string]any); ok {
				if _, ok := sm["cache_control"]; ok {
					count++
				}
			}
		}
	}
	if tools, ok := result["tools"].([]any); ok {
		for _, t := range tools {
			if tm, ok := t.(map[string]any); ok {
				if _, ok := tm["cache_control"]; ok {
					count++
				}
			}
		}
	}
	if msgs, ok := result["messages"].([]any); ok {
		for _, m := range msgs {
			if mm, ok := m.(map[string]any); ok {
				if content, ok := mm["content"].([]any); ok {
					for _, b := range content {
						if bm, ok := b.(map[string]any); ok {
							if _, ok := bm["cache_control"]; ok {
								count++
							}
						}
					}
				}
			}
		}
	}
	return count
}

// AutoInjectClaudeCacheControl injects up to 3 ephemeral cache_control breakpoints when
// enabled:
//  1. system prompt (if >= 1000 characters);
//  2. last tool definition (caches system + entire tool catalog);
//  3. second-to-last user turn (caches the conversation prefix).
//
// Explicit existing markers are preserved and capped at Anthropic's hard limit of 4.
func AutoInjectClaudeCacheControl(result map[string]any, enabled bool) {
	if !enabled || result == nil {
		return
	}

	count := CountClaudeCacheControl(result)
	if count >= 4 {
		return
	}

	ephemeral := map[string]any{"type": "ephemeral"}

	// 1. System prompt: if string >= 1000 chars, convert to block array with
	//    cache_control
	if sysStr, ok := result["system"].(string); ok && len(sysStr) >= 1000 && count < 4 {
		result["system"] = []any{
			map[string]any{
				"type":          "text",
				"text":          sysStr,
				"cache_control": ephemeral,
			},
		}
		count++
	} else if sysArr, ok := result["system"].([]any); ok && len(sysArr) > 0 && count < 4 {
		lastIdx := len(sysArr) - 1
		if lastBlock, ok := sysArr[lastIdx].(map[string]any); ok {
			if _, hasCC := lastBlock["cache_control"]; !hasCC {
				lastBlock["cache_control"] = ephemeral
				count++
			}
		}
	}

	// 2. Tools: inject on the last tool definition to cache all tools together
	if tools, ok := result["tools"].([]any); ok && len(tools) > 0 && count < 4 {
		lastIdx := len(tools) - 1
		if lastTool, ok := tools[lastIdx].(map[string]any); ok {
			if _, hasCC := lastTool["cache_control"]; !hasCC {
				lastTool["cache_control"] = ephemeral
				count++
			}
		}
	}

	// 3. Messages: find second-to-last user turn to cache conversation prefix
	if msgs, ok := result["messages"].([]any); ok && count < 4 {
		var userIndices []int
		for i, m := range msgs {
			if mm, ok := m.(map[string]any); ok {
				if role, _ := mm["role"].(string); role == "user" {
					userIndices = append(userIndices, i)
				}
			}
		}
		if len(userIndices) >= 2 {
			targetIdx := userIndices[len(userIndices)-2]
			targetMsg := msgs[targetIdx].(map[string]any)
			if contentStr, ok := targetMsg["content"].(string); ok {
				targetMsg["content"] = []any{
					map[string]any{
						"type":          "text",
						"text":          contentStr,
						"cache_control": ephemeral,
					},
				}
				count++
			} else if contentArr, ok := targetMsg["content"].([]any); ok && len(contentArr) > 0 {
				lastBIdx := len(contentArr) - 1
				if lastBlock, ok := contentArr[lastBIdx].(map[string]any); ok {
					if _, hasCC := lastBlock["cache_control"]; !hasCC {
						lastBlock["cache_control"] = ephemeral
						count++
					}
				}
			}
		}
	}

	// Always strictly enforce Anthropic's hard cap of 4
	trimClaudeCacheControl(result)
}

// trimClaudeCacheControl ensures the request does not exceed Anthropic's hard limit of 4 cache_control blocks.
func trimClaudeCacheControl(result map[string]any) {
	const maxMarkers = 4
	count := 0

	// 1. Check tools
	if tools, ok := result["tools"].([]any); ok {
		for _, t := range tools {
			if tm, ok := t.(map[string]any); ok {
				if _, hasCC := tm["cache_control"]; hasCC {
					count++
					if count > maxMarkers {
						delete(tm, "cache_control")
					}
				}
			}
		}
	}

	// 2. Check messages
	if msgs, ok := result["messages"].([]any); ok {
		for _, m := range msgs {
			if mm, ok := m.(map[string]any); ok {
				if content, ok := mm["content"].([]any); ok {
					for _, b := range content {
						if bm, ok := b.(map[string]any); ok {
							if _, hasCC := bm["cache_control"]; hasCC {
								count++
								if count > maxMarkers {
									delete(bm, "cache_control")
								}
							}
						}
					}
				}
			}
		}
	}

	// 3. Check system
	if sys, ok := result["system"].([]any); ok {
		for _, s := range sys {
			if sm, ok := s.(map[string]any); ok {
				if _, hasCC := sm["cache_control"]; hasCC {
					count++
					if count > maxMarkers {
						delete(sm, "cache_control")
					}
				}
			}
		}
	}
}

func convertMessageToClaude(msg map[string]any) map[string]any {
	role, _ := msg["role"].(string)
	claudeRole := role
	if role == "tool" {
		claudeRole = "user"
	}

	content := msg["content"]
	var blocks []any

	// Handle string content
	var parts []any
	if text, ok := content.(string); ok && text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	} else if singleMap, ok := content.(map[string]any); ok {
		parts = []any{singleMap}
	} else if arr, ok := content.([]any); ok {
		parts = arr
	}

	for _, part := range parts {
		p, ok := part.(map[string]any)
		if !ok {
			continue
		}
		pType, _ := p["type"].(string)
		switch pType {
		case "text":
			textBlock := map[string]any{"type": "text", "text": p["text"]}
			if cc, ok := p["cache_control"]; ok {
				textBlock["cache_control"] = cc
			}
			blocks = append(blocks, textBlock)
		case "image_url":
			if imgURL, ok := p["image_url"].(map[string]any); ok {
				url, _ := imgURL["url"].(string)
				var imgBlock map[string]any
				if strings.HasPrefix(url, "data:") {
					mediaType, data := parseDataURI(url)
					imgBlock = map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "base64", "media_type": mediaType, "data": data},
					}
				} else {
					imgBlock = map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "url", "url": url},
					}
				}
				if cc, ok := p["cache_control"]; ok {
					imgBlock["cache_control"] = cc
				}
				blocks = append(blocks, imgBlock)
			}
		case "image":
			// Direct Anthropic image block passthrough
			blocks = append(blocks, p)
		}
	}

	// Handle tool_calls in assistant messages
	if toolCalls, ok := msg["tool_calls"].([]any); ok {
		for _, tc := range toolCalls {
			tcMap, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := tcMap["function"].(map[string]any)
			if !ok {
				continue
			}
			input := map[string]any{}
			if args, ok := fn["arguments"].(string); ok && strings.TrimSpace(args) != "" {
				var parsed map[string]any
				if err := UnmarshalJSONPreserveNumbers([]byte(args), &parsed); err == nil && parsed != nil {
					input = parsed
				}
			} else if argsMap, ok := fn["arguments"].(map[string]any); ok && argsMap != nil {
				input = argsMap
			}
			blocks = append(blocks, map[string]any{
				"type":  "tool_use",
				"id":    tcMap["id"],
				"name":  fn["name"],
				"input": input,
			})
		}
	}

	if len(blocks) == 0 {
		return nil
	}

	return map[string]any{
		"role":    claudeRole,
		"content": blocks,
	}
}

// convertToolResultContent converts OpenAI tool result content into Claude format.
// Strings pass through; text and image_url blocks become Claude text or image blocks.
func convertToolResultContent(content any) any {
	if content == nil {
		return ""
	}
	if str, ok := content.(string); ok {
		return str
	}
	arr, ok := content.([]any)
	if !ok {
		return extractText(content)
	}

	var blocks []map[string]any
	for _, item := range arr {
		p, ok := item.(map[string]any)
		if !ok {
			continue
		}
		pType, _ := p["type"].(string)
		switch pType {
		case "text":
			if t, ok := p["text"].(string); ok && t != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": t})
			}
		case "image_url":
			if imgURL, ok := p["image_url"].(map[string]any); ok {
				url, _ := imgURL["url"].(string)
				if strings.HasPrefix(url, "data:") {
					mediaType, data := parseDataURI(url)
					blocks = append(blocks, map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "base64", "media_type": mediaType, "data": data},
					})
				} else if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
					blocks = append(blocks, map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "url", "url": url},
					})
				}
			}
		case "image":
			if source, ok := p["source"].(map[string]any); ok {
				blocks = append(blocks, map[string]any{
					"type":   "image",
					"source": source,
				})
			}
		}
	}
	if len(blocks) == 0 {
		return extractText(content)
	}
	return blocks
}

func convertToolChoiceToClaude(tc any) map[string]any {
	switch v := tc.(type) {
	case string:
		switch v {
		case "auto":
			return map[string]any{"type": "auto"}
		case "none":
			return map[string]any{"type": "none"}
		case "required":
			return map[string]any{"type": "any"}
		default:
			return map[string]any{"type": "auto"}
		}
	case map[string]any:
		if fn, ok := v["function"].(map[string]any); ok {
			return map[string]any{"type": "tool", "name": fn["name"]}
		}
		if t, ok := v["type"].(string); ok {
			switch t {
			case "auto", "any", "tool", "none":
				return v
			}
		}
		return map[string]any{"type": "auto"}
	default:
		return map[string]any{"type": "auto"}
	}
}

// --- OpenAI → Gemini ---

func openAIToGemini(model string, body map[string]any, stream bool) (map[string]any, error) {
	result := map[string]any{
		"contents": []any{},
	}

	genConfig := map[string]any{}
	// Gemini 4 rejects external sampling params (temperature/topP) with 400
	// INVALID_ARGUMENT.
	isGem4 := isGemini4Model(model)
	if !isGem4 {
		if temp, ok := body["temperature"]; ok {
			genConfig["temperature"] = temp
		}
		if topP, ok := body["top_p"]; ok {
			genConfig["topP"] = topP
		}
	}
	if mt := getMaxTokens(body); mt > 0 {
		genConfig["maxOutputTokens"] = mt
	}
	if stopRaw, ok := body["stop"]; ok {
		switch s := stopRaw.(type) {
		case string:
			if s != "" {
				genConfig["stopSequences"] = []string{s}
			}
		case []string:
			if len(s) > 0 {
				genConfig["stopSequences"] = s
			}
		case []any:
			if len(s) > 0 {
				genConfig["stopSequences"] = s
			}
		}
	}
	// Support reasoning_effort & thinking config for Gemini
	if effort, ok := body["reasoning_effort"].(string); ok && effort != "" {
		if tc := BuildGeminiThinkingConfig(model, effort); tc != nil {
			genConfig["thinkingConfig"] = tc
		}
	} else if tc, ok := body["thinking_config"].(map[string]any); ok {
		genConfig["thinkingConfig"] = tc
	} else if tc, ok := body["thinkingConfig"].(map[string]any); ok {
		genConfig["thinkingConfig"] = tc
	}
	if tc, ok := genConfig["thinkingConfig"].(map[string]any); ok {
		budget := anyToInt(tc["thinkingBudget"])
		if budget == 0 {
			if lvl, ok := tc["thinkingLevel"].(string); ok {
				switch strings.ToUpper(strings.TrimSpace(lvl)) {
				case "MINIMAL":
					budget = 1024
				case "LOW":
					budget = 2048
				case "MEDIUM":
					budget = 8192
				case "HIGH":
					budget = 16384
				case "XHIGH":
					budget = 32768
				}
			}
		}
		if budget > 0 {
			if anyToInt(genConfig["maxOutputTokens"]) <= budget {
				genConfig["maxOutputTokens"] = budget + 4096
			}
		}
	}

	if len(genConfig) > 0 {
		result["generationConfig"] = genConfig
	}

	messages, _ := body["messages"].([]any)
	var contents []any
	var systemParts []any
	toolCallNames := make(map[string]string)

	for _, msgRaw := range messages {
		msg, ok := msgRaw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)

		switch role {
		case "system", "developer":
			text := extractText(msg["content"])
			if text != "" {
				systemParts = append(systemParts, map[string]any{"text": text})
			}
		case "user":
			parts := convertContentToGeminiParts(msg["content"])
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "user", "parts": parts})
			}
		case "assistant":
			parts := convertContentToGeminiParts(msg["content"])
			// Handle tool calls
			if toolCalls, ok := msg["tool_calls"].([]any); ok {
				for _, tc := range toolCalls {
					tcMap, ok := tc.(map[string]any)
					if !ok {
						continue
					}
					fn, ok := tcMap["function"].(map[string]any)
					if !ok {
						continue
					}
					var args any
					if argsStr, ok := fn["arguments"].(string); ok {
						json.Unmarshal([]byte(argsStr), &args)
					}
					tcID, _ := tcMap["id"].(string)
					fnName, _ := fn["name"].(string)
					if tcID != "" && fnName != "" {
						toolCallNames[tcID] = fnName
					}
					fc := map[string]any{
						"name": fnName,
						"args": args,
					}
					if tcID != "" {
						fc["id"] = tcID
					}
					parts = append(parts, map[string]any{
						"functionCall": fc,
					})
				}
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "model", "parts": parts})
			}
		case "tool":
			toolCallID, _ := msg["tool_call_id"].(string)
			fnName := toolCallNames[toolCallID]
			if fnName == "" {
				if n, ok := msg["name"].(string); ok && n != "" {
					fnName = n
				} else {
					fnName = toolCallID
				}
			}
			content := extractText(msg["content"])
			var resp any
			if err := json.Unmarshal([]byte(content), &resp); err != nil || resp == nil {
				resp = map[string]any{"result": content}
			}
			respMap, ok := resp.(map[string]any)
			if !ok {
				respMap = map[string]any{"result": resp}
			}
			fnResp := map[string]any{
				"name":     fnName,
				"response": respMap,
			}
			if toolCallID != "" {
				fnResp["id"] = toolCallID
			}
			contents = append(contents, map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{
						"functionResponse": fnResp,
					},
				},
			})
		}
	}

	result["contents"] = normalizeGeminiContents(contents, model)
	if len(systemParts) > 0 {
		result["systemInstruction"] = map[string]any{"parts": systemParts}
	}

	// Convert tools (sanitize schemas for Gemini compatibility)
	if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
		var declarations []any
		for _, t := range tools {
			tool, ok := t.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := tool["function"].(map[string]any)
			if !ok {
				continue
			}
			params, _ := fn["parameters"].(map[string]any)
			if params != nil {
				params = cleanJSONSchemaForGemini(params)
			}
			declarations = append(declarations, map[string]any{
				"name":        fn["name"],
				"description": fn["description"],
				"parameters":  params,
			})
		}
		if len(declarations) > 0 {
			result["tools"] = []any{map[string]any{"functionDeclarations": declarations}}
		}
	}

	if tc, ok := body["tool_choice"]; ok {
		if toolCfg := ConvertToolChoiceToGemini(tc); toolCfg != nil {
			result["toolConfig"] = toolCfg
		}
	}

	return result, nil
}

// ConvertToolChoiceToGemini converts an OpenAI tool_choice value into a Gemini toolConfig map.
func ConvertToolChoiceToGemini(tc any) map[string]any {
	var fcc map[string]any
	switch v := tc.(type) {
	case string:
		switch strings.ToLower(v) {
		case "auto":
			fcc = map[string]any{"mode": "AUTO"}
		case "none":
			fcc = map[string]any{"mode": "NONE"}
		case "required":
			fcc = map[string]any{"mode": "ANY"}
		}
	case map[string]any:
		if fn, ok := v["function"].(map[string]any); ok {
			if name, _ := fn["name"].(string); name != "" {
				fcc = map[string]any{
					"mode":                 "ANY",
					"allowedFunctionNames": []string{name},
				}
			}
		} else if t, _ := v["type"].(string); t != "" {
			switch strings.ToLower(t) {
			case "auto":
				fcc = map[string]any{"mode": "AUTO"}
			case "none":
				fcc = map[string]any{"mode": "NONE"}
			case "required", "any":
				fcc = map[string]any{"mode": "ANY"}
			}
		}
	}
	if fcc == nil {
		return nil
	}
	return map[string]any{"functionCallingConfig": fcc}
}

func convertContentToGeminiParts(content any) []any {
	var parts []any
	var rawParts []any
	switch c := content.(type) {
	case string:
		if c != "" {
			return []any{map[string]any{"text": c}}
		}
		return parts
	case map[string]any:
		rawParts = []any{c}
	case []any:
		rawParts = c
	}

	for _, part := range rawParts {
		p, ok := part.(map[string]any)
		if !ok {
			continue
		}
		switch p["type"] {
		case "text", "input_text":
			parts = append(parts, map[string]any{"text": p["text"]})
		case "image_url":
			if imgURL, ok := p["image_url"].(map[string]any); ok {
				url, _ := imgURL["url"].(string)
				if strings.HasPrefix(url, "data:") {
					mediaType, data := parseDataURI(url)
					parts = append(parts, map[string]any{
						"inlineData": map[string]any{"mimeType": mediaType, "data": data},
					})
				}
			}
		case "input_audio":
			if audio, ok := p["input_audio"].(map[string]any); ok {
				data, _ := audio["data"].(string)
				format, _ := audio["format"].(string)
				if format == "" {
					format = "wav"
				}
				mime := "audio/" + format
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{"mimeType": mime, "data": data},
				})
			}
		}
	}
	return parts
}

// normalizeGeminiContents ensures Gemini multi-turn conversation rules:
//  1. Alternating turns: merges adjacent same-role messages ("user" + "user",
//     "model" + "model").
//  2. Initial turn: ensures conversation starts with role "user" (prepends
//     placeholder if starting with "model").
//  3. Drops turns with empty parts.
func normalizeGeminiContents(contents []any, targetModel ...string) []any {
	isGem4 := len(targetModel) > 0 && isGemini4Model(targetModel[0])
	var out []any
	for _, c := range contents {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		role, _ := cm["role"].(string)
		if role == "" {
			continue
		}
		rawParts, _ := cm["parts"].([]any)
		var validParts []any
		for _, p := range rawParts {
			if pm, ok := p.(map[string]any); ok && len(pm) > 0 {
				validParts = append(validParts, pm)
			}
		}
		if len(validParts) == 0 {
			continue
		}

		if len(out) > 0 {
			last := out[len(out)-1].(map[string]any)
			if last["role"] == role {
				lastParts, _ := last["parts"].([]any)
				lastParts = append(lastParts, validParts...)
				if role == "user" {
					if prev := precedingModelParts(out); len(prev) > 0 {
						lastParts = ReorderFunctionResponsesToCallOrder(prev, lastParts)
					}
					if isGem4 {
						lastParts = moveFunctionResponsesLastInAny(lastParts)
					}
				}
				last["parts"] = lastParts
				continue
			}
		}

		if role == "user" {
			if prev := precedingModelParts(out); len(prev) > 0 {
				validParts = ReorderFunctionResponsesToCallOrder(prev, validParts)
			}
			if isGem4 {
				validParts = moveFunctionResponsesLastInAny(validParts)
			}
		}
		out = append(out, map[string]any{
			"role":  role,
			"parts": validParts,
		})
	}

	if len(out) > 0 {
		first := out[0].(map[string]any)
		if first["role"] != "user" {
			placeholder := map[string]any{
				"role":  "user",
				"parts": []any{map[string]any{"text": "..."}},
			}
			out = append([]any{placeholder}, out...)
		}
	}
	return out
}

// BuildGeminiThinkingConfig maps a normalized reasoning effort string to a Gemini
// thinkingConfig object. Gemini 4.x / Helium models reject thinkingBudget with HTTP 400
// and require thinkingLevel; earlier Gemini models use thinkingBudget.
func BuildGeminiThinkingConfig(model, effort string) map[string]any {
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "" {
		return nil
	}
	if isGeminiThinkingLevelModel(model) {
		switch e {
		case "minimal":
			// Only gemini-helium accepts MINIMAL; gemini-4-neon / gemini-4-hydrogen reject MINIMAL with 400.
			if isGeminiHeliumModel(model) {
				return map[string]any{"thinkingLevel": "MINIMAL", "includeThoughts": true}
			}
			return map[string]any{"thinkingLevel": "LOW", "includeThoughts": true}
		case "low":
			return map[string]any{"thinkingLevel": "LOW", "includeThoughts": true}
		case "medium", "adaptive":
			return map[string]any{"thinkingLevel": "MEDIUM", "includeThoughts": true}
		case "high":
			return map[string]any{"thinkingLevel": "HIGH", "includeThoughts": true}
		case "max", "xhigh":
			return map[string]any{"thinkingLevel": "XHIGH", "includeThoughts": true}
		case "none", "off":
			return nil
		default:
			return nil
		}
	}
	switch e {
	case "minimal":
		return map[string]any{"thinkingBudget": 1024, "includeThoughts": true}
	case "low":
		return map[string]any{"thinkingBudget": 2048, "includeThoughts": true}
	case "medium":
		return map[string]any{"thinkingBudget": 8192, "includeThoughts": true}
	case "high":
		return map[string]any{"thinkingBudget": 16384, "includeThoughts": true}
	case "max", "xhigh":
		return map[string]any{"thinkingBudget": 32768, "includeThoughts": true}
	case "adaptive":
		return map[string]any{"thinkingBudget": -1, "includeThoughts": true}
	case "none", "off":
		return map[string]any{"thinkingBudget": 0}
	default:
		return nil
	}
}

func isGeminiThinkingLevelModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return isGemini4Model(m) || isGeminiHeliumModel(m)
}

func isGeminiHeliumModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "gemini-helium")
}

func isGemini4Model(model string) bool {
	m := strings.ToLower(model)
	if slash := strings.LastIndex(m, "/"); slash >= 0 {
		m = m[slash+1:]
	}
	return strings.HasPrefix(m, "gemini-4") || strings.Contains(m, "/gemini-4")
}

// SanitizeClaude56Request adapts Anthropic Messages request payloads for Claude 5.6
// (claude-opus-5-6 / claude-sonnet-5-6) breaking constraints:
//  1. thinking.type "between_tools" returns 400 on Claude 5.6 -> convert to "adaptive".
//  2. Nonstandard "nullable: true" in tool input_schema returns 400 -> normalize to type union.
func SanitizeClaude56Request(body map[string]any, model string) {
	if body == nil {
		return
	}
	m := strings.ToLower(strings.TrimSpace(model))
	is56 := strings.Contains(m, "opus-5-6") || strings.Contains(m, "opus-5.6") ||
		strings.Contains(m, "sonnet-5-6") || strings.Contains(m, "sonnet-5.6")
	if !is56 {
		return
	}
	if th, ok := body["thinking"].(map[string]any); ok {
		if t, _ := th["type"].(string); strings.EqualFold(strings.TrimSpace(t), "between_tools") {
			th["type"] = "adaptive"
			// Adaptive thinking on Claude 5.6 rejects budget_tokens with HTTP 400.
			delete(th, "budget_tokens")
		}
	}
	if tools, ok := body["tools"].([]any); ok {
		for _, raw := range tools {
			if tm, ok := raw.(map[string]any); ok {
				if schema, ok := tm["input_schema"].(map[string]any); ok {
					NormalizeClaudeToolSchema(schema)
				}
			}
		}
	}
	if oc, ok := body["output_config"].(map[string]any); ok {
		if format, ok := oc["format"].(map[string]any); ok {
			if schema, ok := format["schema"].(map[string]any); ok {
				sanitizeClaudeSchemaNullable(schema, 0)
			}
		}
	}
}

func moveFunctionResponsesLastInAny(parts []any) []any {
	var nonFR []any
	var fr []any
	for _, p := range parts {
		if pm, ok := p.(map[string]any); ok {
			if _, hasFR := pm["functionResponse"]; hasFR {
				fr = append(fr, p)
				continue
			}
		}
		nonFR = append(nonFR, p)
	}
	if len(fr) == 0 {
		return parts
	}
	return append(nonFR, fr...)
}

// ReorderFunctionResponsesToCallOrder aligns a user turn's functionResponse parts with
// the functionCall order of the preceding model turn: endpoints that pair by position
// (older Gemini / Vertex) would cross-bind same-name parallel results returned in
// completion order. Matching is by id first, then name FIFO for id-less parts; unmatched
// responses keep their relative order at the end, non-response parts keep their position.
func ReorderFunctionResponsesToCallOrder(callParts, responseParts []any) []any {
	type callRef struct{ id, name string }
	var calls []callRef
	for _, p := range callParts {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		fc, ok := pm["functionCall"].(map[string]any)
		if !ok {
			continue
		}
		id, _ := fc["id"].(string)
		name, _ := fc["name"].(string)
		calls = append(calls, callRef{id: id, name: name})
	}
	if len(calls) == 0 {
		return responseParts
	}

	var frs, others []any
	for _, p := range responseParts {
		pm, ok := p.(map[string]any)
		if ok {
			if _, hasFR := pm["functionResponse"]; hasFR {
				frs = append(frs, p)
				continue
			}
		}
		others = append(others, p)
	}
	if len(frs) == 0 {
		return responseParts
	}

	used := make([]bool, len(frs))
	var ordered []any
	take := func(idx int) {
		used[idx] = true
		ordered = append(ordered, frs[idx])
	}
	for _, c := range calls {
		matched := -1
		if c.id != "" {
			for i, p := range frs {
				if used[i] {
					continue
				}
				fr, _ := p.(map[string]any)["functionResponse"].(map[string]any)
				if id, _ := fr["id"].(string); id == c.id {
					matched = i
					break
				}
			}
		}
		if matched < 0 && c.name != "" {
			for i, p := range frs {
				if used[i] {
					continue
				}
				fr, _ := p.(map[string]any)["functionResponse"].(map[string]any)
				if name, _ := fr["name"].(string); name == c.name {
					matched = i
					break
				}
			}
		}
		if matched >= 0 {
			take(matched)
		}
	}
	for i, p := range frs {
		if !used[i] {
			ordered = append(ordered, p)
		}
	}
	return append(others, ordered...)
}

// precedingModelParts returns the parts of the nearest preceding model turn,
// used to align a user turn's functionResponse order with its functionCall order.
func precedingModelParts(out []any) []any {
	for i := len(out) - 1; i >= 0; i-- {
		cm, ok := out[i].(map[string]any)
		if !ok {
			continue
		}
		if cm["role"] == "model" {
			parts, _ := cm["parts"].([]any)
			return parts
		}
	}
	return nil
}

// --- Claude → OpenAI response ---

func claudeToOpenAI(data []byte, model string) ([]byte, error) {
	var claudeResp map[string]any
	if err := json.Unmarshal(data, &claudeResp); err != nil {
		return data, nil
	}

	// Build OpenAI response
	openAIResp := map[string]any{
		"id":      claudeResp["id"],
		"object":  "chat.completion",
		"model":   model,
		"choices": []any{},
	}

	// Convert content blocks to message
	var content strings.Builder
	var reasoning strings.Builder
	var toolCalls []any
	if contentBlocks, ok := claudeResp["content"].([]any); ok {
		for _, block := range contentBlocks {
			b, ok := block.(map[string]any)
			if !ok {
				continue
			}
			switch b["type"] {
			case "text":
				if text, ok := b["text"].(string); ok {
					content.WriteString(text)
				}
			case "thinking":
				if th, ok := b["thinking"].(string); ok {
					reasoning.WriteString(th)
				}
			case "tool_use":
				var argsStr string
				if b["input"] == nil {
					argsStr = "{}"
				} else if s, ok := b["input"].(string); ok {
					argsStr = s
					if argsStr == "" {
						argsStr = "{}"
					}
				} else {
					args, _ := json.Marshal(b["input"])
					argsStr = string(args)
				}
				toolCalls = append(toolCalls, map[string]any{
					"id":   b["id"],
					"type": "function",
					"function": map[string]any{
						"name":      b["name"],
						"arguments": argsStr,
					},
				})
			}
		}
	}

	message := map[string]any{
		"role":    "assistant",
		"content": content.String(),
	}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}

	finishReason := "stop"
	if stopReason, ok := claudeResp["stop_reason"].(string); ok {
		finishReason = claudeStopToOpenAI(stopReason)
		if stopReason == "refusal" && content.Len() == 0 {
			if stopDetails, ok := claudeResp["stop_details"].(map[string]any); ok {
				if exp, ok := stopDetails["explanation"].(string); ok && exp != "" {
					message["content"] = exp
				}
			}
		}
	}
	openAIResp["choices"] = []any{
		map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		},
	}

	// Claude's input_tokens excludes cached tokens; fold the cache counters in (same
	// accounting as usage.ExtractFromClaude) and expose them via prompt_tokens_details.
	if usage, ok := claudeResp["usage"].(map[string]any); ok {
		openAIResp["usage"] = claudeUsageToOpenAI(usage)
	}

	return MarshalJSONNoEscape(openAIResp)
}

// --- Gemini → OpenAI response ---

func geminiToOpenAI(data []byte, model string) ([]byte, error) {
	var geminiResp map[string]any
	if err := json.Unmarshal(data, &geminiResp); err != nil {
		return data, nil
	}

	openAIResp := map[string]any{
		"id":      fmt.Sprintf("chatcmpl-%s", model),
		"object":  "chat.completion",
		"model":   model,
		"choices": []any{},
	}

	var content strings.Builder
	var reasoning strings.Builder
	var toolCalls []any

	if candidates, ok := geminiResp["candidates"].([]any); ok && len(candidates) > 0 {
		if candidate, ok := candidates[0].(map[string]any); ok {
			if contentParts, ok := candidate["content"].(map[string]any); ok {
				if parts, ok := contentParts["parts"].([]any); ok {
					for _, part := range parts {
						p, ok := part.(map[string]any)
						if !ok {
							continue
						}
						isThought, _ := p["thought"].(bool)
						if text, ok := p["text"].(string); ok {
							if isThought {
								reasoning.WriteString(text)
							} else {
								content.WriteString(text)
							}
						}
						if fc, ok := p["functionCall"].(map[string]any); ok {
							callID, _ := fc["id"].(string)
							if callID == "" {
								callID = "call_" + uuid.New().String()
							}
							argsStr := geminiFunctionArguments(fc["args"])
							if argsStr == "" {
								argsStr = "{}"
							}
							toolCalls = append(toolCalls, map[string]any{
								"id":   callID,
								"type": "function",
								"function": map[string]any{
									"name":      fc["name"],
									"arguments": argsStr,
								},
							})
						}
					}
				}
			}

			finishReason := "stop"
			if fr, ok := candidate["finishReason"].(string); ok {
				finishReason = geminiFinishToOpenAI(fr)
			}
			if finishReason == "stop" && len(toolCalls) > 0 {
				finishReason = "tool_calls"
			}

			message := map[string]any{
				"role":    "assistant",
				"content": content.String(),
			}
			if reasoning.Len() > 0 {
				message["reasoning_content"] = reasoning.String()
			}
			if len(toolCalls) > 0 {
				message["tool_calls"] = toolCalls
			}

			openAIResp["choices"] = []any{
				map[string]any{
					"index":         0,
					"message":       message,
					"finish_reason": finishReason,
				},
			}
		}
	}

	// Usage
	if usageMeta, ok := geminiResp["usageMetadata"].(map[string]any); ok {
		openAIResp["usage"] = geminiUsageToOpenAI(usageMeta)
	}

	return json.Marshal(openAIResp)
}

// --- Claude SSE → OpenAI SSE ---

func (t *SSETranslator) translateClaude(event map[string]any) ([]byte, bool, error) {
	model := t.model
	eventType, _ := event["type"].(string)
	usage, _ := event["usage"].(map[string]any)
	if eventType == "message_start" {
		if message, ok := event["message"].(map[string]any); ok {
			usage, _ = message["usage"].(map[string]any)
		}
	}
	for _, key := range []string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		if value, ok := usage[key]; ok && value != nil {
			t.claudeUsage[key] = value
		}
	}

	switch eventType {
	case "message_start":
		chunk := buildOpenAIChunk(model, map[string]any{"role": "assistant"}, "")
		if len(t.claudeUsage) > 0 {
			chunk["usage"] = claudeUsageToOpenAI(t.claudeUsage)
		}
		out, err := json.Marshal(chunk)
		return out, false, err
	case "content_block_delta":
		delta := map[string]any{}
		if d, ok := event["delta"].(map[string]any); ok {
			if d["type"] == "text_delta" {
				delta["content"] = d["text"]
			} else if d["type"] == "thinking_delta" {
				if thinking, ok := d["thinking"].(string); ok && thinking != "" {
					delta["reasoning_content"] = thinking
				}
			} else if d["type"] == "input_json_delta" {
				blockIdx := anyToInt(event["index"])
				tcIdx, exists := t.claudeToolIndices[blockIdx]
				if !exists {
					if t.claudeToolIndices == nil {
						t.claudeToolIndices = make(map[int]int)
					}
					tcIdx = t.nextToolIndex
					t.nextToolIndex++
					t.claudeToolIndices[blockIdx] = tcIdx
				}
				delta["tool_calls"] = []any{
					map[string]any{
						"index":    tcIdx,
						"function": map[string]any{"arguments": d["partial_json"]},
					},
				}
			}
		}
		if len(delta) == 0 {
			return nil, false, nil
		}
		chunk := buildOpenAIChunk(model, delta, "")
		out, _ := json.Marshal(chunk)
		return out, false, nil

	case "content_block_start":
		if cb, ok := event["content_block"].(map[string]any); ok {
			if cb["type"] == "tool_use" {
				// Map Anthropic's global content_block index to a dense 0-based OpenAI tool_calls index.
				blockIdx := anyToInt(event["index"])
				if t.claudeToolIndices == nil {
					t.claudeToolIndices = make(map[int]int)
				}
				tcIdx, exists := t.claudeToolIndices[blockIdx]
				if !exists {
					tcIdx = t.nextToolIndex
					t.nextToolIndex++
					t.claudeToolIndices[blockIdx] = tcIdx
				}
				callID, _ := cb["id"].(string)
				if callID == "" {
					callID = "call_" + uuid.New().String()[:12]
				}
				delta := map[string]any{
					"tool_calls": []any{
						map[string]any{
							"index": tcIdx,
							"id":    callID,
							"type":  "function",
							"function": map[string]any{
								"name":      cb["name"],
								"arguments": "",
							},
						},
					},
				}
				chunk := buildOpenAIChunk(model, delta, "")
				out, _ := json.Marshal(chunk)
				return out, false, nil
			}
		}
		return nil, false, nil

	case "message_delta":
		finishReason := ""
		refusalExplanation := ""
		if d, ok := event["delta"].(map[string]any); ok {
			if stopReason, ok := d["stop_reason"].(string); ok && stopReason != "" {
				finishReason = claudeStopToOpenAI(stopReason)
				if stopReason == "refusal" {
					if stopDetails, ok := d["stop_details"].(map[string]any); ok {
						if exp, ok := stopDetails["explanation"].(string); ok && exp != "" {
							refusalExplanation = exp
						}
					}
				}
			}
		}
		if finishReason == "" && len(usage) == 0 && refusalExplanation == "" {
			return nil, false, nil
		}
		delta := map[string]any{}
		if refusalExplanation != "" {
			delta["content"] = refusalExplanation
		}
		chunk := buildOpenAIChunk(model, delta, finishReason)
		if finishReason == "" {
			chunk["choices"] = []any{}
		}
		if len(t.claudeUsage) > 0 {
			chunk["usage"] = claudeUsageToOpenAI(t.claudeUsage)
		}
		out, err := json.Marshal(chunk)
		return out, false, err

	case "message_stop":
		return []byte("[DONE]"), true, nil

	default:
		return nil, false, nil
	}
}

// --- Gemini SSE → OpenAI SSE ---

func (t *SSETranslator) translateGemini(event map[string]any) ([]byte, bool, error) {
	delta := map[string]any{}
	finishReason := ""
	var text, reasoning strings.Builder
	var toolCalls []any

	if candidates, ok := event["candidates"].([]any); ok && len(candidates) > 0 {
		if candidate, ok := candidates[0].(map[string]any); ok {
			content, _ := candidate["content"].(map[string]any)
			parts, _ := content["parts"].([]any)
			for _, part := range parts {
				p, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if value, ok := p["text"].(string); ok {
					if thought, _ := p["thought"].(bool); thought {
						reasoning.WriteString(value)
					} else {
						text.WriteString(value)
					}
				}
				if fc, ok := p["functionCall"].(map[string]any); ok {
					callID, _ := fc["id"].(string)
					if callID == "" {
						callID = "call_" + uuid.New().String()
					}
					index, exists := t.geminiToolIndices[callID]
					if !exists {
						index = t.nextToolIndex
						t.nextToolIndex++
						t.geminiToolIndices[callID] = index
					}
					fn := map[string]any{}
					if args, ok := fc["args"]; ok {
						fn["arguments"] = geminiFunctionArguments(args)
					}
					call := map[string]any{"index": index, "function": fn}
					if !exists {
						call["id"] = callID
						call["type"] = "function"
						fn["name"] = fc["name"]
					}
					toolCalls = append(toolCalls, call)
				}
			}
			if fr, ok := candidate["finishReason"].(string); ok && fr != "" {
				finishReason = geminiFinishToOpenAI(fr)
				if fr == "STOP" && t.nextToolIndex > 0 {
					finishReason = "tool_calls"
				}
			}
		}
	}
	if text.Len() > 0 {
		delta["content"] = text.String()
	}
	if reasoning.Len() > 0 {
		delta["reasoning_content"] = reasoning.String()
	}
	if len(toolCalls) > 0 {
		delta["tool_calls"] = toolCalls
	}
	usage, hasUsage := event["usageMetadata"].(map[string]any)
	if len(delta) == 0 && finishReason == "" && !hasUsage {
		return nil, false, nil
	}

	chunk := buildOpenAIChunk(t.model, delta, finishReason)
	if len(delta) == 0 && finishReason == "" {
		chunk["choices"] = []any{}
	}
	if hasUsage {
		chunk["usage"] = geminiUsageToOpenAI(usage)
	}
	out, err := json.Marshal(chunk)
	return out, false, err
}

func geminiFunctionArguments(args any) string {
	if args == nil {
		return "{}"
	}
	if value, ok := args.(string); ok {
		return value
	}
	encoded, _ := json.Marshal(args)
	return string(encoded)
}

// --- Helpers ---

func buildOpenAIChunk(model string, delta map[string]any, finishReason string) map[string]any {
	choice := map[string]any{
		"index": 0,
		"delta": delta,
	}
	if finishReason != "" {
		choice["finish_reason"] = finishReason
	} else {
		choice["finish_reason"] = nil
	}
	return map[string]any{
		"id":      "chatcmpl-stream",
		"object":  "chat.completion.chunk",
		"model":   model,
		"choices": []any{choice},
	}
}

func extractText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			if pm, ok := p.(map[string]any); ok {
				if t, ok := pm["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func anyToInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	return 0
}

func getMaxTokens(body map[string]any) int {
	if mt := anyToInt(body["max_tokens"]); mt > 0 {
		return mt
	}
	if mt := anyToInt(body["max_completion_tokens"]); mt > 0 {
		return mt
	}
	return 4096
}

func parseDataURI(uri string) (mediaType, data string) {
	// data:image/png;base64,xxxxx
	if !strings.HasPrefix(uri, "data:") {
		return "", ""
	}
	rest := uri[5:]
	before, after, ok := strings.Cut(rest, ",")
	if !ok {
		return "", ""
	}
	meta := before
	data = after
	// meta = "image/png;base64"
	semiIdx := strings.Index(meta, ";")
	if semiIdx > 0 {
		mediaType = meta[:semiIdx]
	} else {
		mediaType = meta
	}
	return mediaType, data
}

func claudeStopToOpenAI(reason string) string {
	switch reason {
	case "end_turn", "stop_sequence":
		return "stop"
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	case "refusal", "schema_enforcement_failed":
		return "content_filter"
	default:
		return "stop"
	}
}

func geminiFinishToOpenAI(reason string) string {
	switch reason {
	case "STOP":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "SAFETY":
		return "content_filter"
	default:
		return "stop"
	}
}

func claudeUsageToOpenAI(usage map[string]any) map[string]any {
	cacheRead := usageNumber(usage["cache_read_input_tokens"])
	cacheCreate := usageNumber(usage["cache_creation_input_tokens"])
	inTokens := usageNumber(usage["input_tokens"]) + cacheRead + cacheCreate
	outTokens := usageNumber(usage["output_tokens"])
	result := map[string]any{
		"prompt_tokens":     inTokens,
		"completion_tokens": outTokens,
		"total_tokens":      inTokens + outTokens,
	}
	details := map[string]any{}
	if cacheRead > 0 {
		details["cached_tokens"] = cacheRead
	}
	if cacheCreate > 0 {
		details["cache_creation_tokens"] = cacheCreate
	}
	if len(details) > 0 {
		result["prompt_tokens_details"] = details
	}
	return result
}

func geminiUsageToOpenAI(usage map[string]any) map[string]any {
	inTokens := usageNumber(usage["promptTokenCount"])
	reasoningTokens := usageNumber(usage["thoughtsTokenCount"])
	outTokens := usageNumber(usage["candidatesTokenCount"]) + reasoningTokens
	total := usageNumber(usage["totalTokenCount"])
	if total == 0 {
		total = inTokens + outTokens
	}
	result := map[string]any{
		"prompt_tokens":     inTokens,
		"completion_tokens": outTokens,
		"total_tokens":      total,
	}
	if cached := usageNumber(usage["cachedContentTokenCount"]); cached > 0 {
		result["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
	}
	if reasoningTokens > 0 {
		result["completion_tokens_details"] = map[string]any{"reasoning_tokens": reasoningTokens}
	}
	return result
}

// usageNumber converts a JSON-decoded usage counter to int (absent → 0).
func usageNumber(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 0
}
