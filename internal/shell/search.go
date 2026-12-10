package shell

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"mvdan.cc/sh/v3/interp"

	"gofastsh/internal/fence"
	"gofastsh/internal/types"
)

var defaultSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"target":       true,
	"dist":         true,
	".hg":          true,
	".svn":         true,
	"__pycache__":  true,
}

type searchCandidate struct {
	absPath     string
	displayPath string
}

type searchMatcher struct {
	fixed          bool
	ignoreCase     bool
	invert         bool
	literals       []string   // already lowercased when ignoreCase && fixed
	literalBytes   [][]byte   // exact case-sensitive byte needles (AVX2 SIMD fast-path)
	asciiLowerLits [][]byte   // ASCII-only lowercased byte needles for case-insensitive fast-path
	prefixNeedles  [][]byte   // optional regex literal prefixes (non-empty only when EVERY regex has one)
	regexps        []*regexp.Regexp
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func newSearchMatcher(patterns []string, fixed, ignoreCase, invert bool) (*searchMatcher, error) {
	// Auto-promote pure literal regex patterns (containing no regex metacharacters)
	// to SIMD literal matching for 5-15x faster scanning.
	if !fixed {
		allLiteral := len(patterns) > 0
		for _, p := range patterns {
			if regexp.QuoteMeta(p) != p {
				allLiteral = false
				break
			}
		}
		if allLiteral {
			fixed = true
		}
	}

	m := &searchMatcher{
		fixed:      fixed,
		ignoreCase: ignoreCase,
		invert:     invert,
	}
	if fixed {
		m.literals = make([]string, len(patterns))
		allASCII := true
		for i, p := range patterns {
			if ignoreCase {
				m.literals[i] = strings.ToLower(p)
				if !isPureASCII(p) {
					allASCII = false
				}
			} else {
				m.literals[i] = p
			}
		}
		if !ignoreCase {
			m.literalBytes = make([][]byte, len(patterns))
			for i, p := range patterns {
				m.literalBytes[i] = []byte(p)
			}
		} else if allASCII {
			m.asciiLowerLits = make([][]byte, len(m.literals))
			for i, lp := range m.literals {
				m.asciiLowerLits[i] = []byte(lp)
			}
		}
		return m, nil
	}
	m.regexps = make([]*regexp.Regexp, len(patterns))
	allHavePrefix := len(patterns) > 0 && !ignoreCase
	var prefixes [][]byte
	for i, p := range patterns {
		expr := p
		if ignoreCase {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("invalid pattern %q: %w", p, err)
		}
		m.regexps[i] = re
		if allHavePrefix {
			if pref, _ := re.LiteralPrefix(); len(pref) >= 2 {
				prefixes = append(prefixes, []byte(pref))
			} else {
				allHavePrefix = false
			}
		}
	}
	if allHavePrefix {
		m.prefixNeedles = prefixes
	}
	return m, nil
}

// couldMatchFile runs a whole-file AVX2 SIMD pre-check before splitting any lines.
// Returns false only when the file is mathematically guaranteed to have 0 matching lines.
func (m *searchMatcher) couldMatchFile(data []byte) bool {
	if m.invert {
		return true
	}
	if len(m.literalBytes) > 0 {
		for _, lit := range m.literalBytes {
			if len(lit) == 0 || bytes.Contains(data, lit) {
				return true
			}
		}
		return false
	}
	if len(m.prefixNeedles) > 0 {
		for _, pref := range m.prefixNeedles {
			if bytes.Contains(data, pref) {
				return true
			}
		}
		return false
	}
	return true
}

func asciiContainsFold(hay, lowerNeedle []byte) bool {
	nlen := len(lowerNeedle)
	if nlen == 0 {
		return true
	}
	if len(hay) < nlen {
		return false
	}
	firstLower := lowerNeedle[0]
	firstUpper := firstLower
	if firstLower >= 'a' && firstLower <= 'z' {
		firstUpper = firstLower - ('a' - 'A')
	}
	limit := len(hay) - nlen
	for i := 0; i <= limit; i++ {
		b := hay[i]
		if b != firstLower && b != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < nlen; j++ {
			hb := hay[i+j]
			if hb >= 'A' && hb <= 'Z' {
				hb += 'a' - 'A'
			}
			if hb != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func (m *searchMatcher) matchBytes(line []byte) bool {
	matched := false
	if len(m.literalBytes) > 0 {
		for _, lit := range m.literalBytes {
			if bytes.Contains(line, lit) {
				matched = true
				break
			}
		}
	} else if len(m.asciiLowerLits) > 0 {
		for _, lit := range m.asciiLowerLits {
			if asciiContainsFold(line, lit) {
				matched = true
				break
			}
		}
	} else if m.fixed {
		hay := strings.ToLower(string(line))
		for _, lit := range m.literals {
			if strings.Contains(hay, lit) {
				matched = true
				break
			}
		}
	} else {
		for _, re := range m.regexps {
			if re.Match(line) {
				matched = true
				break
			}
		}
	}
	if m.invert {
		return !matched
	}
	return matched
}

// countSingleLiteralLines counts lines containing needle using AVX2 bytes.Index,
// jumping directly past non-matching regions without splitting lines.
func countSingleLiteralLines(data, needle []byte) int {
	if len(needle) == 0 {
		if len(data) == 0 {
			return 0
		}
		n := bytes.Count(data, []byte{'\n'})
		if data[len(data)-1] != '\n' {
			n++
		}
		return n
	}
	count := 0
	rem := data
	for len(rem) > 0 {
		idx := bytes.Index(rem, needle)
		if idx < 0 {
			break
		}
		count++
		nl := bytes.IndexByte(rem[idx+len(needle):], '\n')
		if nl < 0 {
			break
		}
		rem = rem[idx+len(needle)+nl+1:]
	}
	return count
}

func (m *searchMatcher) matchLine(line string) bool {
	return m.matchBytes([]byte(line))
}

type globFilter struct {
	include []string
	exclude []string
}

func newGlobFilter(globs []string) globFilter {
	var gf globFilter
	for _, g := range globs {
		if strings.HasPrefix(g, "!") {
			gf.exclude = append(gf.exclude, strings.TrimPrefix(g, "!"))
		} else {
			gf.include = append(gf.include, g)
		}
	}
	return gf
}

func (gf globFilter) match(relSlash string) bool {
	base := relSlash
	if idx := strings.LastIndexByte(relSlash, '/'); idx >= 0 {
		base = relSlash[idx+1:]
	}
	if len(gf.include) > 0 {
		ok := false
		for _, pat := range gf.include {
			if matchGlobAny(pat, relSlash, base) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	for _, pat := range gf.exclude {
		if matchGlobAny(pat, relSlash, base) {
			return false
		}
	}
	return true
}

func matchGlobAny(pat, relSlash, base string) bool {
	pat = strings.ReplaceAll(pat, "\\", "/")
	if strings.Contains(pat, "/") {
		return globMatch(pat, relSlash)
	}
	return globMatch(pat, base) || globMatch(pat, relSlash)
}

// globMatch supports *, ?, [...], and ** (zero or more path segments).
func globMatch(pattern, target string) bool {
	pattern = strings.ReplaceAll(pattern, "\\", "/")
	target = strings.ReplaceAll(target, "\\", "/")
	if runtime.GOOS == "windows" {
		pattern = strings.ToLower(pattern)
		target = strings.ToLower(target)
	}
	if !strings.Contains(pattern, "**") {
		ok, err := filepath.Match(pattern, target)
		return err == nil && ok
	}
	reExpr := globToRegex(pattern)
	re, err := regexp.Compile(reExpr)
	if err != nil {
		return false
	}
	return re.MatchString(target)
}

func globToRegex(pattern string) string {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '*' {
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				if i+2 < len(pattern) && pattern[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		} else if pattern[i] == '?' {
			b.WriteString("[^/]")
		} else {
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	b.WriteString("$")
	return b.String()
}

func isBinaryContent(data []byte) bool {
	limit := len(data)
	if limit > 8192 {
		limit = 8192
	}
	return bytes.IndexByte(data[:limit], 0) >= 0
}

// --- rg / grep ---

func (e *Engine) builtinSearch(
	ctx context.Context,
	hc interp.HandlerContext,
	cmdName string,
	args []string,
	opts types.RunOptions,
	f *fence.Fence,
) builtinOutcome {
	var (
		ignoreCase  bool
		lineNumber  bool
		countOnly   bool
		countsMode  bool
		filesOnly   bool
		fixedString bool
		invertMatch bool
		recursive   = cmdName == "rg"
		patterns    []string
		globs       []string
		pos         []string
	)

	parsingFlags := true
	for i := 0; i < len(args); i++ {
		a := args[i]
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			if strings.HasPrefix(a, "--") {
				switch {
				case a == "--ignore-case":
					ignoreCase = true
				case a == "--line-number":
					lineNumber = true
				case a == "--count":
					countOnly = true
				case a == "--counts":
					countOnly = true
					countsMode = true
				case a == "--files-with-matches":
					filesOnly = true
				case a == "--fixed-strings":
					fixedString = true
				case a == "--invert-match":
					invertMatch = true
				case a == "--recursive":
					recursive = true
				case a == "--regexp":
					if i+1 >= len(args) {
						_, _ = fmt.Fprintf(hc.Stderr, "%s: option --regexp requires an argument\n", cmdName)
						return handledExit(2, false)
					}
					i++
					patterns = append(patterns, args[i])
				case strings.HasPrefix(a, "--regexp="):
					patterns = append(patterns, strings.TrimPrefix(a, "--regexp="))
				case a == "--glob":
					if i+1 >= len(args) {
						_, _ = fmt.Fprintf(hc.Stderr, "%s: option --glob requires an argument\n", cmdName)
						return handledExit(2, false)
					}
					i++
					globs = append(globs, args[i])
				case strings.HasPrefix(a, "--glob="):
					globs = append(globs, strings.TrimPrefix(a, "--glob="))
				default:
					return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
				}
				continue
			}

			// Short flags (may be combined like -in, -rn, or carry inline arg like -ePAT / -gGLOB).
			short := a[1:]
			for j := 0; j < len(short); j++ {
				switch short[j] {
				case 'i':
					ignoreCase = true
				case 'n':
					lineNumber = true
				case 'c':
					countOnly = true
				case 'l':
					filesOnly = true
				case 'F':
					fixedString = true
				case 'v':
					invertMatch = true
				case 'r', 'R':
					recursive = true
				case 'e':
					if j+1 < len(short) {
						patterns = append(patterns, short[j+1:])
						j = len(short)
					} else {
						if i+1 >= len(args) {
							_, _ = fmt.Fprintf(hc.Stderr, "%s: option -e requires an argument\n", cmdName)
							return handledExit(2, false)
						}
						i++
						patterns = append(patterns, args[i])
					}
				case 'g':
					if j+1 < len(short) {
						globs = append(globs, short[j+1:])
						j = len(short)
					} else {
						if i+1 >= len(args) {
							_, _ = fmt.Fprintf(hc.Stderr, "%s: option -g requires an argument\n", cmdName)
							return handledExit(2, false)
						}
						i++
						globs = append(globs, args[i])
					}
				default:
					return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
				}
			}
			continue
		}
		pos = append(pos, a)
	}

	if len(patterns) == 0 {
		if len(pos) == 0 {
			_, _ = fmt.Fprintf(hc.Stderr, "%s: missing search pattern\n", cmdName)
			return handledExit(2, false)
		}
		patterns = append(patterns, pos[0])
		pos = pos[1:]
	}

	matcher, err := newSearchMatcher(patterns, fixedString, ignoreCase, invertMatch)
	if err != nil {
		_, _ = fmt.Fprintf(hc.Stderr, "%s: %v\n", cmdName, err)
		return handledExit(2, false)
	}

	// Determine stdin vs filesystem search.
	if len(pos) == 0 && hc.Stdin != nil {
		return searchStdin(hc, matcher, lineNumber, countOnly, filesOnly)
	}
	if len(pos) == 1 && pos[0] == "-" {
		return searchStdin(hc, matcher, lineNumber, countOnly, filesOnly)
	}
	if len(pos) == 0 {
		if !recursive {
			// grep without -r and without piped stdin reads empty input -> 0 matches.
			return handledExit(1, false)
		}
		pos = []string{"."}
	}

	gf := newGlobFilter(globs)
	var candidates []searchCandidate
	hasDirTarget := false
	hasErr := false

	for _, target := range pos {
		if target == "-" {
			// Stdin mixed with file targets is rare; skip cleanly or fail closed.
			return fallbackFor("mixed stdin and file targets")
		}
		resolved, err := f.ResolvePath(hc.Dir, target)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "%s: %s: %v\n", cmdName, target, err)
			hasErr = true
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "%s: %s: %v\n", cmdName, target, err)
			hasErr = true
			continue
		}
		if info.IsDir() {
			if !recursive {
				_, _ = fmt.Fprintf(hc.Stderr, "%s: %s: is a directory\n", cmdName, target)
				hasErr = true
				continue
			}
			hasDirTarget = true
			walked, werr := e.walkSearchFilesCached(ctx, resolved, nativeDir(hc.Dir), f, gf, opts.Fresh)
			if werr != nil {
				_, _ = fmt.Fprintf(hc.Stderr, "%s: %s: %v\n", cmdName, target, werr)
				hasErr = true
			}
			candidates = append(candidates, walked...)
		} else {
			disp := relativeDisplayPath(nativeDir(hc.Dir), resolved, target)
			if len(globs) == 0 || gf.match(disp) {
				candidates = append(candidates, searchCandidate{
					absPath:     resolved,
					displayPath: disp,
				})
			}
		}
	}

	if hasErr && len(candidates) == 0 {
		return handledExit(2, false)
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].displayPath < candidates[j].displayPath
	})

	type fileMatch struct {
		displayPath string
		count       int
		lines       []matchedLine
		err         error
	}

	results := make([]fileMatch, len(candidates))
	var anyHit atomic.Bool

	workers := runtime.NumCPU()
	if workers > 16 {
		workers = 16
	}
	if workers > len(candidates) {
		workers = len(candidates)
	}
	if workers < 1 {
		workers = 1
	}

	fastSingleLitCount := countOnly && !filesOnly && !matcher.invert && len(matcher.literalBytes) == 1
	var singleNeedle []byte
	if fastSingleLitCount {
		singleNeedle = matcher.literalBytes[0]
	}

	var nextIdx atomic.Int64
	totalCands := int64(len(candidates))

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if int64(idx) >= totalCands {
					return
				}
				cand := candidates[idx]
				data, hit, rerr := e.cache.ReadFileView(cand.absPath, opts.Fresh, hasDirTarget)
				if hit {
					anyHit.Store(true)
				}
				if rerr != nil {
					results[idx] = fileMatch{displayPath: cand.displayPath, err: rerr}
					continue
				}
				if isBinaryContent(data) {
					continue
				}
				// Whole-file AVX2 SIMD fast-reject before touching any lines.
				if !matcher.couldMatchFile(data) {
					continue
				}
				fm := fileMatch{displayPath: cand.displayPath}
				if filesOnly && !matcher.invert && len(matcher.literalBytes) > 0 {
					// Already confirmed via couldMatchFile!
					fm.count = 1
					results[idx] = fm
					continue
				}
				if fastSingleLitCount {
					fm.count = countSingleLiteralLines(data, singleNeedle)
					results[idx] = fm
					continue
				}
				// Zero-allocation byte-slice line iteration; only allocate string for matching lines.
				rem := data
				lineNum := 0
				for len(rem) > 0 {
					lineNum++
					var line []byte
					if nl := bytes.IndexByte(rem, '\n'); nl >= 0 {
						line = rem[:nl]
						rem = rem[nl+1:]
					} else {
						line = rem
						rem = nil
					}
					if len(line) > 0 && line[len(line)-1] == '\r' {
						line = line[:len(line)-1]
					}
					if matcher.matchBytes(line) {
						fm.count++
						if filesOnly {
							break
						}
						if !countOnly {
							fm.lines = append(fm.lines, matchedLine{num: lineNum, text: string(line)})
						}
					}
				}
				results[idx] = fm
			}
		}()
	}
	wg.Wait()

	showFilename := hasDirTarget || len(pos) > 1 || countsMode
	showLineNum := lineNumber || (cmdName == "rg" && !countOnly && !filesOnly)

	totalMatches := 0
	for _, fm := range results {
		if fm.err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "%s: %s: %v\n", cmdName, fm.displayPath, fm.err)
			hasErr = true
			continue
		}
		if fm.count == 0 {
			continue
		}
		totalMatches += fm.count
		if filesOnly {
			_, _ = fmt.Fprintln(hc.Stdout, fm.displayPath)
			continue
		}
		if countOnly {
			if showFilename {
				_, _ = fmt.Fprintf(hc.Stdout, "%s:%d\n", fm.displayPath, fm.count)
			} else {
				_, _ = fmt.Fprintf(hc.Stdout, "%d\n", fm.count)
			}
			continue
		}
		for _, ml := range fm.lines {
			switch {
			case showFilename && showLineNum:
				_, _ = fmt.Fprintf(hc.Stdout, "%s:%d:%s\n", fm.displayPath, ml.num, ml.text)
			case showFilename:
				_, _ = fmt.Fprintf(hc.Stdout, "%s:%s\n", fm.displayPath, ml.text)
			case showLineNum:
				_, _ = fmt.Fprintf(hc.Stdout, "%d:%s\n", ml.num, ml.text)
			default:
				_, _ = fmt.Fprintln(hc.Stdout, ml.text)
			}
		}
	}

	if hasErr {
		return handledExit(2, anyHit.Load())
	}
	if totalMatches == 0 {
		return handledExit(1, anyHit.Load())
	}
	return handledOK(anyHit.Load())
}

type matchedLine struct {
	num  int
	text string
}

func searchStdin(hc interp.HandlerContext, matcher *searchMatcher, showLineNum, countOnly, filesOnly bool) builtinOutcome {
	data, err := readStdinBytes(hc.Stdin)
	if err != nil {
		_, _ = fmt.Fprintf(hc.Stderr, "grep: stdin: %v\n", err)
		return handledExit(2, false)
	}
	lines := splitTextLines(data)
	count := 0
	for i, line := range lines {
		if matcher.matchLine(line) {
			count++
			if filesOnly {
				_, _ = fmt.Fprintln(hc.Stdout, "(standard input)")
				return handledOK(false)
			}
			if !countOnly {
				if showLineNum {
					_, _ = fmt.Fprintf(hc.Stdout, "%d:%s\n", i+1, line)
				} else {
					_, _ = fmt.Fprintln(hc.Stdout, line)
				}
			}
		}
	}
	if countOnly {
		_, _ = fmt.Fprintf(hc.Stdout, "%d\n", count)
	}
	if count == 0 {
		return handledExit(1, false)
	}
	return handledOK(false)
}

func (e *Engine) walkSearchFilesCached(ctx context.Context, rootAbs, cwd string, f *fence.Fence, gf globFilter, fresh bool) ([]searchCandidate, error) {
	entries, _, err := e.cache.WalkDirCached(rootAbs, defaultSkipDirs, fresh)
	if err != nil {
		return nil, err
	}
	fenceActive := f != nil && f.Enabled()
	relPrefix := ""
	if rel, rerr := filepath.Rel(cwd, rootAbs); rerr == nil && !strings.HasPrefix(rel, "..") && rel != "." {
		relPrefix = filepath.ToSlash(rel) + "/"
	}
	hasGlobs := len(gf.include) > 0 || len(gf.exclude) > 0
	out := make([]searchCandidate, 0, len(entries))
	for _, ent := range entries {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if ent.IsDir {
			continue
		}
		targetPath := ent.AbsPath
		if fenceActive {
			resolved, rerr := f.ResolvePath(cwd, ent.AbsPath)
			if rerr != nil {
				continue
			}
			targetPath = resolved
		}
		disp := ent.RelSlash
		if relPrefix != "" {
			disp = relPrefix + ent.RelSlash
		}
		if hasGlobs && !gf.match(disp) {
			continue
		}
		out = append(out, searchCandidate{
			absPath:     targetPath,
			displayPath: disp,
		})
	}
	return out, nil
}

func relativeDisplayPath(cwd, absPath, fallback string) string {
	if rel, err := filepath.Rel(cwd, absPath); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(fallback)
}

// --- fd ---

func (e *Engine) builtinFD(
	ctx context.Context,
	hc interp.HandlerContext,
	args []string,
	opts types.RunOptions,
	f *fence.Fence,
) builtinOutcome {
	var (
		wantFiles     bool
		wantDirs      bool
		exts          []string
		globMode      bool
		ignoreCase    bool
		caseSensitive bool
		maxDepth      = -1
		pos           []string
	)

	parsingFlags := true
	for i := 0; i < len(args); i++ {
		a := args[i]
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			takeNext := func(flag string) (string, bool) {
				if i+1 >= len(args) {
					_, _ = fmt.Fprintf(hc.Stderr, "fd: option %s requires an argument\n", flag)
					return "", false
				}
				i++
				return args[i], true
			}

			switch {
			case a == "-t" || a == "--type":
				val, ok := takeNext(a)
				if !ok {
					return handledExit(2, false)
				}
				if !applyFDType(val, &wantFiles, &wantDirs) {
					_, _ = fmt.Fprintf(hc.Stderr, "fd: invalid type %q (expected f|d)\n", val)
					return handledExit(2, false)
				}
			case strings.HasPrefix(a, "--type="):
				val := strings.TrimPrefix(a, "--type=")
				if !applyFDType(val, &wantFiles, &wantDirs) {
					_, _ = fmt.Fprintf(hc.Stderr, "fd: invalid type %q (expected f|d)\n", val)
					return handledExit(2, false)
				}
			case strings.HasPrefix(a, "-t") && len(a) > 2:
				if !applyFDType(a[2:], &wantFiles, &wantDirs) {
					_, _ = fmt.Fprintf(hc.Stderr, "fd: invalid type %q (expected f|d)\n", a[2:])
					return handledExit(2, false)
				}
			case a == "-e" || a == "--extension":
				val, ok := takeNext(a)
				if !ok {
					return handledExit(2, false)
				}
				exts = append(exts, normalizeExt(val))
			case strings.HasPrefix(a, "--extension="):
				exts = append(exts, normalizeExt(strings.TrimPrefix(a, "--extension=")))
			case strings.HasPrefix(a, "-e") && len(a) > 2:
				exts = append(exts, normalizeExt(a[2:]))
			case a == "-g" || a == "--glob":
				globMode = true
			case a == "-i" || a == "--ignore-case":
				ignoreCase = true
				caseSensitive = false
			case a == "-s" || a == "--case-sensitive":
				caseSensitive = true
				ignoreCase = false
			case a == "-d" || a == "--max-depth":
				val, ok := takeNext(a)
				if !ok {
					return handledExit(2, false)
				}
				n, ok := parseNonNegStrict(val)
				if !ok {
					_, _ = fmt.Fprintf(hc.Stderr, "fd: invalid max-depth %q\n", val)
					return handledExit(2, false)
				}
				maxDepth = n
			case strings.HasPrefix(a, "--max-depth="):
				val := strings.TrimPrefix(a, "--max-depth=")
				n, ok := parseNonNegStrict(val)
				if !ok {
					_, _ = fmt.Fprintf(hc.Stderr, "fd: invalid max-depth %q\n", val)
					return handledExit(2, false)
				}
				maxDepth = n
			default:
				return fallbackFor(fmt.Sprintf("unsupported flag %q", a))
			}
			continue
		}
		pos = append(pos, a)
	}

	var pattern string
	var roots []string
	switch len(pos) {
	case 0:
		roots = []string{"."}
	case 1:
		// If a single positional argument resolves to an existing directory (e.g. `fd -e go src`),
		// treat it as the search root rather than a filename regex so intuitive invocations work.
		if !globMode {
			if resolved, rerr := f.ResolvePath(hc.Dir, pos[0]); rerr == nil {
				if info, serr := os.Stat(resolved); serr == nil && info.IsDir() {
					roots = []string{pos[0]}
					break
				}
			}
		}
		pattern = pos[0]
		roots = []string{"."}
	default:
		pattern = pos[0]
		roots = pos[1:]
	}

	var re *regexp.Regexp
	if pattern != "" && !globMode {
		expr := pattern
		// Smart-case like fd: case-insensitive unless -s or pattern has uppercase letters.
		ci := ignoreCase || (!caseSensitive && pattern == strings.ToLower(pattern))
		if ci {
			expr = "(?i)" + expr
		}
		compiled, err := regexp.Compile(expr)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "fd: invalid pattern %q: %v\n", pattern, err)
			return handledExit(2, false)
		}
		re = compiled
	}

	var matches []string
	hasErr := false

	for _, root := range roots {
		resolved, err := f.ResolvePath(hc.Dir, root)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "fd: %s: %v\n", root, err)
			hasErr = true
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "fd: %s: %v\n", root, err)
			hasErr = true
			continue
		}
		if !info.IsDir() {
			_, _ = fmt.Fprintf(hc.Stderr, "fd: %s: not a directory\n", root)
			hasErr = true
			continue
		}

		entries, _, werr := e.cache.WalkDirCached(resolved, defaultSkipDirs, opts.Fresh)
		if werr != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "fd: %s: %v\n", root, werr)
			hasErr = true
			continue
		}
		fenceActive := f != nil && f.Enabled()
		relPrefix := ""
		if rel, rerr := filepath.Rel(nativeDir(hc.Dir), resolved); rerr == nil && !strings.HasPrefix(rel, "..") && rel != "." {
			relPrefix = filepath.ToSlash(rel) + "/"
		}
		for _, ent := range entries {
			if ctx.Err() != nil {
				break
			}
			if maxDepth >= 0 && ent.Depth > maxDepth {
				continue
			}
			if fenceActive {
				if _, ferr := f.ResolvePath(hc.Dir, ent.AbsPath); ferr != nil {
					continue
				}
			}
			isDir := ent.IsDir
			if wantFiles || wantDirs {
				if isDir && !wantDirs {
					continue
				}
				if !isDir && !wantFiles {
					continue
				}
			}
			if len(exts) > 0 {
				if isDir {
					continue
				}
				fileExt := normalizeExt(ent.ExtLower)
				extOK := false
				for _, wantExt := range exts {
					if fileExt == wantExt {
						extOK = true
						break
					}
				}
				if !extOK {
					continue
				}
			}
			disp := ent.RelSlash
			if relPrefix != "" {
				disp = relPrefix + ent.RelSlash
			}
			if pattern != "" {
				if globMode {
					if !matchGlobAny(pattern, disp, ent.Name) {
						continue
					}
				} else if !re.MatchString(ent.Name) {
					continue
				}
			}
			matches = append(matches, disp)
		}
	}

	sort.Strings(matches)
	for _, m := range matches {
		_, _ = fmt.Fprintln(hc.Stdout, m)
	}
	if hasErr {
		return handledExit(1, false)
	}
	return handledOK(false)
}

func applyFDType(val string, wantFiles, wantDirs *bool) bool {
	switch strings.ToLower(val) {
	case "f", "file":
		*wantFiles = true
		return true
	case "d", "dir", "directory":
		*wantDirs = true
		return true
	default:
		return false
	}
}

func normalizeExt(ext string) string {
	ext = strings.TrimPrefix(strings.TrimSpace(ext), ".")
	return strings.ToLower(ext)
}
