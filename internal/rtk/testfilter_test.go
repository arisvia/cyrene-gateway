package rtk

import (
	"encoding/json"
	"strings"
	"testing"
)

// pad makes a string comfortably larger than minCompressSize so the size gates
// in compressText and filterTestOutput do not short-circuit the case.
func pad(prefix string, n int) string {
	var sb strings.Builder
	for range n {
		sb.WriteString(prefix)
		sb.WriteString(" padding padding padding padding\n")
	}
	return sb.String()
}

func TestIsReadToolName(t *testing.T) {
	for _, name := range []string{"read", "Read", "read_file", "READ_FILE", "view", "view_file", "cat", "notebook_read"} {
		if !isReadToolName(name) {
			t.Errorf("expected %q to be a read tool", name)
		}
	}
	// Prefix matching would swallow unrelated tools and silently disable
	// compression for them, so these must NOT match.
	for _, name := range []string{"read_url", "readme_render", "viewer", "catch", "bash", "grep", "write", "edit", ""} {
		if isReadToolName(name) {
			t.Errorf("expected %q not to be a read tool", name)
		}
	}
}

func TestOpenAIReadToolExemptByCallID(t *testing.T) {
	readOut := pad("file line", 300)
	bashOut := pad("log line", 300)

	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "assistant",
				"tool_calls": []any{
					map[string]any{"id": "call_read", "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{}"}},
					map[string]any{"id": "call_bash", "type": "function", "function": map[string]any{"name": "bash", "arguments": "{}"}},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_read", "content": readOut},
			map[string]any{"role": "tool", "tool_call_id": "call_bash", "content": bashOut},
		},
	}

	saved := CompressMessages(body, true, RTKAggressive)
	if saved <= 0 {
		t.Fatal("expected the bash result to still be compressed")
	}
	msgs := body["messages"].([]any)
	if got := msgs[1].(map[string]any)["content"].(string); got != readOut {
		t.Errorf("read_file result must stay byte-identical, got %d bytes vs %d", len(got), len(readOut))
	}
	if got := msgs[2].(map[string]any)["content"].(string); got == bashOut {
		t.Error("bash result should have been compressed")
	}
}

func TestAnthropicReadToolExemptByToolUseID(t *testing.T) {
	readOut := pad("file line", 300)
	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "toolu_read", "name": "Read", "input": map[string]any{}},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "toolu_read", "content": readOut},
				},
			},
		},
	}

	CompressMessages(body, true, RTKAggressive)
	got := body["messages"].([]any)[1].(map[string]any)["content"].([]any)[0].(map[string]any)["content"].(string)
	if got != readOut {
		t.Errorf("Anthropic Read result must stay byte-identical")
	}
}

func TestGeminiReadToolExemptByName(t *testing.T) {
	readOut := pad("file line", 300)
	body := map[string]any{
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{"functionResponse": map[string]any{
						"name":     "read_file",
						"response": map[string]any{"content": readOut},
					}},
				},
			},
		},
	}

	CompressMessages(body, true, RTKAggressive)
	got := body["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["content"].(string)
	if got != readOut {
		t.Errorf("Gemini read_file result must stay byte-identical")
	}
}

func TestUnknownToolIDStillCompresses(t *testing.T) {
	// A result whose id has no matching assistant call must not be exempted:
	// doing so on a guess would silently disable compression everywhere.
	out := pad("log line", 300)
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "tool", "tool_call_id": "orphan", "content": out},
		},
	}
	if saved := CompressMessages(body, true, RTKAggressive); saved <= 0 {
		t.Error("an orphan tool result should still be compressed")
	}
}

// goTestJSONLine builds one `go test -json` record.
func goTestJSONLine(action, pkg, test, output string) string {
	rec := map[string]any{"Action": action, "Package": pkg}
	if test != "" {
		rec["Test"] = test
	}
	if output != "" {
		rec["Output"] = output
	}
	b, _ := json.Marshal(rec)
	return string(b)
}

func TestFilterGoTestJSON_KeepsFailuresDropsPasses(t *testing.T) {
	var lines []string
	lines = append(lines, goTestJSONLine("run", "example.com/pkg", "TestAlpha", ""))
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "TestAlpha", "=== RUN   TestAlpha\n"))
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "TestAlpha", "    alpha_test.go:12: want 3, got 4\n"))
	lines = append(lines, goTestJSONLine("fail", "example.com/pkg", "TestAlpha", ""))
	lines = append(lines, goTestJSONLine("pass", "example.com/pkg", "TestBeta", ""))
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "TestBeta", "=== RUN   TestBeta\n"))
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "TestBeta", "    beta_test.go:20: all good\n"))
	lines = append(lines, goTestJSONLine("pass", "example.com/pkg", "", ""))
	// Padding so the size gate does not reject the fixture.
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "", strings.Repeat("noise noise noise\n", 60)))
	raw := strings.Join(lines, "\n")

	out, ok := filterGoTestJSON(raw)
	if !ok {
		t.Fatal("expected the filter to apply")
	}
	if !strings.Contains(out, "FAIL example.com/pkg") {
		t.Errorf("failing package must be named, got:\n%s", out)
	}
	if !strings.Contains(out, "alpha_test.go:12: want 3, got 4") {
		t.Errorf("the failing assertion must survive verbatim, got:\n%s", out)
	}
	if strings.Contains(out, "beta_test.go:20") {
		t.Errorf("passing test output must be dropped, got:\n%s", out)
	}
	if strings.Contains(out, "=== RUN   TestBeta") {
		t.Errorf("passing test run header must be dropped, got:\n%s", out)
	}
}

func TestFilterGoTestJSON_KeepsBuildErrors(t *testing.T) {
	var lines []string
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "", "# example.com/pkg\n"))
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "", "./main.go:5:2: undefined: foo\n"))
	lines = append(lines, goTestJSONLine("fail", "example.com/pkg", "", "FAIL\texample.com/pkg [build failed]\n"))
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "", strings.Repeat("pad pad pad\n", 60)))
	raw := strings.Join(lines, "\n")

	out, ok := filterGoTestJSON(raw)
	if !ok {
		t.Fatal("expected the filter to apply to a build failure")
	}
	if !strings.Contains(out, "undefined: foo") {
		t.Errorf("build error must survive verbatim, got:\n%s", out)
	}
}

func TestFilterGoTestJSON_AllGreenIsNotAFilter(t *testing.T) {
	var lines []string
	lines = append(lines, goTestJSONLine("pass", "example.com/pkg", "TestAlpha", ""))
	lines = append(lines, goTestJSONLine("pass", "example.com/pkg", "", ""))
	lines = append(lines, goTestJSONLine("output", "example.com/pkg", "", strings.Repeat("pad pad pad\n", 60)))
	raw := strings.Join(lines, "\n")

	// A green run has nothing to preserve; returning a filtered empty string
	// would make the agent think the stream was truncated.
	if _, ok := filterGoTestJSON(raw); ok {
		t.Error("an all-pass run must not be filtered")
	}
}

func TestFilterPytest_KeepsFailureSectionAndSummary(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("============================= test session starts ==============================\n")
	sb.WriteString("collected 3 items\n")
	sb.WriteString(pad("tests/test_a.py PASSED", 40))
	sb.WriteString("\n=================================== FAILURES ===================================\n")
	sb.WriteString("_________________________________ test_divide __________________________________\n")
	sb.WriteString("\n    def test_divide():\n")
	sb.WriteString(">       assert divide(1, 0) == 1\n")
	sb.WriteString("E       ZeroDivisionError: division by zero\n")
	sb.WriteString("\ntests/test_b.py:14: ZeroDivisionError\n")
	sb.WriteString("=========================== short test summary info ============================\n")
	sb.WriteString("FAILED tests/test_b.py::test_divide - ZeroDivisionError\n")
	sb.WriteString("========================= 1 failed, 2 passed in 1.23s ==========================\n")

	out, ok := filterPytest(sb.String())
	if !ok {
		t.Fatal("expected the pytest filter to apply")
	}
	for _, want := range []string{
		"FAILURES",
		"assert divide(1, 0) == 1",
		"ZeroDivisionError: division by zero",
		"tests/test_b.py:14",
		"1 failed, 2 passed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q to survive, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "tests/test_a.py PASSED") {
		t.Errorf("passing progress lines must be dropped, got:\n%s", out)
	}
}

func TestFilterTestOutput_IgnoresNonTestOutput(t *testing.T) {
	// Source code, JSON payloads and prose must fall through untouched; a test
	// filter applied to them would delete real content.
	for _, text := range []string{
		pad("func main() {", 100),
		`{"status":"ok","data":{"items":[1,2,3],"nested":{"deep":true}}}` + strings.Repeat(" ", 600),
		pad("The quick brown fox", 100),
	} {
		if _, ok := filterTestOutput(text); ok {
			t.Errorf("non-test output must not be filtered: %.60q", text)
		}
	}
}

func TestFilterTestOutput_SkipsTinyOutput(t *testing.T) {
	tiny := "=== 1 failed in 0.1s ==="
	if _, ok := filterTestOutput(tiny); ok {
		t.Error("output below minCompressSize must not be filtered")
	}
}

func TestCompressText_AppliesTestFilter(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 40; i++ {
		sb.WriteString(goTestJSONLine("pass", "example.com/pkg", "TestX", ""))
	}
	sb.WriteString(goTestJSONLine("output", "example.com/pkg", "TestFail", "    x_test.go:9: boom\n"))
	sb.WriteString(goTestJSONLine("fail", "example.com/pkg", "TestFail", ""))

	out := compressText(sb.String(), false, RTKAggressive)
	if !strings.Contains(out, "x_test.go:9: boom") {
		t.Errorf("failure detail must survive compression, got:\n%s", out)
	}
	if strings.Contains(out, "omitted") {
		t.Errorf("the structural filter should replace head/tail truncation, got:\n%s", out)
	}
}

func TestNormalizeControlChars_CarriageReturnRedraw(t *testing.T) {
	// A progress bar redraws one line repeatedly; only the final frame is what
	// the user saw, so intermediate frames must not survive as separate lines.
	in := "downloading  10%\rdownloading  50%\rdownloading 100%\ndone\n"
	out := normalizeControlChars(in)
	if strings.Contains(out, "\r") {
		t.Errorf("carriage returns must be resolved, got %q", out)
	}
	if !strings.Contains(out, "downloading 100%") {
		t.Errorf("final frame must survive, got %q", out)
	}
	if strings.Contains(out, "downloading  10%") {
		t.Errorf("intermediate frames must be dropped, got %q", out)
	}
}

func TestNormalizeControlChars_OSCSequence(t *testing.T) {
	in := "\x1b]0;window title\x07real content here\n"
	out := normalizeControlChars(in)
	if strings.Contains(out, "window title") {
		t.Errorf("OSC payload must be stripped, got %q", out)
	}
	if !strings.Contains(out, "real content here") {
		t.Errorf("content must survive, got %q", out)
	}
}

func TestNormalizeControlChars_TrailingBlanks(t *testing.T) {
	in := "content\n\n\n   \n\n"
	out := normalizeControlChars(in)
	if strings.HasSuffix(out, "\n") {
		t.Errorf("trailing blank lines must be trimmed, got %q", out)
	}
}

func TestNormalizeControlChars_LeavesCleanTextAlone(t *testing.T) {
	// Only the trailing blank/newline run is trimmed; the body must be untouched.
	in := "plain text\nwith lines"
	if out := normalizeControlChars(in); out != in {
		t.Errorf("clean text must be untouched, got %q", out)
	}
	// A single trailing newline is a boundary, not a blank line to discard:
	// trimming it is what the function is specified to do, so assert it does.
	if out := normalizeControlChars("plain text\n"); out != "plain text" {
		t.Errorf("trailing newline must be trimmed, got %q", out)
	}
}

// TestNormalizeControlChars_CRLFIsNotARedraw pins the bug that made a Windows
// file listing collapse to an empty string: the old `[^\n]*\r` regex treated the
// CR of every CRLF as an overwrite and deleted the whole line's content.
func TestNormalizeControlChars_CRLFIsNotARedraw(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"pure CRLF survives byte for byte", "a\r\nb\r\nc\r\n", "a\r\nb\r\nc"},
		{"windows paths survive", "C:\\a\\f.txt\r\nC:\\b\\o.txt\r\n", "C:\\a\\f.txt\r\nC:\\b\\o.txt"},
		{"mixed LF and CRLF", "a\r\nb\nc\r\n", "a\r\nb\nc"},
		{"progress redraw still collapses", "10%\r50%\r100%\n", "100%"},
		{"bare CR mid line still collapses", "a\rb", "b"},
		{"redraw before CRLF keeps the ending", "old\rnew\r\nnext\r\n", "new\r\nnext"},
		{"multiple redraws before CRLF", "1\r2\r3\r\nz\r\n", "3\r\nz"},
		{"lone trailing CR is trimmed", "text\r", "text"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := normalizeControlChars(c.in)
			if got != c.want {
				t.Errorf("normalizeControlChars(%q) = %q, want %q", c.in, got, c.want)
			}
			if got == "" && c.want != "" {
				t.Errorf("content was lost entirely")
			}
		})
	}
}

func TestCleanAndCompactText_StillStripsAnsiAndCompactsJSON(t *testing.T) {
	// The normalization pass runs first; it must not break the existing
	// lossless guarantees.
	ansi := "\x1b[32mPASS\x1b[0m tests/unit.test.ts\n\x1b[1;31mFAIL\x1b[0m tests/e2e.test.ts\x1b[?25h"
	cleaned := cleanAndCompactText(ansi)
	if strings.Contains(cleaned, "\x1b[") {
		t.Errorf("ANSI must still be stripped, got %q", cleaned)
	}
	if !strings.Contains(cleaned, "PASS tests/unit.test.ts") {
		t.Errorf("content must survive, got %q", cleaned)
	}

	pretty := "{\n  \"status\": \"ok\",\n  \"data\": {\n    \"count\": 42\n  }\n}"
	if got := cleanAndCompactText(pretty); got != `{"status":"ok","data":{"count":42}}` {
		t.Errorf("JSON compaction regressed, got %q", got)
	}

	multi := "line 1\n\n\n\n\nline 2"
	if got := cleanAndCompactText(multi); got != "line 1\n\nline 2" {
		t.Errorf("newline collapse regressed, got %q", got)
	}
}

func TestCompressMessages_NormalizesControlCharsInToolResult(t *testing.T) {
	noisy := "progress 10%\rprogress 100%\n" + pad("log line", 40)
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "tool", "tool_call_id": "x", "content": noisy},
		},
	}
	CompressMessages(body, true, RTKLossless)
	got := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(got, "\r") {
		t.Errorf("carriage returns must be normalized in the pipeline, got %q", got)
	}
}

// TestFilterGoTestJSON_RealBuildFailureShape pins the bug where skipping
// records without a Package field deleted every compiler error: real
// `go test -json` emits build diagnostics as ImportPath + build-output.
func TestFilterGoTestJSON_RealBuildFailureShape(t *testing.T) {
	raw := strings.Join([]string{
		`{"ImportPath":"pkg [pkg.test]","Action":"build-output","Output":"# pkg [pkg.test]\n"}`,
		`{"ImportPath":"pkg [pkg.test]","Action":"build-output","Output":"x_test.go:5:28: undefined: undefinedFunc\n"}`,
		`{"ImportPath":"pkg","Action":"build-fail"}`,
		`{"Action":"start","Package":"pkg"}`,
		`{"Action":"output","Package":"pkg","Output":"FAIL\tpkg [build failed]\n"}`,
		`{"Action":"fail","Package":"pkg","FailedBuild":"pkg [pkg.test]"}`,
		`{"Action":"output","Package":"pkg","Output":"` + strings.Repeat("noise ", 100) + `"}`,
	}, "\n")

	out, ok := filterGoTestJSON(raw)
	if !ok {
		t.Fatal("expected the filter to apply")
	}
	for _, want := range []string{"undefined: undefinedFunc", "x_test.go:5:28", "BUILD FAILED"} {
		if !strings.Contains(out, want) {
			t.Errorf("lost %q, got:\n%s", want, out)
		}
	}
}

// TestFilterGoTestJSON_UnresolvedTestKeepsOutput pins the timeout / os.Exit(1)
// shape: the package fails without any per-test fail record, so requiring one
// deleted the panic message, the goroutine dump and the only clue line.
func TestFilterGoTestJSON_UnresolvedTestKeepsOutput(t *testing.T) {
	raw := strings.Join([]string{
		`{"Action":"run","Package":"pkg","Test":"TestHang"}`,
		`{"Action":"output","Package":"pkg","Test":"TestHang","Output":"=== RUN   TestHang\n"}`,
		`{"Action":"output","Package":"pkg","Test":"TestHang","Output":"panic: test timed out after 2s\n"}`,
		`{"Action":"output","Package":"pkg","Test":"TestHang","Output":"\trunning tests:\n"}`,
		`{"Action":"output","Package":"pkg","Test":"TestHang","Output":"goroutine 18 [running]:\n"}`,
		`{"Action":"output","Package":"pkg","Test":"TestExit","Output":"about to crash: bad config path /etc/foo\n"}`,
		`{"Action":"pass","Package":"pkg","Test":"TestOk"}`,
		`{"Action":"output","Package":"pkg","Test":"TestOk","Output":"    ok_test.go:9: all good\n"}`,
		`{"Action":"output","Package":"pkg","Output":"FAIL\tpkg\t2.026s\n"}`,
		`{"Action":"fail","Package":"pkg","Elapsed":2.026}`,
		`{"Action":"output","Package":"pkg","Output":"` + strings.Repeat("noise ", 100) + `"}`,
	}, "\n")

	out, ok := filterGoTestJSON(raw)
	if !ok {
		t.Fatal("expected the filter to apply")
	}
	for _, want := range []string{
		"panic: test timed out after 2s",
		"running tests:",
		"goroutine 18 [running]:",
		"about to crash: bad config path /etc/foo",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lost %q, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "all good") {
		t.Errorf("passing test output must still be dropped, got:\n%s", out)
	}
}

// TestLooksLikeTestOutput_RejectsLogsQuotingABanner pins the false positive that
// destroyed non-test output: a counts banner alone used to pass the gate, and
// filterPytest then kept only that banner, deleting every other line.
func TestLooksLikeTestOutput_RejectsLogsQuotingABanner(t *testing.T) {
	notTestRuns := []string{
		"2026-12-09T09:00:04Z ERROR shard 7f3a9d failed: connection reset by peer\n" +
			"========================= 2 failed, 8 passed in 3.21s ==========================\n" +
			"2026-12-09T09:00:05Z INFO  worker pool drained, exit 0\n",
		"The migration notes say 3 failed jobs were retried and 12 passed",
		"INFO batch finished: 4 failed, 96 passed",
		"// TODO: 2 failing tests remain",
		"X-Stats: 5 failed 5 passed",
	}
	for _, text := range notTestRuns {
		if looksLikeTestOutput(text) {
			t.Errorf("log/prose must not be treated as a test run: %.80q", text)
		}
		if _, ok := filterTestOutput(text); ok {
			t.Errorf("filter must not apply to: %.80q", text)
		}
	}
}

// TestFilterPytest_KeepsShortSummaryAndInnerBanners pins two data-loss bugs:
// the short-test-summary block was discarded, and any "===== x =====" line inside
// captured stdout was treated as a section boundary, truncating the failure.
func TestFilterPytest_KeepsShortSummaryAndInnerBanners(t *testing.T) {
	raw := strings.Join([]string{
		"============================= test session starts ==============================",
		"platform win32 -- Python 3.15.0",
		"collected 3 items",
		pad("tests/test_a.py PASSED", 40),
		"=================================== FAILURES ===================================",
		"_________________________________ test_divide __________________________________",
		"    def test_divide():",
		">       assert divide(1, 0) == 1",
		"E       ZeroDivisionError: division by zero",
		"captured stdout:",
		"========== server boot log ==========",
		"listening on :8080",
		"E AssertionError: banner content must survive",
		"=========================== short test summary info ============================",
		"FAILED tests/test_b.py::test_divide - ZeroDivisionError: division by zero",
		"ERROR tests/test_c.py::test_db - fixture 'db' not found",
		"========================= 1 failed, 2 passed in 1.23s ==========================",
	}, "\n")

	out, ok := filterPytest(raw)
	if !ok {
		t.Fatal("expected the pytest filter to apply")
	}
	for _, want := range []string{
		"ZeroDivisionError: division by zero",
		"server boot log",
		"listening on :8080",
		"banner content must survive",
		"FAILED tests/test_b.py::test_divide",
		"ERROR tests/test_c.py::test_db",
		"1 failed, 2 passed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lost %q, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "tests/test_a.py PASSED") {
		t.Errorf("passing progress must be dropped, got:\n%s", out)
	}
	// The counts banner must appear exactly once, not once per pass over the text.
	if n := strings.Count(out, "1 failed, 2 passed"); n != 1 {
		t.Errorf("summary banner emitted %d times, want 1", n)
	}
}

// TestFilterPytest_QuietNoTraceback pins `pytest -q --tb=no`, whose entire output
// is the short-summary block plus a counts banner. Losing it leaves the agent
// with no failing test id at all.
func TestFilterPytest_QuietNoTraceback(t *testing.T) {
	raw := strings.Join([]string{
		"=========================== short test summary info ============================",
		"FAILED tests/test_b.py::test_divide - ZeroDivisionError: division by zero",
		"FAILED tests/test_d.py::test_parse - ValueError: bad token",
		"========================= 2 failed, 5 passed in 0.42s ==========================",
	}, "\n")

	out, ok := filterPytest(raw)
	if !ok {
		t.Fatal("expected the pytest filter to apply to a quiet run")
	}
	for _, want := range []string{"test_divide", "test_parse", "2 failed, 5 passed"} {
		if !strings.Contains(out, want) {
			t.Errorf("lost %q, got:\n%s", want, out)
		}
	}
}

// TestIsReadToolName_ClientSpellings pins the names real clients send. A miss
// here is the Edit-mismatch failure the exemption exists to prevent, so the
// CamelCase and MCP-namespaced forms matter as much as the snake_case ones.
//
// The MCP server segment is deliberately not enumerated: an operator can name
// the server anything, and listing one literal left every other server's read
// tool compressible.
func TestIsReadToolName_ClientSpellings(t *testing.T) {
	for _, name := range []string{
		"NotebookRead",    // Claude Code
		"read_many_files", // Gemini CLI
		"readManyFiles",   // Gemini CLI, camel variant
		"mcp__filesystem__read_file",
		"mcp__filesystem__read_text_file",
		"mcp__filesystem__read_multiple_files",
		"mcp__filesystem__read_media_file",
		// Other server names an operator may have configured.
		"mcp__fs__read_file",
		"mcp__files__read_text_file",
		"mcp__workspace__read_multiple_files",
		"mcp__my_server__read_file",
		"MCP__Filesystem__Read_File",
	} {
		if !isReadToolName(name) {
			t.Errorf("expected %q to be exempt", name)
		}
	}
	// An MCP tool that writes, and a namespaced tool that is not a file view,
	// must stay compressible — exempting them would silently disable compression
	// for the largest outputs.
	for _, name := range []string{
		"mcp__filesystem__write_file",
		"mcp__filesystem__edit_file",
		"mcp__filesystem__move_file",
		"mcp__github__search_code",
		"mcp__fs__read_url",
		// Not a namespace: a single underscore is an ordinary tool name.
		"mcp_filesystem_read_file",
		// Empty or malformed namespace segments.
		"mcp__read_file",
		"mcp____read_file",
		"mcp__filesystem__",
	} {
		if isReadToolName(name) {
			t.Errorf("expected %q NOT to be exempt", name)
		}
	}
}

// TestAnthropicToolResultNameFallback pins the case where the assistant turn was
// trimmed or dropped by a proxy: the tool_result's tool_use_id matches nothing,
// so only its own name can identify it as a file view.
func TestAnthropicToolResultNameFallback(t *testing.T) {
	readOut := pad("file line", 300)
	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "orphan_id",
						"name":        "read_file",
						"content":     readOut,
					},
				},
			},
		},
	}
	CompressMessages(body, true, RTKAggressive)
	got := body["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["content"].(string)
	if got != readOut {
		t.Errorf("a tool_result naming a read tool must stay byte-identical even with no matching tool_use")
	}
}

// TestGeminiNestedResponseName pins the envelope that nests the function name
// under response rather than on the functionResponse itself.
func TestGeminiNestedResponseName(t *testing.T) {
	readOut := pad("file line", 300)
	body := map[string]any{
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{"functionResponse": map[string]any{
						"response": map[string]any{"name": "read_file", "content": readOut},
					}},
				},
			},
		},
	}
	CompressMessages(body, true, RTKAggressive)
	got := body["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["content"].(string)
	if got != readOut {
		t.Errorf("a functionResponse naming a read tool under response must stay byte-identical")
	}
}

// TestFilterNotRejectedForGrowing pins that a filter rewrite longer than the raw
// NDJSON is still applied. Rejecting it on size handed the text to head/tail
// truncation, which is exactly the failure detail the filter protects.
func TestFilterNotRejectedForGrowing(t *testing.T) {
	// Minimal failing stream: the synthesized headers can exceed the raw bytes.
	raw := strings.Join([]string{
		`{"Action":"run","Package":"p","Test":"T"}`,
		`{"Action":"output","Package":"p","Test":"T","Output":"x_test.go:1: boom\n"}`,
		`{"Action":"fail","Package":"p","Test":"T"}`,
		`{"Action":"fail","Package":"p"}`,
		`{"Action":"output","Package":"p","Output":"` + strings.Repeat("n", 500) + `"}`,
	}, "\n")
	out := compressText(raw, false, RTKAggressive)
	if !strings.Contains(out, "x_test.go:1: boom") {
		t.Errorf("failure detail must survive even when the rewrite grows, got:\n%s", out)
	}
	if strings.Contains(out, "omitted") {
		t.Errorf("the filter result must not be handed to truncation, got:\n%s", out)
	}
}

// TestNormalizeControlChars_NonCSIEscape pins the gate bug: keying on "\x1b]"
// alone left ESC N / ESC = sequences in the text.
func TestNormalizeControlChars_NonCSIEscape(t *testing.T) {
	in := "\x1bNcharset switch\nreal content\n"
	out := normalizeControlChars(in)
	if strings.Contains(out, "\x1b") {
		t.Errorf("non-CSI escape must be stripped, got %q", out)
	}
	if !strings.Contains(out, "real content") {
		t.Errorf("content must survive, got %q", out)
	}
}

// TestFilterPytest_InternalBannerDoesNotTruncateFailure pins the worst
// data-loss bug this filter had: a FAILURES section was closed by any line
// matching the counts banner or the known-section allowlist, and captured stdout
// routinely contains banners of its own. "===== 0 errors =====",
// "===== server errors =====" and "===== warnings summary =====" all closed the
// section, deleting the root-cause line and the assertion location that
// followed them — the exact evidence the filter exists to preserve.
func TestFilterPytest_InternalBannerDoesNotTruncateFailure(t *testing.T) {
	for _, banner := range []string{
		"========== server errors ==========",
		"===== 0 errors =====",
		"===== test skipped =====",
		"===== warnings summary =====",
		"===== 3 passed =====",
	} {
		t.Run(banner, func(t *testing.T) {
			raw := strings.Join([]string{
				"============================= test session starts ==============================",
				"platform win32 -- Python 3.15.0",
				"collected 2 items",
				"=================================== FAILURES ===================================",
				">       assert boot() == 0",
				"E       assert 1 == 0",
				"captured stdout:",
				banner,
				"E       RuntimeError: port 8080 already in use",
				"tests/test_a.py:42: AssertionError",
				"========================= 1 failed, 1 passed in 1.23s ==========================",
			}, "\n")

			out, ok := filterPytest(raw)
			if !ok {
				t.Fatal("expected the pytest filter to apply")
			}
			for _, want := range []string{
				"port 8080 already in use",
				"tests/test_a.py:42",
				"assert 1 == 0",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("lost %q to the inner banner, got:\n%s", want, out)
				}
			}
		})
	}
}

// TestLooksLikeTestOutput_RejectsLogsQuotingAFailureBanner pins the other half of
// the gate: a FAILURES banner on its own used to open the filter, so a deploy log
// or CI job log that quoted an old pytest result lost every line above it.
func TestLooksLikeTestOutput_RejectsLogsQuotingAFailureBanner(t *testing.T) {
	for name, text := range map[string]string{
		"deploy log quoting a banner": strings.Join([]string{
			"2026-12-10 09:00 Starting deploy",
			"2026-12-10 09:01 Config loaded /etc/foo.yaml",
			"2026-12-10 09:02 WARNING retrying upstream 1/3",
			"=================================== FAILURES ===================================",
			"old detail",
			"========================= 1 failed, 2 passed in 1.23s =========================",
		}, "\n"),
		"log with a plugins setting": "plugins: [webpack, babel]\n========== 12 passed ==========\nreal log line\n",
		"RST heading":                "Title\n=====\n\nFAILURES\n\n=====\n\nreal document body\n",
		"single rootdir line":        "rootdir: /srv/app\nreal log line\n",
	} {
		t.Run(name, func(t *testing.T) {
			if looksLikeTestOutput(text) {
				t.Errorf("must not pass the gate: %.80q", text)
			}
			if _, ok := filterTestOutput(text); ok {
				t.Errorf("must not be filtered: %.80q", text)
			}
		})
	}
}

// TestFilterGoTestJSON_RepeatedTestKeepsEarlierFailure pins the -count=N / retry
// shape: a single verdict slot let a later pass erase an earlier failure, so a
// flaky test's first failure output vanished while the package still reported
// FAIL.
func TestFilterGoTestJSON_RepeatedTestKeepsEarlierFailure(t *testing.T) {
	raw := strings.Join([]string{
		`{"Action":"run","Package":"p","Test":"TestFlaky"}`,
		`{"Action":"output","Package":"p","Test":"TestFlaky","Output":"    flaky_test.go:9: want 3 got 4\n"}`,
		`{"Action":"fail","Package":"p","Test":"TestFlaky"}`,
		`{"Action":"run","Package":"p","Test":"TestFlaky"}`,
		`{"Action":"output","Package":"p","Test":"TestFlaky","Output":"    flaky_test.go:9: ok on retry\n"}`,
		`{"Action":"pass","Package":"p","Test":"TestFlaky"}`,
		`{"Action":"fail","Package":"p"}`,
	}, "\n")

	out, ok := filterGoTestJSON(raw)
	if !ok {
		t.Fatal("expected the filter to apply")
	}
	if !strings.Contains(out, "want 3 got 4") {
		t.Errorf("the earlier failure's evidence must survive a later pass, got:\n%s", out)
	}
}

// TestFilterGoTestJSON_TruncatedPackageKeepsOutput pins the shape a truncated
// tool result produces: a package that produced output but never reached a
// terminal verdict. Gating on "some package failed" dropped its panic and
// goroutine dump whenever an unrelated package happened to fail, and dropped the
// whole stream when none did.
func TestFilterGoTestJSON_TruncatedPackageKeepsOutput(t *testing.T) {
	raw := strings.Join([]string{
		`{"Action":"run","Package":"a","Test":"TestA"}`,
		`{"Action":"output","Package":"a","Test":"TestA","Output":"    a_test.go:5: want 3 got 4\n"}`,
		`{"Action":"fail","Package":"a","Test":"TestA"}`,
		`{"Action":"fail","Package":"a"}`,
		// Package b is cut off mid-run: output, no verdict, no package record.
		`{"Action":"run","Package":"b","Test":"TestB"}`,
		`{"Action":"output","Package":"b","Test":"TestB","Output":"panic: runtime error: nil map write\n"}`,
	}, "\n")

	out, ok := filterGoTestJSON(raw)
	if !ok {
		t.Fatal("expected the filter to apply")
	}
	if !strings.Contains(out, "nil map write") {
		t.Errorf("an unjudged package's panic must survive, got:\n%s", out)
	}
}

// TestFilterGoTestJSON_TruncatedStreamAloneIsNotDropped pins the same shape with
// no other failure anywhere: nothing in the stream says "fail", so the old gate
// reported a green run and handed the agent an empty result.
func TestFilterGoTestJSON_TruncatedStreamAloneIsNotDropped(t *testing.T) {
	raw := strings.Join([]string{
		`{"Action":"run","Package":"b","Test":"TestB"}`,
		`{"Action":"output","Package":"b","Test":"TestB","Output":"panic: runtime error: nil map write\n"}`,
	}, "\n")

	out, ok := filterGoTestJSON(raw)
	if !ok {
		t.Fatal("a truncated stream with output must still be filtered, not dropped")
	}
	if !strings.Contains(out, "nil map write") {
		t.Errorf("the panic must survive, got:\n%s", out)
	}
}

// TestFilterGoTestJSON_NoVerdictAndNoOutputIsNotNoise pins that a bare run record
// with neither a verdict nor output — a benchmark action, or a stream cut before
// the test printed anything — does not emit an empty INCOMPLETE header.
func TestFilterGoTestJSON_NoVerdictAndNoOutputIsNotNoise(t *testing.T) {
	raw := strings.Join([]string{
		`{"Action":"bench","Package":"p","Test":"BenchmarkFoo"}`,
		`{"Action":"run","Package":"p","Test":"TestB"}`,
		`{"Action":"output","Package":"p","Test":"TestB","Output":"    b_test.go:3: boom\n"}`,
		`{"Action":"fail","Package":"p"}`,
	}, "\n")

	out, _ := filterGoTestJSON(raw)
	if strings.Contains(out, "BenchmarkFoo") {
		t.Errorf("a record with no verdict and no output must not be emitted, got:\n%s", out)
	}
}

// TestNormalizeControlChars_CRCRLFKeepsContent pins the "\r\r\n" variant of the
// bug the CRLF fix closed: every line became a bare CR, and discarding what
// preceded it emptied the whole file. It applies at RTKLossless too, so it
// broke the level whose contract is lossless-only.
func TestNormalizeControlChars_CRCRLFKeepsContent(t *testing.T) {
	in := "line one\r\r\nline two\r\r\nline three\r\r\n"
	out := normalizeControlChars(in)
	if !strings.Contains(out, "line one") || !strings.Contains(out, "line two") || !strings.Contains(out, "line three") {
		t.Errorf("a \\r\\r\\n file must keep its content, got %q", out)
	}
	if strings.TrimSpace(out) == "" {
		t.Errorf("content was lost entirely")
	}
}
