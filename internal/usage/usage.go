package usage

import (
	"encoding/json"
)

// Usage represents token usage extracted from a provider response.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CachedTokens     int `json:"cached_tokens,omitempty"`
	// CacheWriteTokens is the portion of PromptTokens written to cache this turn
	// (Anthropic cache_creation_input_tokens); priced separately from cache reads
	// because models.dev rates cache writes at their own (higher) price.
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int `json:"reasoning_tokens,omitempty"`
	// Speed records Anthropic's usage.speed ("fast" | "standard") for fast-mode billing.
	Speed string `json:"speed,omitempty"`
	// ServiceTier records OpenAI/Gemini response.service_tier ("priority", "fast", "flex", etc.).
	ServiceTier string `json:"service_tier,omitempty"`
	// Known indicates whether the upstream actually provided usage metadata.
	Known bool `json:"-"`
}

func (u Usage) OpenAI() map[string]any {
	result := map[string]any{
		"prompt_tokens":     u.PromptTokens,
		"completion_tokens": u.CompletionTokens,
		"total_tokens":      u.TotalTokens,
	}
	if u.CachedTokens > 0 {
		result["prompt_tokens_details"] = map[string]int{"cached_tokens": u.CachedTokens}
	}
	if u.ReasoningTokens > 0 {
		result["completion_tokens_details"] = map[string]int{"reasoning_tokens": u.ReasoningTokens}
	}
	return result
}

func ExtractFromResponses(data []byte) Usage {
	var response struct {
		ServiceTier string `json:"service_tier"`
		Usage       *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			TotalTokens  int `json:"total_tokens"`
			InputDetails struct {
				CachedTokens     int `json:"cached_tokens"`
				CacheWriteTokens int `json:"cache_write_tokens"`
			} `json:"input_tokens_details"`
			OutputDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &response); err != nil || response.Usage == nil {
		return Usage{}
	}
	u := response.Usage
	total := u.TotalTokens
	if total == 0 {
		total = u.InputTokens + u.OutputTokens
	}
	return Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: total, CachedTokens: u.InputDetails.CachedTokens, CacheWriteTokens: u.InputDetails.CacheWriteTokens, ReasoningTokens: u.OutputDetails.ReasoningTokens, ServiceTier: response.ServiceTier, Known: true}
}

// ExtractFromOpenAI extracts usage from an OpenAI-format response body.
func ExtractFromOpenAI(data []byte) Usage {
	var resp struct {
		ServiceTier string `json:"service_tier"`
		Usage       *struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			TotalTokens         int `json:"total_tokens"`
			PromptTokensDetails *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionTokensDetails *struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.Usage == nil {
		return Usage{}
	}
	u := Usage{
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
		TotalTokens:      resp.Usage.TotalTokens,
		ServiceTier:      resp.ServiceTier,
		Known:            true,
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	if resp.Usage.PromptTokensDetails != nil {
		u.CachedTokens = resp.Usage.PromptTokensDetails.CachedTokens
	}
	if resp.Usage.CompletionTokensDetails != nil {
		u.ReasoningTokens = resp.Usage.CompletionTokensDetails.ReasoningTokens
	}
	return u
}

// ExtractFromClaude extracts usage from an Anthropic response body.
// Claude reports cache_read_input_tokens separately from input_tokens;
// both are folded into prompt_tokens for canonical accounting.
func ExtractFromClaude(data []byte) Usage {
	var resp struct {
		Usage *struct {
			InputTokens              int    `json:"input_tokens"`
			OutputTokens             int    `json:"output_tokens"`
			CacheReadInputTokens     int    `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int    `json:"cache_creation_input_tokens"`
			Speed                    string `json:"speed"`
			OutputDetails            struct {
				ThinkingTokens int `json:"thinking_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.Usage == nil {
		return Usage{}
	}
	prompt := resp.Usage.InputTokens + resp.Usage.CacheReadInputTokens + resp.Usage.CacheCreationInputTokens
	return Usage{
		PromptTokens:     prompt,
		CompletionTokens: resp.Usage.OutputTokens,
		TotalTokens:      prompt + resp.Usage.OutputTokens,
		CachedTokens:     resp.Usage.CacheReadInputTokens,
		CacheWriteTokens: resp.Usage.CacheCreationInputTokens,
		ReasoningTokens:  resp.Usage.OutputDetails.ThinkingTokens,
		Speed:            resp.Usage.Speed,
		Known:            true,
	}
}

// ExtractFromClaudeSSE extracts usage from an Anthropic message_start or message_delta event.
func ExtractFromClaudeSSE(data []byte) Usage {
	var event struct {
		Type    string `json:"type"`
		Message *struct {
			Usage *struct {
				InputTokens              int    `json:"input_tokens"`
				OutputTokens             int    `json:"output_tokens"`
				CacheReadInputTokens     int    `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int    `json:"cache_creation_input_tokens"`
				Speed                    string `json:"speed"`
				OutputDetails            struct {
					ThinkingTokens int `json:"thinking_tokens"`
				} `json:"output_tokens_details"`
			} `json:"usage"`
		} `json:"message"`
		Usage *struct {
			InputTokens              int    `json:"input_tokens"`
			OutputTokens             int    `json:"output_tokens"`
			CacheReadInputTokens     int    `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int    `json:"cache_creation_input_tokens"`
			Speed                    string `json:"speed"`
			OutputDetails            struct {
				ThinkingTokens int `json:"thinking_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return Usage{}
	}
	if event.Type == "message_start" && event.Message != nil && event.Message.Usage != nil {
		u := event.Message.Usage
		prompt := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		return Usage{
			PromptTokens:     prompt,
			CompletionTokens: u.OutputTokens,
			TotalTokens:      prompt + u.OutputTokens,
			CachedTokens:     u.CacheReadInputTokens,
			CacheWriteTokens: u.CacheCreationInputTokens,
			ReasoningTokens:  u.OutputDetails.ThinkingTokens,
			Speed:            u.Speed,
			Known:            true,
		}
	}
	if (event.Type == "message_delta" || event.Type == "") && event.Usage != nil {
		u := event.Usage
		prompt := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		return Usage{
			PromptTokens:     prompt,
			CompletionTokens: u.OutputTokens,
			TotalTokens:      prompt + u.OutputTokens,
			CachedTokens:     u.CacheReadInputTokens,
			CacheWriteTokens: u.CacheCreationInputTokens,
			ReasoningTokens:  u.OutputDetails.ThinkingTokens,
			Speed:            u.Speed,
			Known:            true,
		}
	}
	return Usage{}
}

// ExtractFromGemini extracts usage from a Gemini response body.
func ExtractFromGemini(data []byte) Usage {
	var resp struct {
		UsageMetadata *struct {
			PromptTokenCount        int `json:"promptTokenCount"`
			CandidatesTokenCount    int `json:"candidatesTokenCount"`
			TotalTokenCount         int `json:"totalTokenCount"`
			CachedContentTokenCount int `json:"cachedContentTokenCount"`
			ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.UsageMetadata == nil {
		return Usage{}
	}
	u := Usage{
		PromptTokens:     resp.UsageMetadata.PromptTokenCount,
		CompletionTokens: resp.UsageMetadata.CandidatesTokenCount,
		TotalTokens:      resp.UsageMetadata.TotalTokenCount,
		CachedTokens:     resp.UsageMetadata.CachedContentTokenCount,
		ReasoningTokens:  resp.UsageMetadata.ThoughtsTokenCount,
		Known:            true,
	}
	if resp.UsageMetadata.ThoughtsTokenCount > 0 {
		u.CompletionTokens += resp.UsageMetadata.ThoughtsTokenCount
	}
	if u.TotalTokens == 0 && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return u
}

// ExtractFromSSELine extracts usage from an OpenAI SSE chunk (final chunk often has usage).
func ExtractFromSSELine(data []byte) Usage {
	return ExtractFromOpenAI(data)
}
