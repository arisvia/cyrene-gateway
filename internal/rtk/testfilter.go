package rtk

// Test-runner output filters and the read-tool exemption: compression must never
// drop a failing assertion or alter bytes a later Edit has to match.

import (
	"encoding/json"
	"regexp"
	"strings"
)

// readToolNames are tools whose output is a verbatim file view; compressing one
// breaks a later Edit's string match, so they are exempt at every level.
// Matching is case-insensitive and exact — a prefix match would swallow "read_url".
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

// mcpReadToolSuffixes are byte-exact file-view tools under "mcp__<server>__<tool>".
// The server segment is operator-configured, so only the namespace prefix and the
// tool suffix are matched, never a server-name literal.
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
	// pytestShortSummaryHeader matches the block where `-q --tb=line` runs name
	// individual failures.
	pytestShortSummaryHeader = regexp.MustCompile(`(?m)^=+\s*short test summary info\s*=+\s*$`)
	// pytestSessionHeader matches "platform <sys> -- Python <ver>", printed only by
	// pytest itself, not by logs quoting its output.
	pytestSessionHeader = regexp.MustCompile(`(?m)^platform \S+ -- Python`)
	// pytestRootdir and pytestCollected each occur in ordinary logs too, so they only
	// count as a pair.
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

// looksLikePytest reports whether the text is a real pytest run. Deliberately
// strict: a false reject only skips compression, a false accept deletes every
// line above the first failure banner.
func looksLikePytest(text string) bool {
	if pytestShortSummaryHeader.MatchString(text) || pytestSessionHeader.MatchString(text) {
		return true
	}
	return pytestRootdir.MatchString(text) && pytestCollected.MatchString(text)
}

// looksLikeTestOutput gates both filters; unrecognised shapes must fall through to normal
// compression.
func looksLikeTestOutput(text string) bool {
	return looksLikeGoTestJSON(text) || looksLikePytest(text)
}

// filterGoTestJSON rewrites `go test -json` NDJSON into a failure-focused summary:
// every byte explaining a failure survives verbatim; passing-test output is dropped.
// Build errors and package-level failures are kept in full.
func filterGoTestJSON(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	// Bucket output per (package, test), not per package. The stream reports a test's
	// output before its verdict, so collect everything and filter once the verdicts are
	// known.
	type testState struct {
		// failed records any fail verdict: with -count=N or retries, a later pass
		// must not erase an earlier failure.
		failed bool
		// judged records any verdict; without one (timeout, os.Exit, truncation)
		// the output is the only evidence.
		judged  bool
		outputs []string
	}
	type pkgState struct {
		failed bool
		// done records a terminal package verdict; without one the package was cut
		// short and its output must survive even if nothing else failed.
		done    bool
		tests   map[string]*testState
		testSeq []string
		// packageOutput is output with no Test field: panics, "FAIL pkg [build failed]".
		packageOutput []string
	}
	pkgs := make(map[string]*pkgState)
	var order []string
	keptAny := false
	// Build diagnostics carry only ImportPath, no Package, e.g.
	//   {"ImportPath":"pkg [pkg.test]","Action":"build-output","Output":"x_test.go:5: undefined: foo"}
	//   {"ImportPath":"pkg","Action":"build-fail"}
	// Hold them here; attach to the FailedBuild package or emit on their own.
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
		// A package with no terminal verdict was cut short (panic, truncation);
		// its output is evidence even without an explicit "fail".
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
		// A fully green run: report no filter rather than an empty string, which would
		// look like truncation.
		return "", false
	}

	var sb strings.Builder
	// Compiler errors lead, even when their package never produced a record.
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
			// Keep output for failed tests AND verdict-less ones: timeout/os.Exit
			// leave no per-test fail record, and the output holds the panic trace.
			if !ts.failed && ts.judged {
				continue
			}
			if !ts.failed && len(ts.outputs) == 0 {
				// No verdict, no output: an empty INCOMPLETE header would be noise.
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

// filterPytest keeps everything from the first FAILURES/ERRORS or short-summary banner to
// the end, dropping passing-test progress lines. Once a failure section opens nothing
// closes it: captured stdout contains banner-shaped lines of its own, and the locals dump
// / captured output under the assertion often hold the root cause.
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
		// Green run: no filter, rather than an empty string that looks truncated.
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

// filterTestOutput dispatches to the runner-specific filter; false means the
// caller must use the normal compression path.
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

// normalizeControlChars removes control noise the ANSI regex misses: OSC
// sequences, carriage-return redraws (only the final frame is kept), trailing blanks.
func normalizeControlChars(text string) string {
	// Gate on ESC itself, not "\x1b]": escOtherRegex's sequences (ESC N, ESC =, …) carry
	// no "]".
	if strings.ContainsAny(text, "\r\x1b") {
		// OSC: ESC ] ... (BEL | ESC \). Stripped whole, including the payload.
		text = oscRegex.ReplaceAllString(text, "")
		// Other escape sequences the CSI-only regex does not cover.
		text = escOtherRegex.ReplaceAllString(text, "")

		text = resolveCarriageReturns(text)
	}

	// A lone trailing CR is the last line's CRLF ending: whitespace, not a redraw.
	return strings.TrimRight(text, "\n\r \t")
}

// resolveCarriageReturns keeps only the final redraw frame per line.
// A CR before LF is a CRLF line ending, not a redraw: keep it byte-for-byte.
// A CR followed by nothing is a "\r\r\n" line ending (unix2dos twice): keep the line.
// Known limit: CR-only content (classic-Mac endings, CR as field separator) is
// indistinguishable from a redraw and collapses to its last segment — deliberate,
// since single-line redraw ("a\rb" → "b") must keep working.
func resolveCarriageReturns(text string) string {
	if !strings.Contains(text, "\r") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		body, hadCRLF := strings.CutSuffix(line, "\r")
		idx := strings.LastIndexByte(body, '\r')
		if idx < 0 {
			// No redraw: the trailing CR is the CRLF ending; preserve it.
			continue
		}
		// Only a CR with content after it is a redraw; restore the stripped CRLF.
		body = body[idx+1:]
		if body == "" {
			// CR followed only by the line ending ("\r\r\n"): keep the content.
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
