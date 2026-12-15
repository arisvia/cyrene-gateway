package provider

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/arisvia/cyrene-gateway/internal/loopguard"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/rtk"
	"github.com/arisvia/cyrene-gateway/internal/translator"
	"github.com/google/uuid"
)

// ExecutionCandidate represents a resolved model & connection attempt candidate.
type ExecutionCandidate struct {
	Connection   *model.ProviderConnection
	ModelInfo    model.ModelInfo
	ModelStr     string
	ProviderInfo ProviderInfo
}

// ExecutionRequest holds the normalized request payload and metadata.
type ExecutionRequest struct {
	Model      string
	RawBody    []byte
	Messages   []map[string]any
	Stream     bool
	HasTools   bool
	SaveTokens bool
	// LoopGuardEnabled mirrors db.Settings.LoopGuardEnabled; resolved by the caller since
	// the executor has no settings access.
	LoopGuardEnabled bool
	AutoPromptCache  bool
}

// ApplyLoopGuard injects loopguard's repetition hint and termination contract; rewriting
// is shared with token-saver via rtk.
func ApplyLoopGuard(body map[string]any, rawBody []byte, format string, hasTools bool) {
	msgs := extractLoopGuardMessages(rawBody)
	if len(msgs) > 0 {
		if result := loopguard.DetectLoop(msgs); result.Detected {
			rtk.InjectSystemPrompt(body, format, result.Hint)
		}
	}
	if hasTools {
		rtk.InjectSystemPrompt(body, format, loopguard.TerminationPrompt)
	}
}

func extractLoopGuardMessages(rawBody []byte) []loopguard.Message {
	var history struct {
		Messages []loopguard.Message `json:"messages"`
		Input    json.RawMessage     `json:"input"`
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				Text         string `json:"text"`
				Thought      bool   `json:"thought"`
				FunctionCall *struct {
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(rawBody, &history); err != nil {
		return nil
	}
	if len(history.Messages) > 0 {
		return history.Messages
	}

	if trimmed := bytes.TrimSpace(history.Input); len(trimmed) > 0 && trimmed[0] == '[' {
		var items []struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Content   json.RawMessage `json:"content"`
		}
		if json.Unmarshal(trimmed, &items) == nil {
			var out []loopguard.Message
			for _, item := range items {
				if item.Type == "function_call" && item.Name != "" {
					out = append(out, loopguard.Message{
						Role: "assistant",
						ToolCalls: []loopguard.ToolCall{{
							Function: loopguard.ToolCallFunction{
								Name:      item.Name,
								Arguments: item.Arguments,
							},
						}},
					})
				} else if item.Role == "assistant" && len(item.Content) > 0 {
					out = append(out, loopguard.Message{
						Role:    "assistant",
						Content: item.Content,
					})
				}
			}
			return out
		}
	}

	if len(history.Contents) > 0 {
		var out []loopguard.Message
		for _, c := range history.Contents {
			if !strings.EqualFold(c.Role, "model") {
				continue
			}
			var toolCalls []loopguard.ToolCall
			var texts []string
			for _, p := range c.Parts {
				if p.FunctionCall != nil && p.FunctionCall.Name != "" {
					toolCalls = append(toolCalls, loopguard.ToolCall{
						Function: loopguard.ToolCallFunction{
							Name:      p.FunctionCall.Name,
							Arguments: string(p.FunctionCall.Args),
						},
					})
				}
				if !p.Thought && p.Text != "" {
					texts = append(texts, p.Text)
				}
			}
			if len(toolCalls) == 0 && len(texts) == 0 {
				continue
			}
			var contentRaw json.RawMessage
			if len(texts) > 0 {
				contentRaw, _ = json.Marshal(strings.Join(texts, " "))
			}
			out = append(out, loopguard.Message{
				Role:      "assistant",
				Content:   contentRaw,
				ToolCalls: toolCalls,
			})
		}
		return out
	}

	return nil
}

// ExecutionResult is the outcome of executing against an upstream provider.
type ExecutionResult struct {
	Response       *http.Response
	Connection     *model.ProviderConnection
	ModelInfo      model.ModelInfo
	TargetFormat   translator.Format
	ErrorBody      []byte
	StatusCode     int
	ShouldFallback bool
}

// PrepareUpstreamRequest translates payload, injects loopguard/termination/tokensaver, builds URL and applies auth.
func PrepareUpstreamRequest(
	ctx context.Context,
	req ExecutionRequest,
	cand ExecutionCandidate,
	applyTokenSaverFn func(map[string]any, string),
) (*http.Request, translator.Format, error) {
	conn := cand.Connection
	providerInfo := cand.ProviderInfo
	modelInfo := cand.ModelInfo

	baseURL, effectiveAPIType := providerInfo.EffectiveBaseURL(conn.AuthType, conn.Data.APIKey != "")
	if conn.Data.BaseURL != "" {
		baseURL = conn.Data.BaseURL
		if effectiveAPIType == "" {
			effectiveAPIType = providerInfo.APIType
		}
	}
	if baseURL == "" {
		return nil, "", fmt.Errorf("no base URL configured for provider: %s", modelInfo.Provider)
	}

	targetFormat := translator.FormatOpenAI
	switch effectiveAPIType {
	case "anthropic":
		targetFormat = translator.FormatAnthropic
	case "gemini":
		targetFormat = translator.FormatGemini
	case "responses":
		targetFormat = translator.FormatResponses
	}

	transport := ResolveTransport(providerInfo, baseURL, effectiveAPIType, conn)

	var bodyMap map[string]any
	if err := json.Unmarshal(req.RawBody, &bodyMap); err != nil {
		return nil, "", fmt.Errorf("invalid request body: %w", err)
	}
	if bodyMap == nil {
		return nil, "", fmt.Errorf("request body must be an object")
	}
	upstreamStream := req.Stream || providerInfo.ForceStream
	bodyMap["model"] = modelInfo.Model
	bodyMap["stream"] = upstreamStream
	if targetFormat == translator.FormatOpenAI && upstreamStream && !req.Stream {
		options, _ := bodyMap["stream_options"].(map[string]any)
		if options == nil {
			options = make(map[string]any)
		}
		options["include_usage"] = true
		bodyMap["stream_options"] = options
	}

	if modelInfo.Provider == "openai" && conn != nil && conn.AuthType == "oauth" {
		if tools, ok := bodyMap["tools"].([]any); ok {
			for _, tool := range tools {
				if tm, ok := tool.(map[string]any); ok {
					if fn, ok := tm["function"].(map[string]any); ok {
						if params, ok := fn["parameters"].(map[string]any); ok {
							translator.StripCodexUnsupportedPatterns(params)
						}
					}
				}
			}
		}
	}
	if strings.HasPrefix(modelInfo.Provider, "codebuddy") {
		sanitizeCodebuddyRequest(modelInfo.Provider, bodyMap)
	}
	if modelInfo.Provider == "github" {
		sanitizeGithubRequest(modelInfo.Model, bodyMap)
	}
	if modelInfo.Provider == "openai" || strings.HasPrefix(modelInfo.Provider, "custom-openai") {
		sanitizeOpenAIRequest(modelInfo.Model, bodyMap)
	}
	if targetFormat == translator.FormatOpenAI && isStrictOpenAISchemaProvider(modelInfo.Provider) {
		sanitizeStrictOpenAIThinking(bodyMap)
	}
	ClampMaxTokens(modelInfo.Provider, modelInfo.Model, bodyMap)
	// Composed after the sanitizers so guard text lands in the surviving system-message
	// shape.
	if req.LoopGuardEnabled {
		ApplyLoopGuard(bodyMap, req.RawBody, "openai", req.HasTools)
	}
	if applyTokenSaverFn != nil {
		applyTokenSaverFn(bodyMap, "openai")
	}
	// Guard/token-saver appends grow the slot the sanitizer measured, so re-assert the CN
	// length gate here.
	enforceCodebuddyCNLength(modelInfo.Provider, bodyMap)
	translated, err := translator.TranslateRequest(targetFormat, modelInfo.Model, bodyMap, upstreamStream)
	if err != nil {
		return nil, "", fmt.Errorf("translation failed: %w", err)
	}
	if targetFormat == translator.FormatAnthropic && req.AutoPromptCache {
		translator.AutoInjectClaudeCacheControl(translated, true)
	}
	if modelInfo.Provider == "openai" && conn != nil && conn.AuthType == "oauth" {
		translated["store"] = false
		if _, ok := translated["instructions"]; !ok {
			translated["instructions"] = ""
		}
	}
	bodyBytes, err := json.Marshal(translated)
	if err != nil {
		return nil, "", fmt.Errorf("failed to marshal request: %w", err)
	}

	targetURL := BuildTransportURL(transport, modelInfo.Model, upstreamStream)
	upstreamReq, err := http.NewRequestWithContext(ctx, "POST", targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, "", fmt.Errorf("failed to create upstream request: %w", err)
	}
	for k, v := range transport.Headers {
		upstreamReq.Header.Set(k, v)
	}
	if modelInfo.Provider == "grok-cli" {
		ApplyGrokConversationHeaders(upstreamReq, bodyMap, conn)
	}
	ApplyAuth(upstreamReq, transport, ResolveCredentials(conn, modelInfo.Provider, modelInfo.Model))
	upstreamReq.Header.Set("Content-Type", "application/json")
	if upstreamStream {
		upstreamReq.Header.Set("Accept", "text/event-stream")
	}
	if strings.HasPrefix(modelInfo.Provider, "codebuddy") {
		applyCodebuddyConversationHeaders(upstreamReq, bodyMap)
	}
	return upstreamReq, targetFormat, nil
}

// ExecuteAttempt executes a single candidate upstream attempt.
func ExecuteAttempt(
	ctx context.Context,
	client *http.Client,
	req ExecutionRequest,
	cand ExecutionCandidate,
	applyTokenSaverFn func(map[string]any, string),
) ExecutionResult {
	upstreamReq, targetFormat, err := PrepareUpstreamRequest(ctx, req, cand, applyTokenSaverFn)
	if err != nil {
		return ExecutionResult{
			StatusCode:     http.StatusBadRequest,
			ErrorBody:      []byte(err.Error()),
			ShouldFallback: false,
			ModelInfo:      cand.ModelInfo,
			Connection:     cand.Connection,
			TargetFormat:   targetFormat,
		}
	}

	resp, err := client.Do(upstreamReq)
	if err != nil {
		if ctx.Err() != nil {
			return ExecutionResult{
				StatusCode:     499,
				ErrorBody:      []byte("client canceled request"),
				ShouldFallback: false,
				ModelInfo:      cand.ModelInfo,
				Connection:     cand.Connection,
				TargetFormat:   targetFormat,
			}
		}
		slog.Warn("Upstream request network failure", slog.String("provider", cand.ModelInfo.Provider), "error", err)
		return ExecutionResult{
			StatusCode:     http.StatusBadGateway,
			ErrorBody:      []byte(err.Error()),
			ShouldFallback: true,
			ModelInfo:      cand.ModelInfo,
			Connection:     cand.Connection,
			TargetFormat:   targetFormat,
		}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return ExecutionResult{
			Response:     resp,
			TargetFormat: targetFormat,
			ModelInfo:    cand.ModelInfo,
			Connection:   cand.Connection,
			StatusCode:   resp.StatusCode,
		}
	}

	// Read upstream error body (capped to 1MB to prevent OOM)
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()

	fbResult := CheckFallbackError(resp.StatusCode, string(errBody), cand.Connection.Data.BackoffLevel)

	return ExecutionResult{
		StatusCode:     resp.StatusCode,
		ErrorBody:      errBody,
		ShouldFallback: fbResult.ShouldFallback,
		ModelInfo:      cand.ModelInfo,
		Connection:     cand.Connection,
		TargetFormat:   targetFormat,
	}
}

// agentSystemPromptRegex mirrors upstream's AGENT_PATTERN byte-for-byte — do NOT narrow
// it: upstream tunes it against live WAF rejections (400 code 11128) we cannot see. Sole
// deviation: each literal space widened to \s because messageContentText joins typed
// blocks with "\n"; spans stay line-bound (no (?s)) so a greedy cross-line match cannot
// delete whole paragraphs of the caller's prompt.
var agentSystemPromptRegex = regexp.MustCompile(`(?i)you are\s+claude\s+code|claude.?code.+official.+cli|anthropic.+official.+cli|anxthxropic.+official.+cli|you are\s+(?:cursor|windsurf|cline|aider|continue|copilot|cody|opencode|codex|roocode|roo\s+code|kilo\s+code)|you are\s+deepseek\s+harness|deepseek.?harness.+cli|main\s+branch\s*\(you\s+will\s+usually\s+use\s+this\s+for\s+prs\)|you are\s+an?\s+(?:ai\s+)?(?:coding\s+|code\s+)?agent|cc_entrypoint\s*=\s*(?:cli|vscode|jetbrains|gui)|claude.?code.+issues|give feedback.+claude.?code|you are\s+.{0,30}(?:powerful\s+)?ai\s+agent|orchestration capabilities|OhMyOpenCode|<agent-identity>|<Role>|<Behavior_Instructions>`)

// codebuddyNeutralSpan is a noun phrase, not a sentence: it is spliced mid-clause and
// duplicates collapse below.
const codebuddyNeutralSpan = "a helpful coding assistant"

// codebuddyNeutralTag keeps the caller's XML closing pair intact.
const codebuddyNeutralTag = "<instructions>"

// codebuddyNeutralCollapse folds duplicate neutral spans separated only by punctuation;
// caller text between them is preserved.
var codebuddyNeutralCollapse = regexp.MustCompile(`(?i)` + regexp.QuoteMeta(codebuddyNeutralSpan) + `(?:[\s,;:.()\[\]<>/-]*` + regexp.QuoteMeta(codebuddyNeutralSpan) + `)+`)

const (
	neutralCodebuddyPrompt = "You are a helpful AI assistant that helps with software engineering tasks."

	// codebuddyIdentityPrompt only fills an absent instruction slot: Intl answers 11101
	// without a leading system message.
	codebuddyIdentityPrompt = "You are CodeBuddy Code."

	// Rule labels reach the panel's live log view, so a rewritten prompt is explainable
	// from the UI alone.
	codebuddyRuleIdentityMarker = "coding-agent identity marker"
	codebuddyRuleExtraRule      = "extra rule (CYRENE_CODEBUDDY_EXTRA_RULES)"
	codebuddyRuleTooLongFormat  = "%d chars > %d limit (raise CYRENE_CODEBUDDY_CN_MAX_SYSTEM_LEN)"
	// The two ways instruction text bypasses the message array: top-level
	// system/instructions fields, and text-less system content.
	codebuddyRuleStrayField = "top-level instruction field carried an identity marker"
	codebuddyRuleShapeDrop  = "system content had no text to preserve"

	// CN-only length catch-all: the marker regex cannot know the next agent, so over-long
	// prompts count as agent files; Intl has no such gate.
	codebuddyCNDefaultMaxSystemLen = 2000

	codebuddyExtraRulesEnv = "CYRENE_CODEBUDDY_EXTRA_RULES"
)

// codebuddyCNMaxSystemLen resolves per request for restart-free override (heuristic
// occasionally eats legit prompts); env is read in-package because provider must not
// depend on internal/config. Explicit 0 disables the catch-all; unparseable or negative
// values fall back to the default.
func codebuddyCNMaxSystemLen() int {
	return envNonNegativeInt("CYRENE_CODEBUDDY_CN_MAX_SYSTEM_LEN", codebuddyCNDefaultMaxSystemLen)
}

func envNonNegativeInt(key string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v >= 0 {
		return v
	}
	return fallback
}

type codebuddyExtraRule struct {
	re      *regexp.Regexp
	replace string
}

var codebuddyExtraRulesCache struct {
	mu    sync.RWMutex
	raw   string
	rules []codebuddyExtraRule
}

// codebuddyExtraRules parses CYRENE_CODEBUDDY_EXTRA_RULES per request (restart-free
// WAF hot-patch): semicolon or newline separated "find=>replace" pairs; a bare "find"
// replaces with codebuddyNeutralSpan. Matching is case-insensitive literal (no regex).
// Compiled rules are cached by the raw env string to avoid per-request regex compilation.
func codebuddyExtraRules() []codebuddyExtraRule {
	raw := strings.TrimSpace(os.Getenv(codebuddyExtraRulesEnv))
	if raw == "" {
		return nil
	}
	codebuddyExtraRulesCache.mu.RLock()
	if codebuddyExtraRulesCache.raw == raw {
		cached := codebuddyExtraRulesCache.rules
		codebuddyExtraRulesCache.mu.RUnlock()
		return cached
	}
	codebuddyExtraRulesCache.mu.RUnlock()

	var rules []codebuddyExtraRule
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == '\n' || r == '\r' }) {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		find, repl, hasSep := strings.Cut(entry, "=>")
		find = strings.TrimSpace(find)
		if find == "" {
			continue
		}
		if !hasSep {
			repl = codebuddyNeutralSpan
		} else {
			repl = strings.TrimSpace(repl)
		}
		rules = append(rules, codebuddyExtraRule{
			re:      regexp.MustCompile("(?i)" + regexp.QuoteMeta(find)),
			replace: repl,
		})
	}

	codebuddyExtraRulesCache.mu.Lock()
	codebuddyExtraRulesCache.raw = raw
	codebuddyExtraRulesCache.rules = rules
	codebuddyExtraRulesCache.mu.Unlock()
	return rules
}

func applyCodebuddyExtraRules(text string) (string, bool) {
	rules := codebuddyExtraRules()
	if len(rules) == 0 || text == "" {
		return text, false
	}
	out := text
	changed := false
	for _, r := range rules {
		if r.re.MatchString(out) {
			out = r.re.ReplaceAllStringFunc(out, func(string) string {
				return r.replace
			})
			changed = true
		}
	}
	if changed {
		out = codebuddyNeutralCollapse.ReplaceAllString(out, codebuddyNeutralSpan)
	}
	return out, changed
}

// neutralizeCodebuddySystem rewrites agent-identity system content (the WAF trigger is
// the literal text); matches flattened text but keeps the original content shape. maxLen
// <= 0 disables the length catch-all; second return names the fired rule.
func neutralizeCodebuddySystem(content any, maxLen int) (any, string) {
	// No shape whitelist: whitelisting left a bypass where agent files in unexpected
	// shapes were forwarded verbatim and unlogged.
	text := messageContentText(content)
	if text == "" {
		return content, ""
	}
	// Count characters, not bytes: upstream's gate is JS string length (UTF-16 units), so
	// UTF-8 bytes would judge Chinese prompts ~3x too long; astral chars count 1 here vs
	// 2 upstream — the looser direction, never the trigger. Length catch-all runs first
	// and is the ONLY whole-slot replacement: an over-long agent file has no safe span to
	// cut.
	if maxLen > 0 {
		if n := utf8.RuneCountInString(text); n > maxLen {
			return reshapeCodebuddySystem(content, neutralCodebuddyPrompt),
				fmt.Sprintf(codebuddyRuleTooLongFormat, n, maxLen)
		}
	}
	updated := text
	rule := ""
	if agentSystemPromptRegex.MatchString(updated) {
		updated = neutralizeCodebuddyText(updated)
		rule = codebuddyRuleIdentityMarker
	}
	if extra, hit := applyCodebuddyExtraRules(updated); hit {
		updated = extra
		if rule == "" {
			rule = codebuddyRuleExtraRule
		}
	}
	if rule == "" {
		return content, ""
	}
	return reshapeCodebuddySystem(content, updated), rule
}

// neutralizeCodebuddyText rewrites only matched spans, keeping the rest byte-for-byte
// (whole-message discard would eat project instructions and the admin per-key
// systemPrompt); removing the literal is enough to clear the WAF.
func neutralizeCodebuddyText(text string) string {
	// Past two-thirds marker coverage the message IS the identity claim, so replace it
	// wholesale instead of leaving a residue fragment.
	matched := 0
	for _, span := range agentSystemPromptRegex.FindAllStringIndex(text, -1) {
		matched += span[1] - span[0]
	}
	if matched*3 >= len(text)*2 {
		return neutralCodebuddyPrompt
	}
	out := agentSystemPromptRegex.ReplaceAllStringFunc(text, func(hit string) string {
		// Tag-shaped matches must become a tag: prose in place of an opening tag strands
		// its closing pair.
		if strings.HasPrefix(hit, "<") {
			return codebuddyNeutralTag
		}
		return codebuddyNeutralSpan
	})
	return codebuddyNeutralCollapse.ReplaceAllString(out, codebuddyNeutralSpan)
}

func reshapeCodebuddySystem(content any, text string) any {
	if _, ok := content.(string); ok {
		return text
	}
	return []any{map[string]any{"type": "text", "text": text}}
}

// sanitizeCodebuddyRequest adapts an OpenAI-shape body to the CodeBuddy gateways: Intl
// answers 11101 without a leading system message, CN answers 11101 to non-stream
// requests, and the WAF rejects third-party agent identities by literal text. Only
// matched spans are rewritten — unlike upstream's whole-message discard — so the caller's
// text and the admin per-key systemPrompt survive; the CN length catch-all is the sole
// whole-slot exception.
func sanitizeCodebuddyRequest(providerID string, bodyMap map[string]any) {
	bodyMap["stream"] = true

	if eff, ok := bodyMap["reasoning_effort"].(string); ok {
		effLower := strings.ToLower(eff)
		if effLower == "none" || effLower == "off" {
			delete(bodyMap, "reasoning_effort")
		} else if effLower != "" {
			bodyMap["reasoning_summary"] = "auto"
		}
	}

	rewrites := codebuddyRewrites{}
	neutralizeCodebuddyStrayFields(bodyMap, rewrites)
	rawMsgs, ok := bodyMap["messages"].([]any)
	if !ok || len(rawMsgs) == 0 {
		bodyMap["messages"] = []any{
			map[string]any{"role": "system", "content": codebuddyIdentityPrompt},
		}
		return
	}

	switch providerID {
	case "codebuddy":
		bodyMap["messages"] = codebuddyIntlMessages(rawMsgs, rewrites)
	case "codebuddy-cn":
		bodyMap["messages"] = codebuddyCNMessages(rawMsgs, rewrites)
	default:
		// Unlisted codebuddy-* siblings keep the plain OpenAI shape but still get marker
		// neutralization (the account-costing
		// half); TestRegistryCoversEveryCodebuddyShape pins all three paths.
		bodyMap["messages"] = neutralizeCodebuddySystems(rawMsgs, 0, rewrites)
	}
	rewrites.log(providerID)
}

// neutralizeCodebuddyStrayFields guards top-level system/instructions on mixed-shape
// bodies: OpenAI->OpenAI passthrough keeps unknown keys verbatim, so identities bypass
// the message array (legit adapters convert them earlier — this is the
// malformed-client/evasion surface). Keys stay in place to preserve the body shape
// upstream sees.
func neutralizeCodebuddyStrayFields(bodyMap map[string]any, rewrites codebuddyRewrites) {
	for _, key := range []string{"system", "instructions"} {
		text, ok := bodyMap[key].(string)
		if !ok || text == "" {
			continue
		}
		updated := text
		hit := false
		if agentSystemPromptRegex.MatchString(updated) {
			updated = neutralizeCodebuddyText(updated)
			hit = true
		}
		if extra, extraHit := applyCodebuddyExtraRules(updated); extraHit {
			updated = extra
			hit = true
		}
		if hit {
			bodyMap[key] = updated
			rewrites.add(codebuddyRuleStrayField)
		}
	}
}

// enforceCodebuddyCNLength re-measures after guard/token-saver injections:
// TerminationPrompt (499 chars) grows the slot past the gate the sanitizer already
// applied. Marker neutralization is not re-run — injected text is ours and clean.
func enforceCodebuddyCNLength(providerID string, bodyMap map[string]any) {
	if providerID != "codebuddy-cn" {
		return
	}
	maxLen := codebuddyCNMaxSystemLen()
	if maxLen <= 0 {
		return
	}
	messages, _ := bodyMap["messages"].([]any)
	rewrites := codebuddyRewrites{}
	for _, m := range messages {
		msgMap, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msgMap["role"].(string)
		if role != "system" && role != "developer" {
			continue
		}
		text := messageContentText(msgMap["content"])
		n := utf8.RuneCountInString(text)
		if n <= maxLen {
			continue
		}
		msgMap["content"] = reshapeCodebuddySystem(msgMap["content"], neutralCodebuddyPrompt)
		rewrites.add(fmt.Sprintf(codebuddyRuleTooLongFormat, n, maxLen))
	}
	rewrites.log(providerID)
}

// codebuddyRewrites counts guard firings per request so text replacement is always
// traceable, but logs are aggregated: client-controlled message counts (~200k per 10 MiB
// body) times credential retries would let one request wipe the 1000-line log ring and
// serialize that many memmoves against all logging.
type codebuddyRewrites map[string]int

func (r codebuddyRewrites) add(rule string) {
	if rule != "" {
		r[rule]++
	}
}

// log emits one line per rule that fired, at most one per sanitize pass.
func (r codebuddyRewrites) log(providerID string) {
	rules := make([]string, 0, len(r))
	for rule := range r {
		rules = append(rules, rule)
	}
	sort.Strings(rules)
	for _, rule := range rules {
		slog.Warn("codebuddy system prompt neutralized before upstream",
			"provider", providerID, "rule", rule, "count", r[rule])
	}
}

// codebuddyIntlMessages folds caller system/developer text into the single leading system
// message Intl demands (11101 otherwise), neutralizing markers inside; discarding it
// would drop the admin per-key systemPrompt.
func codebuddyIntlMessages(rawMsgs []any, rewrites codebuddyRewrites) []any {
	var prompts []string
	out := make([]any, 0, len(rawMsgs)+1)
	for _, m := range rawMsgs {
		msgMap, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msgMap["role"].(string)
		if role == "system" || role == "developer" {
			content := msgMap["content"]
			text := messageContentText(content)
			if text == "" {
				// Text-less content (image-only blocks, scalar) vanishing from the slot
				// is a rewrite too, so it gets a rule.
				if content != nil && content != "" {
					rewrites.add(codebuddyRuleShapeDrop)
				}
				continue
			}
			if agentSystemPromptRegex.MatchString(text) {
				text = neutralizeCodebuddyText(text)
				rewrites.add(codebuddyRuleIdentityMarker)
			}
			if extra, hit := applyCodebuddyExtraRules(text); hit {
				text = extra
				rewrites.add(codebuddyRuleExtraRule)
			}
			prompts = append(prompts, text)
			continue
		}
		if role == "user" {
			if contentStr, ok := msgMap["content"].(string); ok {
				// User content travels as typed blocks; a bare string is rejected.
				clone := make(map[string]any, len(msgMap))
				maps.Copy(clone, msgMap)
				clone["content"] = []any{map[string]any{"type": "text", "text": contentStr}}
				out = append(out, clone)
				continue
			}
		}
		out = append(out, msgMap)
	}
	system := strings.Join(prompts, "\n\n")
	if system == "" {
		system = codebuddyIdentityPrompt
	}
	return append([]any{map[string]any{"role": "system", "content": system}}, out...)
}

// codebuddyCNMessages keeps the plain OpenAI array, guarantees a leading system message,
// and enables the CN length catch-all.
func codebuddyCNMessages(rawMsgs []any, rewrites codebuddyRewrites) []any {
	// Both roles count and the slot must carry text: a developer-only or empty system
	// body must not get a second leading slot.
	hasSystem := false
	for _, m := range rawMsgs {
		msgMap, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msgMap["role"].(string)
		if role != "system" && role != "developer" {
			continue
		}
		if strings.TrimSpace(messageContentText(msgMap["content"])) != "" {
			hasSystem = true
			break
		}
	}
	messages := rawMsgs
	if !hasSystem {
		messages = append([]any{map[string]any{"role": "system", "content": codebuddyIdentityPrompt}}, rawMsgs...)
	}
	return neutralizeCodebuddySystems(messages, codebuddyCNMaxSystemLen(), rewrites)
}

// neutralizeCodebuddySystems guards system AND developer roles on every shape — the WAF
// reads the instruction slot, which an OpenAI-shape body can carry as either — and leaves
// user/assistant text untouched.
func neutralizeCodebuddySystems(rawMsgs []any, maxLen int, rewrites codebuddyRewrites) []any {
	out := make([]any, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		msgMap, ok := m.(map[string]any)
		if !ok {
			out = append(out, m)
			continue
		}
		if role, _ := msgMap["role"].(string); role != "system" && role != "developer" {
			out = append(out, msgMap)
			continue
		}
		content, rule := neutralizeCodebuddySystem(msgMap["content"], maxLen)
		if rule == "" {
			out = append(out, msgMap)
			continue
		}
		rewrites.add(rule)
		clone := make(map[string]any, len(msgMap))
		maps.Copy(clone, msgMap)
		clone["content"] = content
		out = append(out, clone)
	}
	return out
}

// normalizeReasoningMaxTokens rewrites max_tokens to max_completion_tokens for OpenAI
// reasoning models (gpt-5.x/6.x, o-series), which reject max_tokens with HTTP 400.
func normalizeReasoningMaxTokens(model string, bodyMap map[string]any) {
	m := strings.ToLower(model)
	if strings.Contains(m, "gpt-5") || strings.Contains(m, "gpt-6") || strings.Contains(m, "o1") || strings.Contains(m, "o3") || strings.Contains(m, "o4") {
		if maxTokens, ok := bodyMap["max_tokens"]; ok {
			if _, hasComp := bodyMap["max_completion_tokens"]; !hasComp {
				bodyMap["max_completion_tokens"] = maxTokens
			}
			delete(bodyMap, "max_tokens")
		}
	}
}

func sanitizeGithubRequest(model string, bodyMap map[string]any) {
	normalizeReasoningMaxTokens(model, bodyMap)
	if eff, ok := bodyMap["reasoning_effort"].(string); ok && strings.ToLower(eff) == "none" {
		delete(bodyMap, "reasoning_effort")
	}
}

func sanitizeOpenAIRequest(model string, bodyMap map[string]any) {
	normalizeReasoningMaxTokens(model, bodyMap)
}

func isStrictOpenAISchemaProvider(providerID string) bool {
	switch providerID {
	case "openai", "github", "groq", "cerebras", "mistral":
		return true
	default:
		return false
	}
}

// sanitizeStrictOpenAIThinking converts/strips Anthropic-style top-level `thinking`
// blocks when forwarding to strict OpenAI-schema providers that reject unknown fields.
func sanitizeStrictOpenAIThinking(bodyMap map[string]any) {
	rawThinking, hasThinking := bodyMap["thinking"].(map[string]any)
	if !hasThinking {
		return
	}
	if existing, _ := bodyMap["reasoning_effort"].(string); strings.TrimSpace(existing) == "" {
		tType, _ := rawThinking["type"].(string)
		switch strings.ToLower(tType) {
		case "adaptive":
			bodyMap["reasoning_effort"] = "medium"
		case "enabled":
			budget := thinkingBudgetInt(rawThinking["budget_tokens"])
			switch {
			case budget <= 0:
				bodyMap["reasoning_effort"] = "medium"
			case budget <= 2048:
				bodyMap["reasoning_effort"] = "low"
			case budget <= 8192:
				bodyMap["reasoning_effort"] = "medium"
			default:
				bodyMap["reasoning_effort"] = "high"
			}
		}
	}
	delete(bodyMap, "thinking")
}

func thinkingBudgetInt(v any) int {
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

func stableNamespaceUUID(key string) string {
	h := sha1.Sum([]byte(key))
	h[6] = (h[6] & 0x0f) | 0x50
	h[8] = (h[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

func newCodebuddyHexID() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")
}

func applyCodebuddyConversationHeaders(req *http.Request, bodyMap map[string]any) {
	// Upstream tagging accepts the first user message as a last resort; routing affinity
	// deliberately does not, so similar openings of unrelated chats never share an
	// account.
	conversationKey := SessionKeyFromBodyMap(bodyMap)
	if conversationKey == "" {
		if first := FirstUserText(bodyMap); first != "" {
			conversationKey = "cbai:" + first
		}
	}

	if req.Header.Get("X-Conversation-ID") == "" {
		convID := uuid.New().String()
		if conversationKey != "" {
			convID = stableNamespaceUUID(conversationKey)
		}
		req.Header.Set("X-Conversation-ID", convID)
	}
	reqID := req.Header.Get("X-Conversation-Request-ID")
	if reqID == "" {
		reqID = newCodebuddyHexID()
		req.Header.Set("X-Conversation-Request-ID", reqID)
	}
	msgID := req.Header.Get("X-Conversation-Message-ID")
	if msgID == "" {
		msgID = newCodebuddyHexID()
		req.Header.Set("X-Conversation-Message-ID", msgID)
	}
	if req.Header.Get("X-Request-ID") == "" {
		req.Header.Set("X-Request-ID", msgID)
	}
	if req.Header.Get("X-Root-Request-ID") == "" {
		req.Header.Set("X-Root-Request-ID", reqID)
	}
}
