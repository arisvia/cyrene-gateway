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
}

// mcpReadToolSuffixes are the tool names an MCP server exposes under the
// "mcp__<server>__<tool>" namespace whose result is a byte-exact file view.
//
// The server segment is not enumerated: it is whatever the operator configured
// ("filesystem", "fs", "files", "workspace", …), and listing one literal made
// every other server's read tool compressible — the Edit-mismatch failure this
// exemption exists to prevent. The namespace prefix is what marks a tool as
// MCP, so the suffix is matched against it instead.
var mcpReadToolSuffixes = []string{
	"read_file",
	"read_text_file",
	"read_multiple_files",
	"read_media_file",
	"view_file",
}

// isReadToolName reports whether a tool name is a byte-exact file view.
func isReadToolName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if readToolNames[lower] {
		return true
	}
	// Only the double-underscore namespace is MCP; a single underscore is an
	// ordinary tool name.
	const prefix = "mcp__"
	if !strings.HasPrefix(lower, prefix) {
		return false
	}
	rest := lower[len(prefix):]
	sep := strings.Index(rest, "__")
	if sep <= 0 {
		return false
	}
	tool := rest[sep+len("__"):]
	for _, suffix := range mcpReadToolSuffixes {
		if tool == suffix {
			return true
		}
	}
	return false
}

var (
	// pytestFailuresHeader matches the start of a FAILURES or ERRORS section.
	pytestFailuresHeader = regexp.MustCompile(`(?m)^=+\s*(FAILURES|ERRORS)\s*=+\s*$`)
	// pytestShortSummaryHeader matches the per-test identification block, which
	// is the only place `-q --tb=line` style runs name individual failures.
	pytestShortSummaryHeader = regexp.MustCompile(`(?m)^=+\s*short test summary info\s*=+\s*$`)
	// pytestSessionHeader matches the second line of pytest's session banner.
	// "platform <sys> -- Python <ver>" is printed by pytest and nothing else, so
	// it is the one marker a CI log quoting a pytest result does not reproduce.
	pytestSessionHeader = regexp.MustCompile(`(?m)^platform \S+ -- Python`)
	// pytestRootdir and pytestCollected match the run-context lines. Each can
	// appear in ordinary logs and configs on its own — "plugins: [webpack,
	// babel]" is a webpack setting — so they only count as a pair.
	pytestRootdir   = regexp.MustCompile(`(?m)^rootdir:`)
	pytestCollected = regexp.MustCompile(`(?m)^collected \d+ items?`)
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
// The gate is deliberately hard to pass, because the cost is asymmetric: a run
// this rejects is merely left uncompressed, while a log it accepts loses every
// line above the first failure banner. Measured false positives that used to
// open it — a FAILURES banner quoted by a deploy log, an RST heading, a
// "plugins:" line next to a counts-shaped banner — all pass the stricter test
// and are now left alone.
func looksLikePytest(text string) bool {
	if pytestShortSummaryHeader.MatchString(text) || pytestSessionHeader.MatchString(text) {
		return true
	}
	return pytestRootdir.MatchString(text) && pytestCollected.MatchString(text)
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
		// failed records that some run of this test reported a fail verdict. A
		// test can run more than once in a single stream (-count=N, retries),
		// and a later pass must not erase an earlier failure's evidence.
		failed bool
		// judged records that the stream reported at least one verdict of any
		// kind. Without one — a timeout, an os.Exit(1), a truncated stream —
		// the test's output is the only evidence of what happened.
		judged  bool
		outputs []string
	}
	type pkgState struct {
		failed bool
		// done records that the stream emitted a terminal package-level verdict.
		// A package without one was cut short — the tool result was truncated or
		// go test was killed — so its output is evidence rather than noise and
		// has to survive even when no other package failed.
		done    bool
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
				st.done = true
				keptAny = true
			case "pass", "skip":
				st.done = true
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
			ts.failed = true
			ts.judged = true
			st.failed = true
			keptAny = true
		case "pass", "skip":
			ts.judged = true
		case "output":
			ts.outputs = append(ts.outputs, rec.Output)
		}
	}

	// A build failure with no package record at all still has to reach the agent.
	if buildFailed && !keptAny {
		keptAny = true
	}
	if !keptAny {
		// A package that never reached a terminal verdict was cut short, so its
		// output is evidence even though nothing in it says "fail". Gating only
		// on an explicit failure dropped a panicking package whenever some other
		// package happened to fail, and dropped a truncated stream entirely.
		for _, pkg := range order {
			st := pkgs[pkg]
			if st.failed || st.done {
				continue
			}
			if len(st.packageOutput) > 0 {
				keptAny = true
				break
			}
			for _, name := range st.testSeq {
				if len(st.tests[name].outputs) > 0 {
					keptAny = true
					break
				}
			}
			if keptAny {
				break
			}
		}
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
		if !st.failed && st.done {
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
			if !ts.failed && ts.judged {
				continue
			}
			if !ts.failed && len(ts.outputs) == 0 {
				// No verdict and nothing to show: a benchmark or a bare run
				// record. An empty INCOMPLETE header is pure noise.
				continue
			}
			if ts.failed {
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
// assertion, and those are frequently where the actual cause is.
//
// Nothing closes a section once it opens. An earlier version closed the FAILURES
// section on any line matching the counts banner or the known-section
// allowlist, which is wrong in both directions: captured stdout routinely
// contains banners of its own ("===== 0 errors =====", "===== server
// errors =====", "===== warnings summary ====="), and closing on those deleted
// the root-cause line and the assertion location that followed them. pytest
// prints its failure detail before the summary, so the tail is kept whole.
func filterPytest(text string) (string, bool) {
	if !looksLikePytest(text) {
		return "", false
	}

	lines := strings.Split(text, "\n")
	first := -1
	for i, line := range lines {
		if pytestFailuresHeader.MatchString(line) || pytestShortSummaryHeader.MatchString(line) {
			first = i
			break
		}
	}
	if first < 0 {
		// A green run has no failure detail to preserve, and filtering it to an
		// empty string would make the agent think the output was truncated.
		return "", false
	}

	var sb strings.Builder
	for _, line := range lines[first:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		sb.WriteString(line)
		sb.WriteString("\n")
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
// content — a Windows file listing came back as an empty string.
//
// A CR followed by nothing is not a redraw: it is the line ending of a "\r\r\n"
// file (unix2dos run twice, some Windows writers). Discarding what preceded it
// emptied every line, so the whole file collapsed to "" — the same class of bug
// the CRLF fix above closed, on a rarer line ending.
//
// Known limit: CR-only content ("alpha,1\rbeta,2", classic-Mac endings, or CR as
// a field separator) is indistinguishable from a redraw by this rule and still
// collapses to its last segment. Treating it as data would break the single-line
// redraw ("a\rb" → "b") that terminal output depends on, and such content is far
// rarer in a tool result than redraws are.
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
		if body == "" {
			// The CR was followed by nothing but the line ending. Dropping the
			// text before it would leave an empty line where content was.
			continue
		}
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
