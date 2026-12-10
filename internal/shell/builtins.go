package shell

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
	"sort"
	"strconv"
	"strings"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"

	"gofastsh/internal/fence"
	"gofastsh/internal/types"
)

type builtinOutcome struct {
	handled        bool
	exitCode       int
	cacheHit       bool
	fallbackReason string
}

func handledOK(cacheHit bool) builtinOutcome {
	return builtinOutcome{handled: true, exitCode: 0, cacheHit: cacheHit}
}

func handledExit(code int, cacheHit bool) builtinOutcome {
	return builtinOutcome{handled: true, exitCode: code, cacheHit: cacheHit}
}

func fallbackFor(reason string) builtinOutcome {
	return builtinOutcome{handled: false, fallbackReason: reason}
}

func isTier0Builtin(name string) bool {
	switch name {
	case "cat", "slice", "head", "tail", "wc",
		"rg", "grep", "fd", "outline", "diff",
		"basename", "dirname", "date", "whoami", "hostname",
		"env", "printenv", "fetch":
		return true
	default:
		return false
	}
}

func (e *Engine) runBuiltin(
	ctx context.Context,
	hc interp.HandlerContext,
	name string,
	args []string,
	opts types.RunOptions,
	f *fence.Fence,
) builtinOutcome {
	switch name {
	case "cat":
		return e.builtinCat(hc, args, opts, f)
	case "slice":
		return e.builtinSlice(hc, args, opts, f)
	case "head":
		return e.builtinHeadTail(hc, args, opts, f, true)
	case "tail":
		return e.builtinHeadTail(hc, args, opts, f, false)
	case "wc":
		return e.builtinWC(hc, args, opts, f)
	case "rg":
		return e.builtinSearch(ctx, hc, "rg", args, opts, f)
	case "grep":
		return e.builtinSearch(ctx, hc, "grep", args, opts, f)
	case "fd":
		return e.builtinFD(ctx, hc, args, opts, f)
	case "outline":
		return e.builtinOutline(ctx, hc, args, opts, f)
	case "diff":
		return e.builtinDiff(hc, args, opts, f)
	case "basename":
		return builtinBasename(hc, args)
	case "dirname":
		return builtinDirname(hc, args)
	case "date":
		return builtinDate(hc, args)
	case "whoami":
		return builtinWhoami(hc, args)
	case "hostname":
		return builtinHostname(hc, args)
	case "env":
		return builtinEnv(hc, args)
	case "printenv":
		return builtinPrintenv(hc, args)
	case "fetch":
		return e.builtinFetch(ctx, hc, args)
	default:
		return fallbackFor("unknown builtin")
	}
}

func readStdinBytes(r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	return io.ReadAll(r)
}

func readStdinHeadLines(r io.Reader, maxLines int) ([]byte, error) {
	if r == nil || maxLines <= 0 {
		return nil, nil
	}
	br := bufio.NewReaderSize(r, 8*1024)
	var out bytes.Buffer
	for i := 0; i < maxLines; i++ {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			out.Write(line)
		}
		if err != nil {
			if err == io.EOF {
				return out.Bytes(), nil
			}
			return out.Bytes(), err
		}
	}
	return out.Bytes(), nil
}

func (e *Engine) readFencedFile(cwd, target string, fresh bool, f *fence.Fence) ([]byte, bool, error) {
	resolved, err := f.ResolvePath(nativeDir(cwd), resolveShellPath(target))
	if err != nil {
		return nil, false, err
	}
	return e.cache.ReadFileView(resolved, fresh, false)
}

// --- cat ---

func (e *Engine) builtinCat(hc interp.HandlerContext, args []string, opts types.RunOptions, f *fence.Fence) builtinOutcome {
	numberLines := false
	var files []string
	parsingFlags := true

	for _, a := range args {
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			if a == "-n" || a == "--number" {
				numberLines = true
				continue
			}
			return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
		}
		files = append(files, a)
	}

	if len(files) == 0 {
		files = []string{"-"}
	}

	exitCode := 0
	anyHit := false
	lineNum := 1

	writePayload := func(data []byte) {
		if !numberLines {
			_, _ = hc.Stdout.Write(data)
			return
		}
		if len(data) == 0 {
			return
		}
		lines := splitLinesKeepTerm(data)
		for _, ln := range lines {
			_, _ = fmt.Fprintf(hc.Stdout, "%6d\t%s", lineNum, ln)
			lineNum++
		}
	}

	for _, target := range files {
		if target == "-" {
			data, err := readStdinBytes(hc.Stdin)
			if err != nil {
				_, _ = fmt.Fprintf(hc.Stderr, "cat: stdin: %v\n", err)
				exitCode = 1
				continue
			}
			writePayload(data)
			continue
		}
		data, hit, err := e.readFencedFile(hc.Dir, target, opts.Fresh, f)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "cat: %s: %v\n", target, err)
			exitCode = 1
			continue
		}
		if hit {
			anyHit = true
		}
		writePayload(data)
	}

	return handledExit(exitCode, anyHit)
}

// --- slice ---

func (e *Engine) builtinSlice(hc interp.HandlerContext, args []string, opts types.RunOptions, f *fence.Fence) builtinOutcome {
	var pos []string
	parsingFlags := true
	for _, a := range args {
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			_, _ = fmt.Fprintf(hc.Stderr, "slice: unknown flag %q (usage: slice <file> <start>-<end>)\n", a)
			return handledExit(2, false)
		}
		pos = append(pos, a)
	}
	if len(pos) != 2 {
		_, _ = fmt.Fprintf(hc.Stderr, "slice: usage: slice <file> <start>-<end>\n")
		return handledExit(2, false)
	}

	startLine, endLine, openEnd, err := parseLineRange(pos[1])
	if err != nil {
		_, _ = fmt.Fprintf(hc.Stderr, "slice: invalid range %q: %v\n", pos[1], err)
		return handledExit(2, false)
	}

	data, hit, err := e.readFencedFile(hc.Dir, pos[0], opts.Fresh, f)
	if err != nil {
		_, _ = fmt.Fprintf(hc.Stderr, "slice: %s: %v\n", pos[0], err)
		return handledExit(1, false)
	}

	lines := splitTextLines(data)
	if len(lines) == 0 || startLine > len(lines) {
		return handledOK(hit)
	}
	if openEnd || endLine > len(lines) {
		endLine = len(lines)
	}
	for i := startLine; i <= endLine; i++ {
		_, _ = fmt.Fprintf(hc.Stdout, "%d: %s\n", i, lines[i-1])
	}
	return handledOK(hit)
}

func parseLineRange(spec string) (start, end int, openEnd bool, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, 0, false, fmt.Errorf("empty range")
	}
	if strings.Contains(spec, "-") {
		left, right, _ := strings.Cut(spec, "-")
		s, serr := strconv.Atoi(strings.TrimSpace(left))
		if serr != nil || s < 1 {
			return 0, 0, false, fmt.Errorf("start line must be >= 1")
		}
		right = strings.TrimSpace(right)
		if right == "" {
			return s, 0, true, nil
		}
		e, eerr := strconv.Atoi(right)
		if eerr != nil || e < s {
			return 0, 0, false, fmt.Errorf("end line must be >= start line")
		}
		return s, e, false, nil
	}
	s, serr := strconv.Atoi(spec)
	if serr != nil || s < 1 {
		return 0, 0, false, fmt.Errorf("line must be >= 1")
	}
	return s, s, false, nil
}

// --- head / tail ---

func (e *Engine) builtinHeadTail(hc interp.HandlerContext, args []string, opts types.RunOptions, f *fence.Fence, isHead bool) builtinOutcome {
	cmdName := "head"
	if !isHead {
		cmdName = "tail"
	}

	count := 10
	var files []string
	parsingFlags := true

	for i := 0; i < len(args); i++ {
		a := args[i]
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			if a == "-n" {
				if i+1 >= len(args) {
					_, _ = fmt.Fprintf(hc.Stderr, "%s: option requires an argument -- n\n", cmdName)
					return handledExit(2, false)
				}
				i++
				n, ok := parseNonNegStrict(args[i])
				if !ok {
					// e.g. -n -5 or -n +5 -> fail closed to external binary
					return fallbackFor(fmt.Sprintf("unsupported -n value %q", args[i]))
				}
				count = n
				continue
			}
			if strings.HasPrefix(a, "-n") && len(a) > 2 {
				n, ok := parseNonNegStrict(a[2:])
				if !ok {
					return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
				}
				count = n
				continue
			}
			if strings.HasPrefix(a, "--lines=") {
				n, ok := parseNonNegStrict(strings.TrimPrefix(a, "--lines="))
				if !ok {
					return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
				}
				count = n
				continue
			}
			// Legacy POSIX -N shorthand (digits only, e.g., -5)
			if n, ok := parseNonNegStrict(a[1:]); ok {
				count = n
				continue
			}
			return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
		}
		files = append(files, a)
	}

	if len(files) == 0 {
		files = []string{"-"}
	}

	exitCode := 0
	anyHit := false
	multi := len(files) > 1

	for idx, target := range files {
		var data []byte
		var err error
		if target == "-" {
			if isHead {
				data, err = readStdinHeadLines(hc.Stdin, count)
			} else {
				data, err = readStdinBytes(hc.Stdin)
			}
		} else {
			var hit bool
			data, hit, err = e.readFencedFile(hc.Dir, target, opts.Fresh, f)
			if hit {
				anyHit = true
			}
		}
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "%s: %s: %v\n", cmdName, target, err)
			exitCode = 1
			continue
		}

		if multi {
			if idx > 0 {
				_, _ = io.WriteString(hc.Stdout, "\n")
			}
			label := target
			if label == "-" {
				label = "standard input"
			}
			_, _ = fmt.Fprintf(hc.Stdout, "==> %s <==\n", label)
		}

		if count == 0 || len(data) == 0 {
			continue
		}
		lines := splitLinesKeepTerm(data)
		if isHead {
			limit := count
			if limit > len(lines) {
				limit = len(lines)
			}
			for _, ln := range lines[:limit] {
				_, _ = io.WriteString(hc.Stdout, ln)
			}
		} else {
			startIdx := len(lines) - count
			if startIdx < 0 {
				startIdx = 0
			}
			for _, ln := range lines[startIdx:] {
				_, _ = io.WriteString(hc.Stdout, ln)
			}
		}
	}

	return handledExit(exitCode, anyHit)
}

func parseNonNegStrict(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// --- wc ---

func (e *Engine) builtinWC(hc interp.HandlerContext, args []string, opts types.RunOptions, f *fence.Fence) builtinOutcome {
	showLines, showWords, showBytes := false, false, false
	var files []string
	parsingFlags := true

	for _, a := range args {
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			switch a {
			case "--lines":
				showLines = true
				continue
			case "--words":
				showWords = true
				continue
			case "--bytes":
				showBytes = true
				continue
			}
			if strings.HasPrefix(a, "--") {
				return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
			}
			for _, ch := range a[1:] {
				switch ch {
				case 'l':
					showLines = true
				case 'w':
					showWords = true
				case 'c':
					showBytes = true
				default:
					return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
				}
			}
			continue
		}
		files = append(files, a)
	}

	if !showLines && !showWords && !showBytes {
		showLines, showWords, showBytes = true, true, true
	}

	countMetrics := func(data []byte) (lines, words, nbytes int) {
		lines = bytes.Count(data, []byte{'\n'})
		words = len(bytes.Fields(data))
		nbytes = len(data)
		return
	}

	formatRow := func(lines, words, nbytes int, label string) {
		var cols []string
		if showLines {
			cols = append(cols, strconv.Itoa(lines))
		}
		if showWords {
			cols = append(cols, strconv.Itoa(words))
		}
		if showBytes {
			cols = append(cols, strconv.Itoa(nbytes))
		}
		if label != "" {
			cols = append(cols, label)
		}
		_, _ = fmt.Fprintln(hc.Stdout, strings.Join(cols, " "))
	}

	if len(files) == 0 {
		data, err := readStdinBytes(hc.Stdin)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "wc: stdin: %v\n", err)
			return handledExit(1, false)
		}
		l, w, c := countMetrics(data)
		formatRow(l, w, c, "")
		return handledOK(false)
	}

	exitCode := 0
	anyHit := false
	totL, totW, totC := 0, 0, 0

	for _, target := range files {
		var data []byte
		var err error
		if target == "-" {
			data, err = readStdinBytes(hc.Stdin)
		} else {
			var hit bool
			data, hit, err = e.readFencedFile(hc.Dir, target, opts.Fresh, f)
			if hit {
				anyHit = true
			}
		}
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "wc: %s: %v\n", target, err)
			exitCode = 1
			continue
		}
		l, w, c := countMetrics(data)
		totL += l
		totW += w
		totC += c
		formatRow(l, w, c, target)
	}

	if len(files) > 1 {
		formatRow(totL, totW, totC, "total")
	}

	return handledExit(exitCode, anyHit)
}

// --- diff ---

func (e *Engine) builtinDiff(hc interp.HandlerContext, args []string, opts types.RunOptions, f *fence.Fence) builtinOutcome {
	unified := false
	ctxLines := 3
	var files []string
	parsingFlags := true

	for i := 0; i < len(args); i++ {
		a := args[i]
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			switch {
			case a == "-u" || a == "--unified":
				unified = true
			case a == "-U":
				if i+1 >= len(args) {
					_, _ = fmt.Fprintln(hc.Stderr, "diff: option requires an argument -- U")
					return handledExit(2, false)
				}
				i++
				n, ok := parseNonNegStrict(args[i])
				if !ok {
					return fallbackFor(fmt.Sprintf("unsupported -U value %q", args[i]))
				}
				unified = true
				ctxLines = n
			case strings.HasPrefix(a, "-U"):
				n, ok := parseNonNegStrict(a[2:])
				if !ok {
					return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
				}
				unified = true
				ctxLines = n
			case strings.HasPrefix(a, "--unified="):
				n, ok := parseNonNegStrict(strings.TrimPrefix(a, "--unified="))
				if !ok {
					return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
				}
				unified = true
				ctxLines = n
			default:
				return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
			}
			continue
		}
		files = append(files, a)
	}

	if len(files) != 2 {
		_, _ = fmt.Fprintln(hc.Stderr, "diff: usage: diff [-u] <file1> <file2>")
		return handledExit(2, false)
	}

	dataA, hitA, err := e.readFencedFile(hc.Dir, files[0], opts.Fresh, f)
	if err != nil {
		_, _ = fmt.Fprintf(hc.Stderr, "diff: %s: %v\n", files[0], err)
		return handledExit(2, false)
	}
	dataB, hitB, err := e.readFencedFile(hc.Dir, files[1], opts.Fresh, f)
	if err != nil {
		_, _ = fmt.Fprintf(hc.Stderr, "diff: %s: %v\n", files[1], err)
		return handledExit(2, hitA)
	}
	anyHit := hitA || hitB

	if bytes.Equal(dataA, dataB) {
		return handledOK(anyHit)
	}

	linesA := splitTextLines(dataA)
	linesB := splitTextLines(dataB)
	edits := myersDiff(linesA, linesB)

	// Always emit clean unified format for -u (and readable unified format by default).
	_ = unified
	out := formatUnifiedDiff(files[0], files[1], edits, ctxLines)
	_, _ = io.WriteString(hc.Stdout, out)
	return handledExit(1, anyHit)
}

type diffOp byte

const (
	diffEqual  diffOp = ' '
	diffDelete diffOp = '-'
	diffInsert diffOp = '+'
)

type diffLine struct {
	op   diffOp
	text string
	oldN int // 1-based line in A (0 if insert)
	newN int // 1-based line in B (0 if delete)
}

// myersDiff computes a shortest edit script between a and b in O((N+M)*D) time.
func myersDiff(a, b []string) []diffLine {
	n, m := len(a), len(b)
	maxD := n + m
	if maxD == 0 {
		return nil
	}

	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, min(maxD+1, 256))

	foundD := -1
	for d := 0; d <= maxD; d++ {
		snap := make([]int, len(v))
		copy(snap, v)
		trace = append(trace, snap)

		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}

	// Backtrack from (n, m) to (0, 0).
	rev := make([]diffLine, 0, n+m)
	x, y := n, m
	for d := foundD; d > 0; d-- {
		vPrev := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && vPrev[offset+k-1] < vPrev[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := vPrev[offset+prevK]
		prevY := prevX - prevK

		for x > prevX && y > prevY {
			rev = append(rev, diffLine{op: diffEqual, text: a[x-1], oldN: x, newN: y})
			x--
			y--
		}
		if x == prevX {
			rev = append(rev, diffLine{op: diffInsert, text: b[y-1], newN: y})
			y--
		} else {
			rev = append(rev, diffLine{op: diffDelete, text: a[x-1], oldN: x})
			x--
		}
	}
	for x > 0 && y > 0 {
		rev = append(rev, diffLine{op: diffEqual, text: a[x-1], oldN: x, newN: y})
		x--
		y--
	}

	// Reverse in place.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func formatUnifiedDiff(nameA, nameB string, edits []diffLine, ctxLines int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", nameA, nameB)

	type hunkRange struct{ start, end int }
	var hunks []hunkRange

	for i, ed := range edits {
		if ed.op == diffEqual {
			continue
		}
		lo := max(0, i-ctxLines)
		hi := min(len(edits), i+ctxLines+1)
		if len(hunks) > 0 && lo <= hunks[len(hunks)-1].end {
			hunks[len(hunks)-1].end = hi
		} else {
			hunks = append(hunks, hunkRange{start: lo, end: hi})
		}
	}

	for _, h := range hunks {
		slice := edits[h.start:h.end]
		oldStart, oldCount := 0, 0
		newStart, newCount := 0, 0
		for _, ed := range slice {
			if ed.op != diffInsert {
				if oldStart == 0 {
					oldStart = ed.oldN
				}
				oldCount++
			}
			if ed.op != diffDelete {
				if newStart == 0 {
					newStart = ed.newN
				}
				newCount++
			}
		}
		if oldCount == 0 && h.start > 0 {
			for k := h.start - 1; k >= 0; k-- {
				if edits[k].oldN > 0 {
					oldStart = edits[k].oldN
					break
				}
			}
		}
		if newCount == 0 && h.start > 0 {
			for k := h.start - 1; k >= 0; k-- {
				if edits[k].newN > 0 {
					newStart = edits[k].newN
					break
				}
			}
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for _, ed := range slice {
			b.WriteByte(byte(ed.op))
			b.WriteString(ed.text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// --- basename / dirname / date / whoami / hostname / env / printenv ---

func builtinBasename(hc interp.HandlerContext, args []string) builtinOutcome {
	var pos []string
	parsingFlags := true
	for _, a := range args {
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
		}
		pos = append(pos, a)
	}
	if len(pos) < 1 || len(pos) > 2 {
		_, _ = fmt.Fprintln(hc.Stderr, "basename: usage: basename <path> [suffix]")
		return handledExit(2, false)
	}
	p := strings.ReplaceAll(pos[0], "\\", "/")
	trimmed := strings.TrimRight(p, "/")
	var base string
	if trimmed == "" {
		if strings.HasPrefix(p, "/") {
			base = "/"
		} else {
			base = ""
		}
	} else {
		if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
			base = trimmed[idx+1:]
		} else {
			base = trimmed
		}
	}
	if len(pos) == 2 && pos[1] != "" && base != pos[1] {
		base = strings.TrimSuffix(base, pos[1])
	}
	_, _ = fmt.Fprintln(hc.Stdout, base)
	return handledOK(false)
}

func builtinDirname(hc interp.HandlerContext, args []string) builtinOutcome {
	var pos []string
	parsingFlags := true
	for _, a := range args {
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
		}
		pos = append(pos, a)
	}
	if len(pos) != 1 {
		_, _ = fmt.Fprintln(hc.Stderr, "dirname: usage: dirname <path>")
		return handledExit(2, false)
	}
	p := strings.ReplaceAll(pos[0], "\\", "/")
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		if strings.HasPrefix(p, "/") {
			_, _ = fmt.Fprintln(hc.Stdout, "/")
		} else {
			_, _ = fmt.Fprintln(hc.Stdout, ".")
		}
		return handledOK(false)
	}
	idx := strings.LastIndexByte(trimmed, '/')
	if idx < 0 {
		_, _ = fmt.Fprintln(hc.Stdout, ".")
		return handledOK(false)
	}
	dir := strings.TrimRight(trimmed[:idx], "/")
	if dir == "" {
		dir = "/"
	}
	_, _ = fmt.Fprintln(hc.Stdout, dir)
	return handledOK(false)
}

func builtinDate(hc interp.HandlerContext, args []string) builtinOutcome {
	useUTC := false
	isoMode := false
	formatStr := ""

	for _, a := range args {
		switch {
		case a == "-u" || a == "--utc" || a == "--universal":
			useUTC = true
		case a == "-I" || a == "--iso-8601":
			isoMode = true
		case strings.HasPrefix(a, "+"):
			if formatStr != "" {
				return fallbackFor("multiple date formats")
			}
			formatStr = a[1:]
		default:
			return fallbackFor(fmt.Sprintf("unsupported argument %q", a))
		}
	}

	now := time.Now()
	if useUTC {
		now = now.UTC()
	}

	if formatStr != "" {
		rendered, ok := formatStrftime(now, formatStr)
		if !ok {
			return fallbackFor(fmt.Sprintf("unsupported date format %q", "+"+formatStr))
		}
		_, _ = fmt.Fprintln(hc.Stdout, rendered)
		return handledOK(false)
	}
	if isoMode {
		_, _ = fmt.Fprintln(hc.Stdout, now.Format("2006-01-02"))
		return handledOK(false)
	}
	_, _ = fmt.Fprintln(hc.Stdout, now.Format(time.UnixDate))
	return handledOK(false)
}

func formatStrftime(t time.Time, fmtStr string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(fmtStr); i++ {
		if fmtStr[i] != '%' {
			b.WriteByte(fmtStr[i])
			continue
		}
		if i+1 >= len(fmtStr) {
			return "", false
		}
		i++
		switch fmtStr[i] {
		case '%':
			b.WriteByte('%')
		case 'Y':
			b.WriteString(t.Format("2006"))
		case 'm':
			b.WriteString(t.Format("01"))
		case 'd':
			b.WriteString(t.Format("02"))
		case 'H':
			b.WriteString(t.Format("15"))
		case 'M':
			b.WriteString(t.Format("04"))
		case 'S':
			b.WriteString(t.Format("05"))
		case 'F':
			b.WriteString(t.Format("2006-01-02"))
		case 'T':
			b.WriteString(t.Format("15:04:05"))
		case 's':
			b.WriteString(strconv.FormatInt(t.Unix(), 10))
		case 'Z':
			b.WriteString(t.Format("MST"))
		case 'z':
			b.WriteString(t.Format("-0700"))
		case 'a':
			b.WriteString(t.Format("Mon"))
		case 'A':
			b.WriteString(t.Format("Monday"))
		case 'b':
			b.WriteString(t.Format("Jan"))
		case 'B':
			b.WriteString(t.Format("January"))
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		default:
			return "", false
		}
	}
	return b.String(), true
}

func builtinWhoami(hc interp.HandlerContext, args []string) builtinOutcome {
	if len(args) > 0 {
		return fallbackFor(fmt.Sprintf("unsupported argument %q", args[0]))
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		_, _ = fmt.Fprintln(hc.Stdout, u.Username)
		return handledOK(false)
	}
	if v := hc.Env.Get("USERNAME").Str; v != "" {
		_, _ = fmt.Fprintln(hc.Stdout, v)
		return handledOK(false)
	}
	if v := hc.Env.Get("USER").Str; v != "" {
		_, _ = fmt.Fprintln(hc.Stdout, v)
		return handledOK(false)
	}
	_, _ = fmt.Fprintln(hc.Stderr, "whoami: unable to determine current user")
	return handledExit(1, false)
}

func builtinHostname(hc interp.HandlerContext, args []string) builtinOutcome {
	if len(args) > 0 {
		return fallbackFor(fmt.Sprintf("unsupported argument %q", args[0]))
	}
	h, err := os.Hostname()
	if err != nil {
		_, _ = fmt.Fprintf(hc.Stderr, "hostname: %v\n", err)
		return handledExit(1, false)
	}
	_, _ = fmt.Fprintln(hc.Stdout, h)
	return handledOK(false)
}

func builtinEnv(hc interp.HandlerContext, args []string) builtinOutcome {
	if len(args) > 0 {
		return fallbackFor(fmt.Sprintf("unsupported argument %q", args[0]))
	}
	printExportedEnv(hc)
	return handledOK(false)
}

func builtinPrintenv(hc interp.HandlerContext, args []string) builtinOutcome {
	var names []string
	parsingFlags := true
	for _, a := range args {
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
		}
		names = append(names, a)
	}

	if len(names) == 0 {
		printExportedEnv(hc)
		return handledOK(false)
	}

	exitCode := 0
	for _, name := range names {
		vr := hc.Env.Get(name)
		if !vr.IsSet() || !vr.Exported {
			exitCode = 1
			continue
		}
		_, _ = fmt.Fprintln(hc.Stdout, vr.String())
	}
	return handledExit(exitCode, false)
}

func printExportedEnv(hc interp.HandlerContext) {
	if hc.Env == nil {
		return
	}
	var pairs []string
	hc.Env.Each(func(name string, vr expand.Variable) bool {
		if vr.Exported && vr.IsSet() {
			pairs = append(pairs, name+"="+vr.String())
		}
		return true
	})
	sort.Strings(pairs)
	for _, p := range pairs {
		_, _ = fmt.Fprintln(hc.Stdout, p)
	}
}

// --- fetch ---

func (e *Engine) builtinFetch(ctx context.Context, hc interp.HandlerContext, args []string) builtinOutcome {
	var fopts types.FetchOptions
	var pos []string
	parsingFlags := true

	for i := 0; i < len(args); i++ {
		a := args[i]
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && strings.HasPrefix(a, "-") && a != "-" {
			nextVal := func(flagName string) (string, bool) {
				if idx := strings.IndexByte(a, '='); idx >= 0 {
					return a[idx+1:], true
				}
				if i+1 >= len(args) {
					_, _ = fmt.Fprintf(hc.Stderr, "fetch: option %s requires an argument\n", flagName)
					return "", false
				}
				i++
				return args[i], true
			}

			switch {
			case a == "--fresh":
				fopts.Fresh = true
			case a == "--raw":
				fopts.Raw = true
			case a == "--allow-loopback":
				fopts.AllowLoopback = true
			case a == "--max-chars" || strings.HasPrefix(a, "--max-chars="):
				val, ok := nextVal("--max-chars")
				if !ok {
					return handledExit(2, false)
				}
				n, err := strconv.Atoi(val)
				if err != nil {
					_, _ = fmt.Fprintf(hc.Stderr, "fetch: invalid --max-chars %q: %v\n", val, err)
					return handledExit(2, false)
				}
				fopts.MaxChars = n
			case a == "--query" || strings.HasPrefix(a, "--query="):
				val, ok := nextVal("--query")
				if !ok {
					return handledExit(2, false)
				}
				fopts.Query = val
			case a == "--section" || strings.HasPrefix(a, "--section="):
				val, ok := nextVal("--section")
				if !ok {
					return handledExit(2, false)
				}
				fopts.Section = val
			case a == "--find" || strings.HasPrefix(a, "--find="):
				val, ok := nextVal("--find")
				if !ok {
					return handledExit(2, false)
				}
				fopts.Find = val
			case a == "--lines" || strings.HasPrefix(a, "--lines="):
				val, ok := nextVal("--lines")
				if !ok {
					return handledExit(2, false)
				}
				fopts.Lines = val
			default:
				_, _ = fmt.Fprintf(hc.Stderr, "fetch: unknown flag %q\n", a)
				return handledExit(2, false)
			}
			continue
		}
		pos = append(pos, a)
	}

	if len(pos) != 1 {
		_, _ = fmt.Fprintln(hc.Stderr, "fetch: usage: fetch [--fresh] [--raw] [--max-chars N] [--query Q] [--section S] [--find F] [--lines A-B] <url>")
		return handledExit(2, false)
	}
	fopts.URL = pos[0]

	if e.fetcher == nil {
		_, _ = fmt.Fprintln(hc.Stderr, "fetch: web fetcher is not configured")
		return handledExit(1, false)
	}

	fres := e.fetcher.Fetch(ctx, fopts)
	if fres.Error != "" {
		_, _ = fmt.Fprintf(hc.Stderr, "fetch: %s\n", fres.Error)
		return handledExit(1, fres.CacheHit)
	}
	if fres.Distilled != "" {
		_, _ = io.WriteString(hc.Stdout, fres.Distilled)
	}
	return handledOK(fres.CacheHit)
}

// --- line splitting helpers ---

func splitTextLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	s := string(data)
	if strings.HasSuffix(s, "\n") {
		s = s[:len(s)-1]
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}

func splitLinesKeepTerm(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			out = append(out, string(data[start:i+1]))
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, string(data[start:]))
	}
	return out
}
