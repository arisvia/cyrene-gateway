package rtk

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCompressMessages_Disabled(t *testing.T) {
	body := map[string]any{"messages": []any{}}
	saved := CompressMessages(body, false)
	if saved != 0 {
		t.Errorf("expected 0 saved when disabled, got %d", saved)
	}
}

func TestCompressMessages_NilBody(t *testing.T) {
	saved := CompressMessages(nil, true)
	if saved != 0 {
		t.Errorf("expected 0 saved for nil body, got %d", saved)
	}
}

func TestCompressMessages_ShortToolContent(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "tool", "content": "short output"},
		},
	}
	saved := CompressMessages(body, true)
	if saved != 0 {
		t.Errorf("expected 0 saved for short content, got %d", saved)
	}
}

func TestCompressMessages_LargeToolContent(t *testing.T) {
	// Build a tool message with >250 lines
	var lines []string
	for i := range 400 {
		lines = append(lines, "line "+strconv.Itoa(i)+" with some padding content to make it longer than minimum")
	}
	content := strings.Join(lines, "\n")

	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "tool", "content": content},
		},
	}
	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Errorf("expected positive savings for large tool content, got %d", saved)
	}

	// Verify the compressed content contains the omission marker
	msg := body["messages"].([]any)[0].(map[string]any)
	compressed := msg["content"].(string)
	if !strings.Contains(compressed, "lines omitted") {
		t.Error("expected omission marker in compressed content")
	}
}

func TestCompressMessages_ToolResultBlock(t *testing.T) {
	var lines []string
	for i := range 300 {
		lines = append(lines, "output line "+strconv.Itoa(i)+" padding padding padding padding")
	}
	content := strings.Join(lines, "\n")

	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "content": content},
				},
			},
		},
	}
	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Errorf("expected positive savings for tool_result block, got %d", saved)
	}
}

func TestCompressMessages_ErrorBlockPreserved(t *testing.T) {
	var lines []string
	for i := range 300 {
		lines = append(lines, "error line "+strconv.Itoa(i)+" padding padding padding padding")
	}
	content := strings.Join(lines, "\n")

	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "is_error": true, "content": content},
				},
			},
		},
	}
	saved := CompressMessages(body, true)
	if saved != 0 {
		t.Errorf("expected 0 saved for error block (preserved), got %d", saved)
	}
}

func TestCompressMessages_UTF8RuneBoundarySafe(t *testing.T) {
	// Generate a single-line string with multi-byte Chinese runes that exceeds 16 KiB
	var sb strings.Builder
	for sb.Len() < 20000 {
		sb.WriteString("中文测试超长输出测试，用于验证字符截断时不会截断多字节编码。")
	}
	raw := sb.String()
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "tool", "content": raw},
		},
	}

	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Fatalf("expected savings, got %d", saved)
	}
	compressed := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !utf8.ValidString(compressed) {
		t.Fatal("compressed string contains invalid UTF-8 bytes")
	}
}

func TestInjectCaveman_OpenAI(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "You are helpful."},
			map[string]any{"role": "user", "content": "Hello"},
		},
	}
	InjectCaveman(body, "openai", CavemanLite)

	msgs := body["messages"].([]any)
	sysMsg := msgs[0].(map[string]any)
	content := sysMsg["content"].(string)
	if !strings.Contains(content, "Respond tersely") {
		t.Error("expected caveman prompt appended to system message")
	}
	if !strings.Contains(content, "You are helpful.") {
		t.Error("expected original system content preserved")
	}
}

func TestInjectCaveman_NoSystemMessage(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "Hello"},
		},
	}
	InjectCaveman(body, "openai", CavemanFull)

	msgs := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages after injection, got %d", len(msgs))
	}
	sysMsg := msgs[0].(map[string]any)
	if sysMsg["role"] != "system" {
		t.Error("expected prepended system message")
	}
	content := sysMsg["content"].(string)
	if !strings.Contains(content, "caveman") {
		t.Error("expected caveman prompt in new system message")
	}
}

func TestInjectPonytail_OpenAI(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "Write code"},
		},
	}
	InjectPonytail(body, "openai", PonytailUltra)

	msgs := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	sysMsg := msgs[0].(map[string]any)
	content := sysMsg["content"].(string)
	if !strings.Contains(content, "lazy senior developer") {
		t.Error("expected ponytail prompt")
	}
}

func TestInjectCaveman_Claude(t *testing.T) {
	body := map[string]any{
		"system": "Be helpful.",
	}
	InjectCaveman(body, "anthropic", CavemanUltra)

	sys := body["system"].(string)
	if !strings.Contains(sys, "Be helpful.") {
		t.Error("expected original system preserved")
	}
	if !strings.Contains(sys, "ultra-terse") {
		t.Error("expected caveman ultra prompt")
	}
}

func TestInjectCaveman_Gemini(t *testing.T) {
	body := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []any{map[string]any{"text": "Be nice."}},
		},
	}
	InjectCaveman(body, "gemini", CavemanLite)

	sys := body["systemInstruction"].(map[string]any)
	parts := sys["parts"].([]any)
	if len(parts) != 2 {
		t.Fatalf("expected 2 parts, got %d", len(parts))
	}
	lastPart := parts[1].(map[string]any)
	if !strings.Contains(lastPart["text"].(string), "tersely") {
		t.Error("expected caveman prompt in gemini system parts")
	}
}

func TestInjectSystemPrompt_InvalidLevel(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "Hello"},
		},
	}
	// Invalid level should be a no-op
	InjectCaveman(body, "openai", "nonexistent")
	msgs := body["messages"].([]any)
	if len(msgs) != 1 {
		t.Error("expected no injection for invalid level")
	}
}

func TestAllCavemanLevelsExist(t *testing.T) {
	levels := []string{CavemanLite, CavemanFull, CavemanUltra, CavemanWenyanLite, CavemanWenyan, CavemanWenyanUltra}
	for _, l := range levels {
		if _, ok := CavemanPrompts[l]; !ok {
			t.Errorf("missing caveman prompt for level %q", l)
		}
	}
}

func TestAllPonytailLevelsExist(t *testing.T) {
	levels := []string{PonytailLite, PonytailFull, PonytailUltra}
	for _, l := range levels {
		if _, ok := PonytailPrompts[l]; !ok {
			t.Errorf("missing ponytail prompt for level %q", l)
		}
	}
}

func TestCompressMessages_SingleLineLargeContent(t *testing.T) {
	// Massive single line (e.g. minified JSON > 16KB)
	content := strings.Repeat("{\"key\": \"very large value that repeats over and over again\"},", 400)
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "tool", "content": content},
		},
	}
	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Errorf("expected positive savings for single-line large tool output, got %d", saved)
	}
	compressed := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(compressed, "characters omitted") {
		t.Errorf("expected 'characters omitted' marker, got %s", compressed)
	}
}

func TestCompressMessages_GeminiContents(t *testing.T) {
	var lines []string
	for i := range 300 {
		lines = append(lines, "gemini output line "+strconv.Itoa(i)+" "+strings.Repeat("x", 40))
	}
	content := strings.Join(lines, "\n")

	body := map[string]any{
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{
						"functionResponse": map[string]any{
							"name": "search",
							"response": map[string]any{
								"content": content,
							},
						},
					},
				},
			},
		},
	}
	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Errorf("expected positive savings for Gemini contents, got %d", saved)
	}
}

func TestInjectSystemPrompt_Idempotency(t *testing.T) {
	bodyOpenAI := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "You are helpful."},
		},
	}
	InjectCaveman(bodyOpenAI, "openai", CavemanLite)
	first := bodyOpenAI["messages"].([]any)[0].(map[string]any)["content"].(string)

	// Injecting again should be a no-op
	InjectCaveman(bodyOpenAI, "openai", CavemanLite)
	second := bodyOpenAI["messages"].([]any)[0].(map[string]any)["content"].(string)
	if first != second {
		t.Errorf("expected idempotent injection for OpenAI, but content changed: %s vs %s", first, second)
	}

	bodyClaude := map[string]any{
		"system": "Be concise.",
	}
	InjectPonytail(bodyClaude, "anthropic", PonytailLite)
	firstClaude := bodyClaude["system"].(string)
	InjectPonytail(bodyClaude, "anthropic", PonytailLite)
	secondClaude := bodyClaude["system"].(string)
	if firstClaude != secondClaude {
		t.Errorf("expected idempotent injection for Claude, but content changed")
	}

	bodyResponses := map[string]any{
		"instructions": "Be helpful.",
	}
	InjectCaveman(bodyResponses, "openai", CavemanLite)
	firstResp := bodyResponses["instructions"].(string)
	InjectCaveman(bodyResponses, "openai", CavemanLite)
	secondResp := bodyResponses["instructions"].(string)
	if firstResp != secondResp {
		t.Errorf("expected idempotent injection for instructions field, but content changed")
	}
}

func TestCleanAndCompactText(t *testing.T) {
	// 1. Test ANSI code stripping
	ansiText := "\x1b[32mPASS\x1b[0m tests/unit.test.ts\n\x1b[1;31mFAIL\x1b[0m tests/e2e.test.ts\x1b[?25h"
	cleanedAnsi := cleanAndCompactText(ansiText)
	if strings.Contains(cleanedAnsi, "\x1b[") {
		t.Errorf("expected ANSI codes to be stripped, got: %q", cleanedAnsi)
	}
	if !strings.Contains(cleanedAnsi, "PASS tests/unit.test.ts") {
		t.Errorf("expected clean text preserved, got: %q", cleanedAnsi)
	}

	// 2. Test multi-newline collapsing
	multiNL := "line 1\n\n\n\n\nline 2\n\n\nline 3"
	collapsed := cleanAndCompactText(multiNL)
	if strings.Contains(collapsed, "\n\n\n") {
		t.Errorf("expected redundant newlines to be collapsed, got: %q", collapsed)
	}
	if collapsed != "line 1\n\nline 2\n\nline 3" {
		t.Errorf("unexpected collapsed result: %q", collapsed)
	}

	// 3. Test JSON compaction
	prettyJSON := "{\n  \"status\": \"ok\",\n  \"data\": {\n    \"count\": 42,\n    \"items\": [\n      1,\n      2\n    ]\n  }\n}"
	compacted := cleanAndCompactText(prettyJSON)
	expected := `{"status":"ok","data":{"count":42,"items":[1,2]}}`
	if compacted != expected {
		t.Errorf("expected compacted JSON %q, got %q", expected, compacted)
	}
}

func TestCompressMessages_JSONCompactedWithoutTruncation(t *testing.T) {
	// A pretty-printed JSON of ~800 bytes with ~30 lines:
	// Larger than minCompressSize (500), but within 250 lines & 16KB.
	// It should be losslessly compacted into 1 line without any omitted marker.
	var builder strings.Builder
	builder.WriteString("[\n")
	for i := range 15 {
		builder.WriteString("  {\n")
		builder.WriteString("    \"id\": " + strconv.Itoa(i) + ",\n")
		builder.WriteString("    \"description\": \"this is a test entry with some padding\",\n")
		builder.WriteString("    \"active\": true\n")
		if i < 14 {
			builder.WriteString("  },\n")
		} else {
			builder.WriteString("  }\n")
		}
	}
	builder.WriteString("]\n")

	raw := builder.String()
	if len(raw) < 500 {
		t.Fatalf("test setup error: raw JSON must be > 500 bytes, got %d", len(raw))
	}

	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "tool", "content": raw},
		},
	}
	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Errorf("expected positive savings from JSON compaction, got %d", saved)
	}

	res := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(res, "omitted") {
		t.Errorf("expected lossless compaction WITHOUT truncation, but got omitted marker: %s", res)
	}
	if strings.Contains(res, "\n") {
		t.Errorf("expected single-line compacted JSON, but found newlines: %s", res)
	}
}

func TestCompressMessages_TurnAware_ProtectsLatestTurn(t *testing.T) {
	// Build 150 lines of tool content.
	// 150 lines is >80 lines (so historical turns will be truncated),
	// but <=250 lines (so the latest turn is protected and NOT truncated).
	var lines []string
	for i := range 150 {
		lines = append(lines, "content line "+strconv.Itoa(i)+" with padding text to exceed minimum size limit")
	}
	content150 := strings.Join(lines, "\n")

	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "fix bug"},
			map[string]any{"role": "assistant", "content": "running test"},
			map[string]any{"role": "tool", "content": content150}, // Turn 1 (Historical)
			map[string]any{"role": "assistant", "content": "reading file"},
			map[string]any{"role": "tool", "content": content150}, // Turn 2 (Latest active turn!)
		},
	}

	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Fatalf("expected savings from historical turn compression, got %d", saved)
	}

	msgs := body["messages"].([]any)
	histTool := msgs[2].(map[string]any)["content"].(string)
	latestTool := msgs[4].(map[string]any)["content"].(string)

	// Historical tool MUST be collapsed with the historical marker
	if !strings.Contains(histTool, "historical tool output omitted by Cyrene Gateway") {
		t.Errorf("expected historical tool to contain omission marker, got: %s", histTool)
	}

	// Latest tool MUST be preserved 100% intact without any truncation!
	if strings.Contains(latestTool, "omitted") {
		t.Errorf("latest active tool was incorrectly truncated: %s", latestTool)
	}
	if latestTool != content150 {
		t.Errorf("latest active tool content was altered, expected %d bytes, got %d bytes", len(content150), len(latestTool))
	}
}

func TestCompressMessages_TurnAware_AnthropicErrors(t *testing.T) {
	var lines []string
	for i := range 150 {
		lines = append(lines, "stack trace line "+strconv.Itoa(i)+" at github.com/arisvia/gateway/test.go:42")
	}
	errorContent := strings.Join(lines, "\n")

	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "is_error": true, "content": errorContent}, // Turn 1
				},
			},
			map[string]any{"role": "assistant", "content": "analyzing previous error"},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "is_error": true, "content": errorContent}, // Turn 2 (Latest!)
				},
			},
		},
	}

	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Fatalf("expected savings from historical error compression, got %d", saved)
	}

	msgs := body["messages"].([]any)
	histBlock := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)["content"].(string)
	latestBlock := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)["content"].(string)

	// Historical error is collapsed to save prompt tokens
	if !strings.Contains(histBlock, "historical tool output omitted by Cyrene Gateway") {
		t.Errorf("expected historical error to be collapsed, got: %s", histBlock)
	}

	// Latest error MUST NOT be collapsed so the agent can debug the current failure
	if strings.Contains(latestBlock, "omitted") {
		t.Errorf("latest active error was incorrectly truncated: %s", latestBlock)
	}
}

func TestCompressMessages_TurnAware_PanicTracePreserved(t *testing.T) {
	// A 300-line Go panic trace in the LATEST turn exceeds the active-turn line
	// threshold (250), so it would be middle-dropped unless the widened error
	// keyword whitelist (panic:/fatal:/exit status N/...) recognizes it first.
	var lines []string
	for i := range 300 {
		lines = append(lines, "goroutine "+strconv.Itoa(i)+" [running]: main.worker(0xdead) /src/app/main.go:42 +0x1c")
	}
	panicTrace := "panic: runtime error: invalid memory address or nil pointer dereference\n" + strings.Join(lines, "\n") + "\nexit status 2"

	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "run it"},
			map[string]any{"role": "assistant", "content": "running"},
			map[string]any{"role": "tool", "content": panicTrace}, // historical
			map[string]any{"role": "assistant", "content": "again"},
			map[string]any{"role": "tool", "content": panicTrace}, // latest active turn
		},
	}

	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Fatalf("expected historical panic trace to be collapsed, got savings %d", saved)
	}

	msgs := body["messages"].([]any)
	hist := msgs[2].(map[string]any)["content"].(string)
	latest := msgs[4].(map[string]any)["content"].(string)

	if !strings.Contains(hist, "historical tool output omitted by Cyrene Gateway") {
		t.Errorf("historical panic trace should be collapsed, got: %s", hist[:min(len(hist), 120)])
	}
	if latest != panicTrace {
		t.Errorf("latest-turn panic trace must be preserved byte-identical, expected %d bytes got %d", len(panicTrace), len(latest))
	}
}

func TestHasErrorKeywords_ActiveFailureMarkers(t *testing.T) {
	// The whitelist decides which latest-turn outputs are never compressed.
	// Missing a real failure marker is a semantic-loss bug; false positives only
	// skip compression, so the list is checked to cover the common toolchain
	// failure shapes.
	for _, s := range []string{
		"panic: runtime error: index out of range",
		"FATAL: database system is shut down",
		"some build output\nexit status 7\n",
		"tool exited with code 137",
		"bash: jq: command not found",
		"Permission denied (publickey)",
		"FAILED tests/test_api.py::test_create - assert 500 == 200",
		"Error: something went wrong",
		"Traceback (most recent call last):\n  File x",
	} {
		if !hasErrorKeywords(s) {
			t.Errorf("expected failure marker detection for: %q", s)
		}
	}
	for _, s := range []string{
		"all 42 tests passed",
		"0 failed, 0 errors",
		strings.Repeat("clean output line\n", 20),
	} {
		if hasErrorKeywords(s) {
			t.Errorf("expected benign output to pass through compression: %q", s)
		}
	}
}

func TestCompressMessages_GeminiFunctionResponse_ResultKey(t *testing.T) {
	var lines []string
	for i := range 400 {
		lines = append(lines, "line "+strconv.Itoa(i)+" of function result data with enough length")
	}
	content := strings.Join(lines, "\n")

	body := map[string]any{
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{
						"functionResponse": map[string]any{
							"name": "lookup",
							"response": map[string]any{
								"result": content,
							},
						},
					},
				},
			},
		},
	}

	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Fatalf("expected savings from Gemini functionResponse with result key, got %d", saved)
	}

	contents := body["contents"].([]any)
	part := contents[0].(map[string]any)["parts"].([]any)[0].(map[string]any)
	resp := part["functionResponse"].(map[string]any)["response"].(map[string]any)
	compressed := resp["result"].(string)
	if !strings.Contains(compressed, "lines omitted") {
		t.Errorf("expected omission marker in Gemini compressed result, got: %s", compressed)
	}
}

func TestCompressMessages_GeminiTypedSlices(t *testing.T) {
	var lines []string
	for i := range 300 {
		lines = append(lines, "antigravity output line "+strconv.Itoa(i)+" "+strings.Repeat("y", 40))
	}
	content := strings.Join(lines, "\n")
	// The antigravity envelope carries contents/parts as typed slices in
	// memory before marshaling; compression must not silently no-op there.
	body := map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{
				{"functionResponse": map[string]any{"name": "grep", "response": map[string]any{"content": content}}},
			}},
		},
	}
	saved := CompressMessages(body, true)
	if saved <= 0 {
		t.Fatalf("typed []map[string]any contents must compress, saved=%d", saved)
	}
}

func TestCompressMessages_LosslessLevel(t *testing.T) {
	// Even a >400-line output with ANSI escapes, extra blank lines, and pretty JSON
	// must be cleaned losslessly without inserting any omission marker.
	var lines []string
	for i := range 420 {
		lines = append(lines, "\x1b[32mline "+strconv.Itoa(i)+"\x1b[0m with extra content")
	}
	longOutput := strings.Join(lines, "\n\n\n")
	shortAnsi := "\x1b[31mERR\x1b[0m\n\n\nok"

	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "assistant", "content": "check"},
			map[string]any{"role": "tool", "content": longOutput},
			map[string]any{"role": "assistant", "content": "again"},
			map[string]any{"role": "tool", "content": shortAnsi},
		},
	}

	saved := CompressMessages(body, true, RTKLossless)
	if saved <= 0 {
		t.Fatalf("expected positive lossless savings, got %d", saved)
	}

	msgs := body["messages"].([]any)
	cleanedLong := msgs[1].(map[string]any)["content"].(string)
	cleanedShort := msgs[3].(map[string]any)["content"].(string)

	if strings.Contains(cleanedLong, "\x1b[") || strings.Contains(cleanedLong, "omitted") {
		t.Errorf("lossless mode must strip ANSI and never truncate, got snippet: %s", cleanedLong[:min(len(cleanedLong), 160)])
	}
	if !strings.Contains(cleanedLong, "line 419 with extra content") || !strings.Contains(cleanedLong, "line 210 with extra content") {
		t.Errorf("lossless mode dropped middle/tail lines")
	}
	if cleanedShort != "ERR\n\nok" {
		t.Errorf("lossless mode should also clean short tool output, got %q", cleanedShort)
	}
}

func TestCompressMessages_BalancedLevel(t *testing.T) {
	// 150 lines (historical) and 300 lines (active): both exceed aggressive thresholds
	// (80 / 250) but stay below balanced thresholds (200 / 500), so neither truncates.
	makeLines := func(n int) string {
		lines := make([]string, 0, n)
		for i := range n {
			lines = append(lines, "balanced line "+strconv.Itoa(i)+" padding padding padding")
		}
		return strings.Join(lines, "\n")
	}
	hist150 := makeLines(150)
	active300 := makeLines(300)
	overHist := makeLines(260)

	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "run"},
			map[string]any{"role": "assistant", "content": "step1"},
			map[string]any{"role": "tool", "content": hist150},
			map[string]any{"role": "assistant", "content": "step2"},
			map[string]any{"role": "tool", "content": overHist},
			map[string]any{"role": "assistant", "content": "step3"},
			map[string]any{"role": "tool", "content": active300},
		},
	}

	saved := CompressMessages(body, true, RTKBalanced)
	if saved <= 0 {
		t.Fatalf("expected balanced level to compress only >200-line historical item, got %d", saved)
	}

	msgs := body["messages"].([]any)
	if got := msgs[2].(map[string]any)["content"].(string); got != hist150 {
		t.Errorf("balanced level should preserve 150-line historical output")
	}
	if got := msgs[4].(map[string]any)["content"].(string); !strings.Contains(got, "historical tool output omitted by Cyrene Gateway") {
		t.Errorf("balanced level should truncate >200-line historical output, got %q", got[:min(len(got), 120)])
	}
	if got := msgs[6].(map[string]any)["content"].(string); got != active300 {
		t.Errorf("balanced level should preserve 300-line active output")
	}
}

func TestCompressMessages_ResponsesInput(t *testing.T) {
	makeLines := func(prefix string, n int) string {
		lines := make([]string, 0, n)
		for i := range n {
			lines = append(lines, prefix+" line "+strconv.Itoa(i)+" padding padding padding")
		}
		return strings.Join(lines, "\n")
	}

	histOut := makeLines("hist", 120)     // >80 lines historical -> compressed
	activeOK := makeLines("active", 120)  // <=250 lines active -> preserved
	activeErr := makeLines("panic:", 300) // active error -> preserved even >250

	body := map[string]any{
		"input": []any{
			map[string]any{"type": "function_call", "call_id": "c1", "name": "bash", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": histOut},
			map[string]any{"type": "function_call", "call_id": "c2", "name": "bash", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "c2", "output": activeOK},
			map[string]any{"type": "function_call_output", "call_id": "c3", "output": []any{
				map[string]any{"type": "input_text", "text": activeErr},
			}},
		},
	}

	saved := CompressMessages(body, true, RTKAggressive)
	if saved <= 0 {
		t.Fatalf("expected positive savings for Responses input function_call_output, got %d", saved)
	}
	in := body["input"].([]any)
	if got := in[1].(map[string]any)["output"].(string); !strings.Contains(got, "historical tool output omitted by Cyrene Gateway") {
		t.Errorf("historical function_call_output must be compressed, got %q", got[:min(len(got), 120)])
	}
	if got := in[3].(map[string]any)["output"].(string); got != activeOK {
		t.Errorf("active function_call_output <=250 lines must stay intact")
	}
	if got := in[4].(map[string]any)["output"].([]any)[0].(map[string]any)["text"].(string); got != activeErr {
		t.Errorf("active failing function_call_output must stay intact")
	}
	// Lossless level on Responses input strips ANSI without truncating
	ansiLines := "\x1b[32mok\x1b[0m\n\n\n" + histOut
	losslessBody := map[string]any{
		"input": []any{
			map[string]any{"type": "function_call", "call_id": "c1", "name": "run", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": ansiLines},
			map[string]any{"role": "assistant", "content": "next"},
		},
	}
	if s := CompressMessages(losslessBody, true, RTKLossless); s <= 0 {
		t.Fatalf("expected lossless cleanup savings on Responses input, got %d", s)
	}
	losslessOut := losslessBody["input"].([]any)[1].(map[string]any)["output"].(string)
	if strings.Contains(losslessOut, "\x1b[") || strings.Contains(losslessOut, "omitted") {
		t.Errorf("lossless Responses cleanup must strip ANSI without omitting lines")
	}
}

// TestCompressMessages_ResponsesReadToolExempt pins the read-tool exemption in
// its own body: appending a function_call to the test above would move the
// lastAssistantIdx turn boundary and make every earlier output historical.
func TestCompressMessages_ResponsesReadToolExempt(t *testing.T) {
	readOut := strings.Repeat("file line padding padding padding\n", 300)
	body := map[string]any{
		"input": []any{
			map[string]any{"type": "function_call", "call_id": "r1", "name": "read_file", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "r1", "output": readOut},
		},
	}
	CompressMessages(body, true, RTKAggressive)
	got := body["input"].([]any)[1].(map[string]any)["output"].(string)
	if got != readOut {
		t.Errorf("read_file output must stay byte-identical so a later Edit still matches")
	}
}
