package rtk

// Test-runner output filters and the read-tool exemption.
//
// Both exist for the same reason: compression that changes bytes the agent is
// about to act on is worse than no compression at all. A test summary that drops
// a failing assertion, or a Read result that no longer matches the file on disk,
// turns a token saving into a wrong edit or a missed failure.

import (
	"encoding/json"
	"regexp"
	"strings"
)

// readToolNames are the tool names whose output is a verbatim view of bytes on
// disk. Compressing one makes a later Edit fail to match (the agent re-reads,
// gets the compressed text back, and searches for a string that is not there),
// so these results are never touched at any level.
//
// Matching is case-insensitive and exact on the name, because a prefix match
// would swallow tools like "read_url" or "readme_render" that have nothing to do
// with file contents.
//
// MCP tools are namespaced as "mcp__<server>__<tool>", so those spellings are
// listed too: Claude Code and Cursor both expose the filesystem server's read
// tools under that prefix, and a miss there is the same Edit-mismatch failure.
var readToolNames = map[string]bool{
	"read":                    true,
	"read_file":               true,
	"readfile":                true,
	"view":                    true,
	"view_file":               true,
	"viewfile":                true,
	"readfileobject":          true,
	"read_file_text":          true,
	"open_file":               true,
	"cat":                     true,
	"notebook_read":           true,
	"read_notebook":           true,
	"str_replace_editor_view": true,
	// Claude Code sends the CamelCase form, not the snake_case one above.
	"notebookread": true,
	// Gemini CLI's batch reader.
	"read_many_files": true,
	"readmanyfiles":   true,
	// MCP filesystem server, as namespaced by Claude Code and Cursor.
	"mcp__filesystem__read_file":           true,
	"mcp__filesystem__read_text_file":      true,
	"mcp__filesystem__read_multiple_files": true,
}

// isReadToolName reports whether a tool name is a byte-exact file view.
func isReadToolName(name string) bool {
	return readToolNames[strings.ToLower(strings.TrimSpace(name))]
}

var (
	// pytestSummary matches pytest's terminal summary line, e.g.
	// "===== 2 failed, 5 passed, 1 skipped in 3.21s =====".
	pytestSummary = regexp.MustCompile(`(?m)^=+\s.*(passed|failed|error|skipped|no tests ran).*\s=+\s*$`)
	// pytestFailuresHeader matches the start of a FAILURES or ERRORS section.
	pytestFailuresHeader = regexp.MustCompile(`(?m)^=+\s*(FAILURES|ERRORS)\s*=+\s*$`)
	// pytestShortSummaryHeader matches the per-test identification block, which
	// is the only place `-q --tb=line` style runs name individual failures.
	pytestShortSummaryHeader = regexp.MustCompile(`(?m)^=+\s*short test summary info\s*=+\s*$`)
	// pytestKnownSection matches the banners pytest itself prints to delimit
	// sections. Deliberately an allowlist: any other "===== something =====" line
	// is captured stdout belonging to a failure, and treating it as a section
	// boundary truncated the failure detail it was part of.
	pytestKnownSection = regexp.MustCompile(`(?m)^=+\s*(test session starts|FAILURES|ERRORS|warnings summary|short test summary info)\s*=+\s*$`)
	// pytestSessionMarker matches the header lines that only a real pytest run
	// prints. Required by the gate so a log that merely quotes a summary banner is
	// never mistaken for a test run.
	pytestSessionMarker = regexp.MustCompile(`(?m)^(platform \S+ -- Python|collected \d+ items?|rootdir:|plugins:)`)
)

// looksLikeGoTestJSON reports whether the text is a `go test -json` stream.
// ImportPath is accepted alongside Package because build diagnostics carry only
// the former.
func looksLikeGoTestJSON(text string) bool {
	return strings.Contains(text, `"Action"`) &&
		(strings.Contains(text, `"Package"`) || strings.Contains(text, `"ImportPath"`))
}

// looksLikePytest reports whether the text is a real pytest run.
//
// A counts banner alone is not enough: application logs, `gh run view --log`
// output and CI summaries routinely quote one, and filtering those deleted every
// other line in the payload. A session marker or an explicit FAILURES/ERRORS or
// short-summary banner is required.
func looksLikePytest(text string) bool {
	if pytestFailuresHeader.MatchString(text) || pytestShortSummaryHeader.MatchString(text) {
		return true
	}
	if pytestSessionMarker.MatchString(text) && pytestSummary.MatchString(text) {
		return true
	}
	return false
}

// looksLikeTestOutput is the gate for both filters. It is deliberately strict:
// applying a test filter to non-test output would drop real content, so an
// unrecognised shape must fall through to the normal compression path.
func looksLikeTestOutput(text string) bool {
	return looksLikeGoTestJSON(text) || looksLikePytest(text)
}

// filterGoTestJSON rewrites `go test -json` NDJSON into a failure-focused
// summary.
//
// The contract is: every byte that explains a failure survives verbatim, and
// everything that merely says "this passed" is dropped. That includes the output
// of a passing package's tests, which is the bulk of a green run. Build errors
// and package-level failures are kept in full because they are the only
// evidence the agent has when a package never ran.
func filterGoTestJSON(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	// Output has to be bucketed per (package, test), not per package: a package
	// with one failing and one passing test would otherwise emit the passing
	// test's output alongside the failure, which is the noise this filter exists
	// to remove. The stream reports a test's output *before* its verdict, so
	// everything is collected and filtered once the verdicts are known.
	type testState struct {
		// verdict is "fail", "pass", "skip", or "" when the stream never reported
		// one — a timeout or an os.Exit(1) ends the package without a per-test
		// verdict, and that test's output is the only evidence of what happened.
		verdict string
		outputs []string
	}
	type pkgState struct {
		failed  bool
		tests   map[string]*testState
		testSeq []string
		// packageOutput is output with no Test field: panics and the final
		// "FAIL pkg [build failed]" line.
		packageOutput []string
	}
	pkgs := make(map[string]*pkgState)
	var order []string
	keptAny := false
	// Build diagnostics arrive before any package record exists and carry no
	// Package field at all — only ImportPath, e.g.
	//   {"ImportPath":"pkg [pkg.test]","Action":"build-output","Output":"x_test.go:5: undefined: foo"}
	//   {"ImportPath":"pkg","Action":"build-fail"}
	// Skipping records without Package dropped every compiler error, which is the
	// single most common failure after an edit. They are held here and attached to
	// the package named by FailedBuild, or emitted on their own if no package
	// record ever claims them.
	var buildOutput []string
	buildFailed := false
	failedBuildPkg := ""

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var rec struct {
			Action      string `json:"Action"`
			Package     string `json:"Package"`
			Test        string `json:"Test"`
			Output      string `json:"Output"`
			ImportPath  string `json:"ImportPath"`
			FailedBuild string `json:"FailedBuild"`
		}
		if err := json.Unmarshal([]byte(trimmed), &rec); err != nil {
			continue
		}

		if rec.Package == "" {
			switch rec.Action {
			case "build-output":
				buildOutput = append(buildOutput, rec.Output)
			case "build-fail":
				buildFailed = true
			}
			continue
		}

		if rec.FailedBuild != "" {
			failedBuildPkg = rec.FailedBuild
		}

		st := pkgs[rec.Package]
		if st == nil {
			st = &pkgState{tests: make(map[string]*testState)}
			pkgs[rec.Package] = st
			order = append(order, rec.Package)
		}

		if rec.Test == "" {
			switch rec.Action {
			case "fail":
				st.failed = true
				keptAny = true
			case "output":
				st.packageOutput = append(st.packageOutput, rec.Output)
			}
			continue
		}

		ts := st.tests[rec.Test]
		if ts == nil {
			ts = &testState{}
			st.tests[rec.Test] = ts
			st.testSeq = append(st.testSeq, rec.Test)
		}
		switch rec.Action {
		case "fail":
			ts.verdict = "fail"
			st.failed = true
			keptAny = true
		case "pass":
			ts.verdict = "pass"
		case "skip":
			ts.verdict = "skip"
		case "output":
			ts.outputs = append(ts.outputs, rec.Output)
		}
	}

	// A build failure with no package record at all still has to reach the agent.
	if buildFailed && !keptAny {
		keptAny = true
	}
	if !keptAny {
		// A fully green run has nothing to preserve. Filtering it to an empty
		// string would make the agent think the stream was truncated, so report
		// that no filter applies and let the caller leave it alone.
		return "", false
	}

	var sb strings.Builder
	// Compiler errors lead: they are what the agent has to fix, and they are
	// emitted even when the package never produced a record.
	if len(buildOutput) > 0 {
		sb.WriteString("BUILD FAILED\n")
		for _, out := range buildOutput {
			sb.WriteString(out)
		}
		if failedBuildPkg != "" {
			sb.WriteString("package: ")
			sb.WriteString(failedBuildPkg)
			sb.WriteString("\n")
		}
	}

	for _, pkg := range order {
		st := pkgs[pkg]
		if !st.failed {
			continue
		}
		sb.WriteString("FAIL ")
		sb.WriteString(pkg)
		sb.WriteString("\n")
		for _, out := range st.packageOutput {
			sb.WriteString(out)
		}
		for _, name := range st.testSeq {
			ts := st.tests[name]
			// Keep a test's output when it failed OR never got a verdict. A
			// timeout and an os.Exit(1) both end the package without a per-test
			// fail record, and dropping those tests deleted the panic message,
			// the goroutine dump and the only clue line.
			if ts.verdict == "pass" || ts.verdict == "skip" {
				continue
			}
			if ts.verdict == "fail" {
				sb.WriteString("--- FAIL: ")
			} else {
				sb.WriteString("--- INCOMPLETE: ")
			}
			sb.WriteString(name)
			sb.WriteString("\n")
			for _, out := range ts.outputs {
				sb.WriteString(out)
			}
		}
	}
	result := sb.String()
	if strings.TrimSpace(result) == "" {
		return "", false
	}
	return result, true
}

// filterPytest keeps the FAILURES/ERRORS sections, the short-test-summary block
// and the final counts line, and drops the passing-test progress lines.
//
// The whole failure block is preserved, not just the assertion line: pytest
// prints the local-variable dump and the captured stdout underneath the
// assertion, and those are frequently where the actual cause is. Section
// boundaries come from an allowlist of pytest's own banners, so a
// "===== server boot log =====" line inside captured stdout stays part of the
// failure it belongs to.
func filterPytest(text string) (string, bool) {
	if !looksLikePytest(text) {
		return "", false
	}

	var sb strings.Builder
	lines := strings.Split(text, "\n")

	keep := false
	sawKept := false
	for _, line := range lines {
		switch {
		case pytestFailuresHeader.MatchString(line), pytestShortSummaryHeader.MatchString(line):
			keep = true
			sawKept = true
		case pytestSummary.MatchString(line):
			// The final counts banner is kept exactly once and closes whatever
			// section was open.
			keep = false
			sawKept = true
		case pytestKnownSection.MatchString(line):
			// test session starts / warnings summary carry no failure detail.
			keep = false
			continue
		default:
			if !keep {
				continue
			}
		}
		sb.WriteString(line)
		sb.WriteString("\n")
	}

	if !sawKept {
		return "", false
	}
	result := sb.String()
	if strings.TrimSpace(result) == "" {
		return "", false
	}
	return result, true
}

// filterTestOutput dispatches to the runner-specific filter. The second return
// value reports whether a filter applied; when false the caller must leave the
// text to the normal compression path.
func filterTestOutput(text string) (string, bool) {
	if len(text) < minCompressSize {
		return "", false
	}
	if !looksLikeTestOutput(text) {
		return "", false
	}
	if looksLikeGoTestJSON(text) {
		if out, ok := filterGoTestJSON(text); ok {
			return out, true
		}
	}
	if out, ok := filterPytest(text); ok {
		return out, true
	}
	return "", false
}

// normalizeControlChars removes terminal control noise that survives the ANSI
// regex: OSC sequences (window titles, hyperlinks), carriage-return redraws,
// and trailing blank lines.
//
// Carriage returns matter because progress bars redraw a line in place. Left
// alone, the discarded intermediate frames stay in the text as separate lines
// and cost tokens while conveying nothing; the final frame is what the user saw.
func normalizeControlChars(text string) string {
	// The cheap gate covers the escape and CR rewrites. It keys on ESC itself
	// rather than on "\x1b]" alone, because the non-CSI sequences escOtherRegex
	// handles (ESC N, ESC =, …) carry no "]" and were left in the text otherwise.
	if strings.ContainsAny(text, "\r\x1b") {
		// OSC: ESC ] ... (BEL | ESC \). Stripped whole, including the payload.
		text = oscRegex.ReplaceAllString(text, "")
		// Other escape sequences the CSI-only regex does not cover.
		text = escOtherRegex.ReplaceAllString(text, "")

		text = resolveCarriageReturns(text)
	}

	// Trailing blank lines. A lone trailing CR is the CRLF line ending of the
	// last line, so it is whitespace here rather than a redraw to preserve.
	return strings.TrimRight(text, "\n\r \t")
}

// resolveCarriageReturns rewrites terminal redraws, keeping only the final frame
// on each line.
//
// A CR immediately before a LF is a line ending (CRLF), not a redraw, and must
// be left byte-for-byte alone. An earlier version matched `[^\n]*\r`, which
// treated the CR of every CRLF as an overwrite and deleted the whole line's
// content — a Windows file listing came back as an empty string. Only a CR with
// content after it has overwritten what preceded it.
func resolveCarriageReturns(text string) string {
	if !strings.Contains(text, "\r") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		body, hadCRLF := strings.CutSuffix(line, "\r")
		idx := strings.LastIndexByte(body, '\r')
		if idx < 0 {
			// No redraw here: a trailing CR is the CRLF line ending. Preserve it.
			continue
		}
		// Only a CR with content after it overwrote what preceded it; the line
		// ending taken off above goes back so CRLF stays CRLF.
		body = body[idx+1:]
		if hadCRLF {
			body += "\r"
		}
		lines[i] = body
	}
	return strings.Join(lines, "\n")
}

var (
	// oscRegex matches an OSC sequence terminated by BEL or ST.
	oscRegex = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	// escOtherRegex matches escape sequences that are neither CSI nor OSC.
	escOtherRegex = regexp.MustCompile(`\x1b[()#][0-9A-Za-z]|\x1b[=>NOM78]`)
)
