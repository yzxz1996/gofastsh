package digest

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gofastsh/internal/types"
)

const defaultMaxDigestChars = 8800

type mdHeading struct {
	Level     int
	Title     string
	StartLine int // 1-based inclusive
	EndLine   int // 1-based inclusive
}

// SmartDigest slices or summarizes markdown according to FetchOptions.
// All returned content carries 1-based L<n>: line numbers for deterministic follow-up drilldown.
func SmartDigest(markdown string, opts types.FetchOptions) (distilled string, totalLines int, truncated bool) {
	norm := strings.ReplaceAll(markdown, "\r\n", "\n")
	if norm == "" {
		return "", 0, false
	}
	lines := strings.Split(norm, "\n")
	totalLines = len(lines)

	unlimited := opts.MaxChars < 0
	maxChars := opts.MaxChars
	if maxChars == 0 {
		maxChars = defaultMaxDigestChars
	}

	switch {
	case strings.TrimSpace(opts.Lines) != "":
		return digestLines(lines, opts.Lines, maxChars, unlimited)
	case strings.TrimSpace(opts.Section) != "":
		return digestSection(lines, opts.Section, maxChars, unlimited)
	case strings.TrimSpace(opts.Find) != "":
		return digestFind(lines, opts.Find, maxChars, unlimited)
	case strings.TrimSpace(opts.Query) != "":
		return digestQuery(lines, opts.Query, maxChars, unlimited)
	default:
		return digestDefault(lines, norm, maxChars, unlimited)
	}
}

func formatLine(lineNum int, text string) string {
	return fmt.Sprintf("L%d: %s", lineNum, text)
}

func parseLineRange(spec string, totalLines int) (start, end int, ok bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" || totalLines <= 0 {
		return 0, 0, false
	}
	if !strings.Contains(spec, "-") {
		n, err := strconv.Atoi(spec)
		if err != nil || n < 1 {
			return 0, 0, false
		}
		if n > totalLines {
			return n, n, false
		}
		return n, n, true
	}

	parts := strings.SplitN(spec, "-", 2)
	left := strings.TrimSpace(parts[0])
	right := strings.TrimSpace(parts[1])

	start = 1
	end = totalLines
	var err error
	if left != "" {
		start, err = strconv.Atoi(left)
		if err != nil || start < 1 {
			return 0, 0, false
		}
	}
	if right != "" {
		end, err = strconv.Atoi(right)
		if err != nil || end < 1 {
			return 0, 0, false
		}
	}
	if start > end || start > totalLines {
		return start, end, false
	}
	if end > totalLines {
		end = totalLines
	}
	return start, end, true
}

func digestLines(lines []string, spec string, maxChars int, unlimited bool) (string, int, bool) {
	total := len(lines)
	start, end, ok := parseLineRange(spec, total)
	if !ok {
		msg := fmt.Sprintf("[lines %q out of range; document has %d lines]", spec, total)
		return msg, total, false
	}

	var b strings.Builder
	truncated := false
	for ln := start; ln <= end; ln++ {
		formatted := formatLine(ln, lines[ln-1])
		add := len(formatted)
		if b.Len() > 0 {
			add++
		}
		if !unlimited && b.Len()+add > maxChars {
			note := fmt.Sprintf("\n... [truncated at L%d; use --lines %d-%d to continue]", ln-1, ln, end)
			if b.Len()+len(note) <= maxChars {
				b.WriteString(note)
			}
			truncated = true
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(formatted)
	}
	return b.String(), total, truncated
}

func extractHeadings(lines []string) []mdHeading {
	var headings []mdHeading
	inFence := false

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		level := 0
		for level < len(trimmed) && level < 6 && trimmed[level] == '#' {
			level++
		}
		if level > 0 && level < len(trimmed) && (trimmed[level] == ' ' || trimmed[level] == '\t') {
			title := strings.TrimSpace(strings.TrimRight(trimmed[level+1:], "# \t"))
			if title != "" {
				headings = append(headings, mdHeading{
					Level:     level,
					Title:     title,
					StartLine: i + 1,
					EndLine:   len(lines),
				})
			}
		}
	}

	// Compute each heading's EndLine: up to the line before the next heading of same or higher level.
	for i := range headings {
		for j := i + 1; j < len(headings); j++ {
			if headings[j].Level <= headings[i].Level {
				headings[i].EndLine = headings[j].StartLine - 1
				break
			}
		}
	}
	return headings
}

func digestSection(lines []string, query string, maxChars int, unlimited bool) (string, int, bool) {
	total := len(lines)
	headings := extractHeadings(lines)
	needle := strings.ToLower(strings.TrimSpace(query))

	var matched []mdHeading
	for _, h := range headings {
		if strings.Contains(strings.ToLower(h.Title), needle) {
			// Skip if already completely covered by a previously matched parent heading.
			covered := false
			for _, prev := range matched {
				if h.StartLine >= prev.StartLine && h.EndLine <= prev.EndLine {
					covered = true
					break
				}
			}
			if !covered {
				matched = append(matched, h)
			}
		}
	}

	if len(matched) == 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "[no section matching %q in %d lines]", query, total)
		if len(headings) > 0 {
			b.WriteString("\nAvailable sections:")
			for _, h := range headings {
				entry := fmt.Sprintf("\n- %s %s (L%d-L%d)", strings.Repeat("#", h.Level), h.Title, h.StartLine, h.EndLine)
				if !unlimited && b.Len()+len(entry) > maxChars {
					break
				}
				b.WriteString(entry)
			}
		}
		return b.String(), total, false
	}

	var b strings.Builder
	truncated := false
	for idx, h := range matched {
		if idx > 0 {
			sep := "\n---\n"
			if !unlimited && b.Len()+len(sep) > maxChars {
				truncated = true
				break
			}
			b.WriteString(sep)
		}
		for ln := h.StartLine; ln <= h.EndLine; ln++ {
			formatted := formatLine(ln, lines[ln-1])
			add := len(formatted)
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				add++
			}
			noteReserve := 64
			if !unlimited && b.Len()+add > maxChars-noteReserve {
				note := fmt.Sprintf("\n... [section truncated at L%d; use --lines %d-%d]", ln-1, ln, h.EndLine)
				if b.Len()+len(note) <= maxChars {
					b.WriteString(note)
				}
				truncated = true
				return b.String(), total, true
			}
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			b.WriteString(formatted)
		}
	}
	return b.String(), total, truncated
}

func digestFind(lines []string, substr string, maxChars int, unlimited bool) (string, int, bool) {
	total := len(lines)
	needle := strings.ToLower(strings.TrimSpace(substr))
	if needle == "" {
		return fmt.Sprintf("[empty find pattern in %d lines]", total), total, false
	}

	type lineRange struct {
		start int // 0-based inclusive
		end   int // 0-based inclusive
	}
	var ranges []lineRange
	for i, line := range lines {
		if strings.Contains(strings.ToLower(line), needle) {
			s := i - 1
			if s < 0 {
				s = 0
			}
			e := i + 1
			if e >= total {
				e = total - 1
			}
			if len(ranges) > 0 && s <= ranges[len(ranges)-1].end+1 {
				if e > ranges[len(ranges)-1].end {
					ranges[len(ranges)-1].end = e
				}
			} else {
				ranges = append(ranges, lineRange{start: s, end: e})
			}
		}
	}

	if len(ranges) == 0 {
		return fmt.Sprintf("[no lines matching %q in %d lines]", substr, total), total, false
	}

	var b strings.Builder
	truncated := false
	for rIdx, r := range ranges {
		if rIdx > 0 {
			sep := "\n...\n"
			if !unlimited && b.Len()+len(sep) > maxChars-48 {
				truncated = true
				break
			}
			b.WriteString(sep)
		}
		for i := r.start; i <= r.end; i++ {
			formatted := formatLine(i+1, lines[i])
			add := len(formatted)
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				add++
			}
			if !unlimited && b.Len()+add > maxChars-48 {
				truncated = true
				note := "\n... [more matches omitted]"
				if b.Len()+len(note) <= maxChars {
					b.WriteString(note)
				}
				return b.String(), total, true
			}
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			b.WriteString(formatted)
		}
	}
	return b.String(), total, truncated
}

type docBlock struct {
	startLine int // 1-based inclusive
	endLine   int // 1-based inclusive
	heading   string
	lines     []string
	score     int
}

func digestQuery(lines []string, query string, maxChars int, unlimited bool) (string, int, bool) {
	total := len(lines)
	qTrim := strings.TrimSpace(query)
	qLower := strings.ToLower(qTrim)
	terms := tokenizeQuery(qLower)
	if len(terms) == 0 {
		return fmt.Sprintf("[empty query in %d lines]", total), total, false
	}

	var reQuery *regexp.Regexp
	if strings.ContainsAny(qTrim, "|.*+?[]()^$") {
		if compiled, err := regexp.Compile("(?i)" + qTrim); err == nil {
			reQuery = compiled
		}
	}

	blocks := partitionBlocks(lines)
	var scored []docBlock
	for _, blk := range blocks {
		joined := strings.ToLower(strings.Join(blk.lines, "\n"))
		headingLower := strings.ToLower(blk.heading)
		score := 0

		distinctHits := 0
		for _, term := range terms {
			cnt := strings.Count(joined, term)
			if cnt > 0 {
				distinctHits++
				if cnt > 4 {
					cnt = 4
				}
				score += 12 + (cnt-1)*2
			}
			if headingLower != "" && strings.Contains(headingLower, term) {
				score += 5
			}
		}
		if len(terms) > 1 && strings.Contains(joined, qLower) {
			score += 15
		}
		if reQuery != nil && reQuery.MatchString(joined) {
			score += 10
		}
		// Slight bonus for matching multiple distinct query terms in the same snippet.
		if distinctHits > 1 {
			score += distinctHits * 4
		}
		if score > 0 {
			blk.score = score
			scored = append(scored, blk)
		}
	}

	if len(scored) == 0 {
		return fmt.Sprintf("[no matches for query %q in %d lines]", query, total), total, false
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].startLine < scored[j].startLine
	})

	var b strings.Builder
	truncated := false
	shown := 0
	for i, blk := range scored {
		var chunk strings.Builder
		if i > 0 {
			chunk.WriteString("\n...\n")
		}
		if blk.heading != "" && !strings.HasPrefix(strings.TrimSpace(blk.lines[0]), "#") {
			fmt.Fprintf(&chunk, "# [in section: %s]\n", blk.heading)
		}
		for offset, line := range blk.lines {
			if offset > 0 {
				chunk.WriteByte('\n')
			}
			chunk.WriteString(formatLine(blk.startLine+offset, line))
		}
		s := chunk.String()
		reserve := 64
		if !unlimited && b.Len()+len(s) > maxChars-reserve {
			if shown == 0 {
				// Always emit at least a trimmed prefix of the top hit.
				b.WriteString(truncateUTF8(s, maxChars-reserve))
				shown++
			}
			truncated = true
			break
		}
		b.WriteString(s)
		shown++
	}
	if truncated {
		note := fmt.Sprintf("\n... [showing top %d of %d matching snippets for %q]", shown, len(scored), query)
		if b.Len()+len(note) <= maxChars {
			b.WriteString(note)
		}
	}
	return b.String(), total, truncated
}

func tokenizeQuery(qLower string) []string {
	raw := strings.Fields(qLower)
	seen := make(map[string]bool, len(raw))
	var terms []string
	for _, tok := range raw {
		tok = strings.Trim(tok, `.,;:!?'"()[]{}`)
		if tok == "" || seen[tok] {
			continue
		}
		seen[tok] = true
		terms = append(terms, tok)
	}
	return terms
}

func partitionBlocks(lines []string) []docBlock {
	var blocks []docBlock
	currentHeading := ""
	inFence := false

	const maxBlockLines = 12
	start := -1

	flush := func(endIdx int) {
		if start < 0 || endIdx < start {
			start = -1
			return
		}
		for s := start; s <= endIdx; s += maxBlockLines {
			e := s + maxBlockLines - 1
			if e > endIdx {
				e = endIdx
			}
			blocks = append(blocks, docBlock{
				startLine: s + 1,
				endLine:   e + 1,
				heading:   currentHeading,
				lines:     lines[s : e+1],
			})
		}
		start = -1
	}

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			if start < 0 {
				start = i
			}
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if trimmed == "" {
			flush(i - 1)
			continue
		}
		// Start a new block on headings so heading context updates cleanly.
		if isHeadingLine(trimmed) {
			flush(i - 1)
			currentHeading = strings.TrimSpace(strings.TrimLeft(trimmed, "# "))
			start = i
			continue
		}
		if start < 0 {
			start = i
		}
	}
	flush(len(lines) - 1)
	return blocks
}

func isHeadingLine(trimmed string) bool {
	level := 0
	for level < len(trimmed) && level < 6 && trimmed[level] == '#' {
		level++
	}
	return level > 0 && level < len(trimmed) && (trimmed[level] == ' ' || trimmed[level] == '\t')
}

func digestDefault(lines []string, norm string, maxChars int, unlimited bool) (string, int, bool) {
	total := len(lines)

	// Measure total line-numbered length first to avoid unnecessary double work when huge.
	fullLen := 0
	for i, line := range lines {
		// "L" + digits + ": " + line + ("\n" for i > 0)
		fullLen += 3 + digitCount(i+1) + len(line)
		if i > 0 {
			fullLen++
		}
	}
	if unlimited || fullLen <= maxChars {
		var b strings.Builder
		b.Grow(fullLen)
		for i, line := range lines {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(formatLine(i+1, line))
		}
		return b.String(), total, false
	}

	return buildStructuralMap(lines, len(norm), maxChars), total, true
}

func digitCount(n int) int {
	if n < 10 {
		return 1
	}
	c := 0
	for n > 0 {
		c++
		n /= 10
	}
	return c
}

func buildStructuralMap(lines []string, rawChars int, maxChars int) string {
	total := len(lines)
	header := fmt.Sprintf("# Structural Map (%d lines, %d chars)\n", total, rawChars)
	hint := `Hint: drill in with --section "<heading>", --query "<keywords>", --find "<text>", or --lines A-B`

	// Handle very tiny maxChars safely.
	if maxChars <= len(header)+len(hint)+16 {
		compact := fmt.Sprintf("# Map (%d lines)\n%s", total, hint)
		if len(compact) <= maxChars {
			return compact
		}
		return truncateUTF8(compact, maxChars)
	}

	bodyBudget := maxChars - len(header) - len(hint) - 2 // "\n\n" before hint
	headings := extractHeadings(lines)

	if len(headings) == 0 {
		body := buildUnstructuredPreview(lines, bodyBudget)
		res := header + "\n" + body + "\n\n" + hint
		if len(res) > maxChars {
			return truncateUTF8(res, maxChars)
		}
		return res
	}

	// Build each heading's outline entry and candidate lead summaries.
	type headingEntry struct {
		outline   string
		summaries []string
	}
	entries := make([]headingEntry, len(headings))
	outlineTotal := 0
	for i, h := range headings {
		indent := strings.Repeat("  ", h.Level-1)
		outline := fmt.Sprintf("%s%s %s (L%d-L%d)", indent, strings.Repeat("#", h.Level), h.Title, h.StartLine, h.EndLine)
		var sums []string
		// Extract up to 2 lead sentences / bullet summaries under this heading before any child heading.
		bodyEnd := h.EndLine
		if i+1 < len(headings) && headings[i+1].StartLine-1 < bodyEnd {
			bodyEnd = headings[i+1].StartLine - 1
		}
		sums = extractLeadSummaries(lines, h.StartLine+1, bodyEnd, 2, 120)
		entries[i] = headingEntry{outline: outline, summaries: sums}
		outlineTotal += len(outline) + 1
	}

	// Optional preamble snippet before first heading.
	var preamble []string
	if headings[0].StartLine > 1 {
		preamble = extractLeadSummaries(lines, 1, headings[0].StartLine-1, 2, 120)
	}

	var body strings.Builder

	// Case 1: All heading outlines fit inside bodyBudget -> allocate leftover budget to lead summaries!
	if outlineTotal <= bodyBudget {
		extraBudget := bodyBudget - outlineTotal

		// Emit preamble summaries first if room.
		for _, p := range preamble {
			line := "  " + p + "\n"
			if len(line) <= extraBudget {
				body.WriteString(line)
				extraBudget -= len(line)
			}
		}

		// Distribute extraBudget across headings: first pass 1 summary per heading, second pass 2nd summary.
		chosenSums := make([][]string, len(entries))
		for pass := 0; pass < 2 && extraBudget > 20; pass++ {
			for i, e := range entries {
				if pass >= len(e.summaries) {
					continue
				}
				indent := strings.Repeat("  ", headings[i].Level)
				sumLine := indent + e.summaries[pass]
				cost := len(sumLine) + 1
				if cost <= extraBudget {
					chosenSums[i] = append(chosenSums[i], sumLine)
					extraBudget -= cost
				}
			}
		}

		for i, e := range entries {
			if body.Len() > 0 {
				body.WriteByte('\n')
			}
			body.WriteString(e.outline)
			for _, s := range chosenSums[i] {
				body.WriteByte('\n')
				body.WriteString(s)
			}
		}
	} else {
		// Case 2: Too many headings for budget -> include as many headings as fit + omission count.
		omittedReserve := 32
		shown := 0
		for _, e := range entries {
			add := len(e.outline)
			if body.Len() > 0 {
				add++
			}
			if body.Len()+add > bodyBudget-omittedReserve {
				break
			}
			if body.Len() > 0 {
				body.WriteByte('\n')
			}
			body.WriteString(e.outline)
			shown++
		}
		if rem := len(entries) - shown; rem > 0 {
			if body.Len() > 0 {
				body.WriteByte('\n')
			}
			fmt.Fprintf(&body, "... (+%d more headings)", rem)
		}
	}

	res := header + body.String() + "\n\n" + hint
	if len(res) > maxChars {
		// Ensure hint survives even under tight bounds.
		keep := maxChars - len(hint) - 2
		if keep > 0 {
			res = truncateUTF8(header+body.String(), keep) + "\n\n" + hint
		} else {
			res = truncateUTF8(res, maxChars)
		}
	}
	return res
}

func extractLeadSummaries(lines []string, startLine, endLine, maxItems, maxItemLen int) []string {
	if startLine > endLine || startLine < 1 || endLine > len(lines) {
		return nil
	}
	var res []string
	inFence := false
	for ln := startLine; ln <= endLine && len(res) < maxItems; ln++ {
		trimmed := strings.TrimSpace(lines[ln-1])
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || trimmed == "" || trimmed == "---" || isHeadingLine(trimmed) {
			continue
		}
		// Skip markdown table separator rows.
		if strings.HasPrefix(trimmed, "|") && strings.Contains(trimmed, "---") {
			continue
		}
		snippet := firstSentenceOrCap(trimmed, maxItemLen)
		res = append(res, fmt.Sprintf("L%d: %s", ln, snippet))
	}
	return res
}

func firstSentenceOrCap(s string, maxLen int) string {
	// If there is a clear sentence break early enough, keep the lead sentence.
	if len(s) <= maxLen {
		return s
	}
	for i := 24; i < maxLen && i < len(s)-1; i++ {
		if (s[i] == '.' || s[i] == '!' || s[i] == '?') && s[i+1] == ' ' {
			return s[:i+1]
		}
	}
	return truncateUTF8(s, maxLen-3) + "..."
}

func buildUnstructuredPreview(lines []string, budget int) string {
	if budget <= 32 {
		return truncateUTF8(formatLine(1, lines[0]), budget)
	}
	headBudget := budget * 55 / 100
	tailBudget := budget - headBudget - 40
	if tailBudget < 0 {
		tailBudget = 0
	}

	var head []string
	headUsed := 0
	headEnd := 0
	for i := 0; i < len(lines); i++ {
		fl := formatLine(i+1, lines[i])
		if len(fl) > 200 {
			fl = truncateUTF8(fl, 197) + "..."
		}
		add := len(fl) + 1
		if headUsed+add > headBudget {
			break
		}
		head = append(head, fl)
		headUsed += add
		headEnd = i + 1
	}

	var tailRev []string
	tailUsed := 0
	tailStart := len(lines)
	for i := len(lines) - 1; i >= headEnd; i-- {
		fl := formatLine(i+1, lines[i])
		if len(fl) > 200 {
			fl = truncateUTF8(fl, 197) + "..."
		}
		add := len(fl) + 1
		if tailUsed+add > tailBudget {
			break
		}
		tailRev = append(tailRev, fl)
		tailUsed += add
		tailStart = i
	}
	for i, j := 0, len(tailRev)-1; i < j; i, j = i+1, j-1 {
		tailRev[i], tailRev[j] = tailRev[j], tailRev[i]
	}

	var parts []string
	if len(head) > 0 {
		parts = append(parts, strings.Join(head, "\n"))
	}
	if omitted := tailStart - headEnd; omitted > 0 {
		parts = append(parts, fmt.Sprintf("... [%d lines omitted: L%d-L%d]", omitted, headEnd+1, tailStart))
	}
	if len(tailRev) > 0 {
		parts = append(parts, strings.Join(tailRev, "\n"))
	}
	res := strings.Join(parts, "\n")
	if len(res) > budget {
		return truncateUTF8(res, budget)
	}
	return res
}
