package digest

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"gofastsh/internal/types"
)

const defaultMaxOutputBytes = 16384

// Compile-time check that Filter implements types.OutputFilter.
var _ types.OutputFilter = (*Filter)(nil)

// Filter strips ANSI noise, collapses progress-bar spam, and performs
// error-preserving smart trimming with disk spilling for oversized outputs.
type Filter struct {
	spillDir string
}

// NewFilter constructs an OutputFilter that writes oversized full outputs to spillDir.
// If spillDir is empty, os.TempDir() is used.
func NewFilter(spillDir string) *Filter {
	spillDir = strings.TrimSpace(spillDir)
	if spillDir == "" {
		spillDir = os.TempDir()
	}
	return &Filter{spillDir: spillDir}
}

// StripANSI removes ANSI CSI, OSC, DCS/APC/PM/SOS, charset, and simple 2-byte escape sequences.
// UTF-8 multibyte text is preserved untouched.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))

	n := len(s)
	for i := 0; i < n; {
		if s[i] != '\x1b' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= n {
			// Trailing bare ESC.
			break
		}
		next := s[i+1]
		switch next {
		case '[':
			// CSI sequence: ESC [ <params 0x30-0x3F>* <interm 0x20-0x2F>* <final 0x40-0x7E>
			j := i + 2
			for j < n && s[j] >= 0x30 && s[j] <= 0x3F {
				j++
			}
			for j < n && s[j] >= 0x20 && s[j] <= 0x2F {
				j++
			}
			if j < n && s[j] >= 0x40 && s[j] <= 0x7E {
				j++
			}
			i = j
		case ']':
			// OSC sequence: ESC ] ... (BEL | ST)
			j := i + 2
			for j < n {
				if s[j] == '\x07' {
					j++
					break
				}
				if s[j] == '\x1b' && j+1 < n && s[j+1] == '\\' {
					j += 2
					break
				}
				if s[j] == '\n' {
					// Safety guard: do not let an unterminated OSC eat subsequent lines.
					break
				}
				j++
			}
			i = j
		case 'P', 'X', '^', '_':
			// DCS / SOS / PM / APC string terminated by ST (ESC \) or BEL.
			j := i + 2
			for j < n {
				if s[j] == '\x07' {
					j++
					break
				}
				if s[j] == '\x1b' && j+1 < n && s[j+1] == '\\' {
					j += 2
					break
				}
				if s[j] == '\n' {
					break
				}
				j++
			}
			i = j
		case '(', ')', '*', '+', '-', '.', '/', '#', '%':
			// 3-byte charset / nF escape sequences (e.g. ESC ( B).
			if i+2 < n {
				i += 3
			} else {
				i = n
			}
		default:
			// Simple 2-byte escape sequence (e.g. ESC =, ESC >, ESC M, ESC 7, ESC 8).
			if next >= 0x20 && next <= 0x7E {
				i += 2
			} else {
				i++
			}
		}
	}
	return b.String()
}

var (
	reProgressBarBracket = regexp.MustCompile(`[\[\|\(]\s*[#=\-\*>\.░▒▓█━─▏▎▍▌▋▊▉]{4,}\s*[\]\|\)]`)
	reProgressBlockChars = regexp.MustCompile(`[░▒▓█━▏▎▍▌▋▊▉]{4,}`)
	rePercent            = regexp.MustCompile(`\b\d{1,3}(?:\.\d+)?%`)
	reStepFraction       = regexp.MustCompile(`[\[\(]\s*\d+\s*/\s*\d+\s*[\]\)]`)
	reFileLine           = regexp.MustCompile(`(?:[A-Za-z]:)?[\w./\\-]+\.[A-Za-z0-9]{1,10}:\d+`)
)

var progressKeywords = []string{
	"downloading", "uploading", "fetching", "extracting", "unpacking",
	"installing", "loading", "compiling", "building", "copying",
	"transferring", "progress", "receiving", "resolving", "compressing",
	"syncing", "reading", "writing", "eta", "remaining",
	"mb/s", "kb/s", "gb/s", "b/s", "mib/s", "kib/s", "it/s",
}

// CollapseProgress resolves carriage-return (\r) overwritten lines to their final
// visible state and collapses consecutive progress-bar spam lines to the final update.
func CollapseProgress(s string) string {
	if s == "" {
		return s
	}
	// Fast path: without \r, a single line (with optional trailing \n) or any text lacking
	// every progress-bar trigger character is mathematically guaranteed unchanged.
	if strings.IndexByte(s, '\r') < 0 {
		if nl := strings.IndexByte(s, '\n'); nl < 0 || nl == len(s)-1 {
			return s
		}
		if !mayContainProgress(s) {
			return s
		}
	}

	// Normalize Windows CRLF first so regular line endings are never treated as \r overwrites.
	norm := s
	if strings.Contains(s, "\r\n") {
		norm = strings.ReplaceAll(s, "\r\n", "\n")
	}
	rawLines := strings.Split(norm, "\n")

	resolved := make([]string, len(rawLines))
	for i, line := range rawLines {
		if strings.IndexByte(line, '\r') < 0 {
			resolved[i] = line
			continue
		}
		parts := strings.Split(line, "\r")
		final := ""
		for j := len(parts) - 1; j >= 0; j-- {
			if strings.TrimSpace(parts[j]) != "" {
				final = parts[j]
				break
			}
		}
		resolved[i] = final
	}

	// Collapse consecutive progress-bar spam lines, keeping only the final line of each run.
	out := make([]string, 0, len(resolved))
	for i := 0; i < len(resolved); {
		if !isProgressLine(resolved[i]) {
			out = append(out, resolved[i])
			i++
			continue
		}
		j := i + 1
		for j < len(resolved) && isProgressLine(resolved[j]) {
			j++
		}
		out = append(out, resolved[j-1])
		i = j
	}
	return strings.Join(out, "\n")
}

func mayContainProgress(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || c == '%' || c == '[' || c == '(' || c == '|' {
			return true
		}
	}
	return false
}

func isProgressLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || !mayContainProgress(trimmed) {
		return false
	}
	if isDiagnosticLine(trimmed) {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "coverage:") || strings.HasPrefix(lower, "pass") || strings.HasPrefix(lower, "ok ") {
		return false
	}
	if reProgressBarBracket.MatchString(trimmed) || reProgressBlockChars.MatchString(trimmed) {
		return true
	}
	hasPercent := rePercent.MatchString(trimmed)
	hasStep := reStepFraction.MatchString(trimmed)
	if hasPercent || hasStep {
		for _, kw := range progressKeywords {
			if strings.Contains(lower, kw) {
				return true
			}
		}
		// Standalone percentage / progress meter like "42%" or "42% (12/28)".
		if hasPercent && len(trimmed) <= 24 {
			return true
		}
	}
	return false
}

func isDiagnosticLine(line string) bool {
	if line == "" {
		return false
	}
	if strings.Contains(line, "Error") ||
		strings.Contains(line, "error") ||
		strings.Contains(line, "ERROR") ||
		strings.Contains(line, "FAIL") ||
		strings.Contains(line, "panic:") ||
		strings.Contains(line, "Exception") ||
		strings.Contains(line, "Traceback") ||
		strings.Contains(line, "fatal:") ||
		strings.Contains(line, "FATAL") ||
		strings.Contains(line, "undefined:") ||
		strings.Contains(line, "segmentation fault") {
		return true
	}
	return reFileLine.MatchString(line)
}

// CleanAndTrim cleans ANSI escapes and progress-bar noise from stdout and stderr.
// When combined cleaned output exceeds maxBytes (default 16384 when <=0), the full
// cleaned output is written to a spill file and an error-preserving smart trim is returned.
func (f *Filter) CleanAndTrim(stdout, stderr string, maxBytes int) (cleanOut, cleanErr string, truncated bool, spillPath string, bytesSaved int) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxOutputBytes
	}
	origBytes := len(stdout) + len(stderr)

	cleanOut = CollapseProgress(StripANSI(stdout))
	cleanErr = CollapseProgress(StripANSI(stderr))

	if len(cleanOut)+len(cleanErr) <= maxBytes {
		saved := origBytes - (len(cleanOut) + len(cleanErr))
		if saved < 0 {
			saved = 0
		}
		return cleanOut, cleanErr, false, "", saved
	}

	spillPath = f.writeSpill(cleanOut, cleanErr)

	switch {
	case cleanErr == "":
		cleanOut = smartTrimText(cleanOut, maxBytes, spillPath)
	case cleanOut == "":
		cleanErr = smartTrimText(cleanErr, maxBytes, spillPath)
	case len(cleanErr) <= maxBytes/2:
		cleanOut = smartTrimText(cleanOut, maxBytes-len(cleanErr), spillPath)
	case len(cleanOut) <= maxBytes/2:
		cleanErr = smartTrimText(cleanErr, maxBytes-len(cleanOut), spillPath)
	default:
		errBudget := maxBytes * 45 / 100
		outBudget := maxBytes - errBudget
		cleanOut = smartTrimText(cleanOut, outBudget, spillPath)
		cleanErr = smartTrimText(cleanErr, errBudget, spillPath)
	}

	saved := origBytes - (len(cleanOut) + len(cleanErr))
	if saved < 0 {
		saved = 0
	}
	return cleanOut, cleanErr, true, spillPath, saved
}

func (f *Filter) writeSpill(cleanOut, cleanErr string) string {
	dir := f.spillDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	fp, err := os.CreateTemp(dir, "gofastsh-out-*.txt")
	if err != nil {
		return ""
	}
	name := fp.Name()

	var content strings.Builder
	switch {
	case cleanOut != "" && cleanErr != "":
		content.WriteString("=== STDOUT ===\n")
		content.WriteString(cleanOut)
		if !strings.HasSuffix(cleanOut, "\n") {
			content.WriteByte('\n')
		}
		content.WriteString("=== STDERR ===\n")
		content.WriteString(cleanErr)
	case cleanOut != "":
		content.WriteString(cleanOut)
	default:
		content.WriteString(cleanErr)
	}

	_, writeErr := fp.WriteString(content.String())
	closeErr := fp.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(name)
		return ""
	}
	return filepath.Clean(name)
}

func formatSpillMarker(omitted, totalLines int, spillPath string) string {
	if spillPath != "" {
		return fmt.Sprintf("... [omitted %d lines; full output (%d lines) saved to %s] ...", omitted, totalLines, spillPath)
	}
	return fmt.Sprintf("... [omitted %d lines of %d total] ...", omitted, totalLines)
}

func formatGapMarker(omitted int) string {
	return fmt.Sprintf("... [omitted %d lines] ...", omitted)
}

// smartTrimText preserves head (~25%), middle high-signal diagnostics (~40%),
// and tail (~35%) within budget bytes, inserting a concise omission marker.
func smartTrimText(text string, budget int, spillPath string) string {
	if budget <= 0 || len(text) <= budget {
		return text
	}
	lines := strings.Split(text, "\n")
	totalLines := len(lines)

	// Single huge line (e.g. minified JSON/JS): slice head + marker + tail.
	if totalLines == 1 {
		marker := formatSpillMarker(0, 1, spillPath)
		if len(marker)+16 >= budget {
			return truncateUTF8(text, budget)
		}
		avail := budget - len(marker) - 2
		headLen := avail * 45 / 100
		tailLen := avail - headLen
		return truncateUTF8(text, headLen) + "\n" + marker + "\n" + tailUTF8(text, tailLen)
	}

	worstMainMarker := len(formatSpillMarker(totalLines, totalLines, spillPath)) + 2
	worstGapMarker := len(formatGapMarker(totalLines)) + 2

	if budget <= worstMainMarker+32 {
		// Budget is too small for structured 3-zone trim; keep marker + truncated head/tail if possible.
		if budget <= worstMainMarker+8 {
			return truncateUTF8(text, budget)
		}
		marker := formatSpillMarker(totalLines, totalLines, spillPath)
		avail := budget - len(marker) - 2
		h := avail / 2
		t := avail - h
		return truncateUTF8(text, h) + "\n" + marker + "\n" + tailUTF8(text, t)
	}

	avail := budget - worstMainMarker - worstGapMarker
	if avail < 64 {
		avail = budget - worstMainMarker
	}
	headBudget := avail * 25 / 100
	midBudget := avail * 40 / 100
	tailBudget := avail - headBudget - midBudget

	headLines, headEnd := collectHeadLines(lines, headBudget)
	tailLines, tailStart := collectTailLines(lines, headEnd, tailBudget)

	// Scan interior [headEnd, tailStart) for high-signal diagnostic lines.
	type indexedLine struct {
		idx  int
		text string
	}
	var diag []indexedLine
	diagBytes := 0
	maxSingleDiag := midBudget
	if maxSingleDiag > 512 {
		maxSingleDiag = midBudget / 2
		if maxSingleDiag < 256 {
			maxSingleDiag = 256
		}
	}
	for i := headEnd; i < tailStart; i++ {
		if !isDiagnosticLine(lines[i]) {
			continue
		}
		line := lines[i]
		if len(line) > maxSingleDiag {
			line = truncateUTF8(line, maxSingleDiag-3) + "..."
		}
		add := len(line)
		if len(diag) > 0 {
			add++ // '\n'
		}
		if diagBytes+add > midBudget {
			break
		}
		diag = append(diag, indexedLine{idx: i, text: line})
		diagBytes += add
	}

	// If no diagnostic lines were found in the middle, redistribute midBudget to head & tail.
	if len(diag) == 0 {
		avail2 := budget - worstMainMarker
		headBudget2 := avail2 * 40 / 100
		tailBudget2 := avail2 - headBudget2
		headLines, headEnd = collectHeadLines(lines, headBudget2)
		tailLines, tailStart = collectTailLines(lines, headEnd, tailBudget2)

		omitted := tailStart - headEnd
		if omitted <= 0 {
			joined := strings.Join(append(headLines, tailLines...), "\n")
			if len(joined) <= budget {
				return joined
			}
			return truncateUTF8(joined, budget)
		}
		marker := formatSpillMarker(omitted, totalLines, spillPath)
		var parts []string
		if len(headLines) > 0 {
			parts = append(parts, strings.Join(headLines, "\n"))
		}
		parts = append(parts, marker)
		if len(tailLines) > 0 {
			parts = append(parts, strings.Join(tailLines, "\n"))
		}
		res := strings.Join(parts, "\n")
		if len(res) > budget {
			return truncateUTF8(res, budget)
		}
		return res
	}

	// Assemble 3-zone output: Head + Main Marker + Middle Diagnostics + (Gap Marker) + Tail.
	keptCount := len(headLines) + len(diag) + len(tailLines)
	totalOmitted := totalLines - keptCount
	if totalOmitted < 0 {
		totalOmitted = 0
	}

	diagTexts := make([]string, len(diag))
	for i, d := range diag {
		diagTexts[i] = d.text
	}
	omittedAfter := tailStart - (diag[len(diag)-1].idx + 1)

	build := func(dTexts []string) string {
		omitted := totalLines - (len(headLines) + len(dTexts) + len(tailLines))
		if omitted < 0 {
			omitted = 0
		}
		var parts []string
		if len(headLines) > 0 {
			parts = append(parts, strings.Join(headLines, "\n"))
		}
		parts = append(parts, formatSpillMarker(omitted, totalLines, spillPath))
		if len(dTexts) > 0 {
			parts = append(parts, strings.Join(dTexts, "\n"))
		}
		if omittedAfter > 0 && len(tailLines) > 0 {
			parts = append(parts, formatGapMarker(omittedAfter))
		}
		if len(tailLines) > 0 {
			parts = append(parts, strings.Join(tailLines, "\n"))
		}
		return strings.Join(parts, "\n")
	}

	res := build(diagTexts)
	for len(res) > budget && len(diagTexts) > 1 {
		diagTexts = diagTexts[:len(diagTexts)-1]
		res = build(diagTexts)
	}
	if len(res) > budget {
		res = truncateUTF8(res, budget)
	}
	return res
}

func collectHeadLines(lines []string, budget int) ([]string, int) {
	if budget <= 0 || len(lines) == 0 {
		return nil, 0
	}
	var out []string
	used := 0
	idx := 0
	for idx < len(lines) {
		line := lines[idx]
		add := len(line)
		if len(out) > 0 {
			add++
		}
		if used+add > budget {
			if len(out) == 0 && budget > 8 {
				out = append(out, truncateUTF8(line, budget-3)+"...")
				idx++
			}
			break
		}
		out = append(out, line)
		used += add
		idx++
	}
	return out, idx
}

func collectTailLines(lines []string, minIdx int, budget int) ([]string, int) {
	if budget <= 0 || minIdx >= len(lines) {
		return nil, len(lines)
	}
	var rev []string
	used := 0
	idx := len(lines) - 1
	for idx >= minIdx {
		line := lines[idx]
		add := len(line)
		if len(rev) > 0 {
			add++
		}
		if used+add > budget {
			if len(rev) == 0 && budget > 8 {
				rev = append(rev, "..."+tailUTF8(line, budget-3))
				idx--
			}
			break
		}
		rev = append(rev, line)
		used += add
		idx--
	}
	// Reverse to chronological order.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, idx + 1
}

// truncateUTF8 returns a prefix of s of at most maxBytes bytes without splitting a UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// tailUTF8 returns a suffix of s of at most maxBytes bytes without splitting a UTF-8 rune.
func tailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
