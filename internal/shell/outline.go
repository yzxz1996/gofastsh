package shell

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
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

type outlineSymbol struct {
	line      int
	signature string
}

var supportedOutlineExts = map[string]bool{
	".go":   true,
	".rs":   true,
	".py":   true,
	".js":   true,
	".ts":   true,
	".tsx":  true,
	".jsx":  true,
	".mjs":  true,
	".cjs":  true,
	".java": true,
	".c":    true,
	".cpp":  true,
	".cc":   true,
	".cxx":  true,
	".h":    true,
	".hpp":  true,
}

func (e *Engine) builtinOutline(
	ctx context.Context,
	hc interp.HandlerContext,
	args []string,
	opts types.RunOptions,
	f *fence.Fence,
) builtinOutcome {
	var matchExpr string
	var targets []string
	parsingFlags := true

	for i := 0; i < len(args); i++ {
		a := args[i]
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && len(a) > 1 && a[0] == '-' {
			switch {
			case a == "--match" || a == "-m":
				if i+1 >= len(args) {
					_, _ = fmt.Fprintf(hc.Stderr, "outline: option %s requires an argument\n", a)
					return handledExit(2, false)
				}
				i++
				matchExpr = args[i]
			case strings.HasPrefix(a, "--match="):
				matchExpr = strings.TrimPrefix(a, "--match=")
			default:
				_, _ = fmt.Fprintf(hc.Stderr, "outline: unknown flag %q (usage: outline [--match REGEX] <path...>)\n", a)
				return handledExit(2, false)
			}
			continue
		}
		targets = append(targets, a)
	}

	var matchRe *regexp.Regexp
	var matchPreFilter []byte
	if matchExpr != "" {
		compiled, err := regexp.Compile(matchExpr)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "outline: invalid --match regex %q: %v\n", matchExpr, err)
			return handledExit(2, false)
		}
		matchRe = compiled
		if regexp.QuoteMeta(matchExpr) == matchExpr {
			matchPreFilter = []byte(matchExpr)
		} else if pref, _ := compiled.LiteralPrefix(); len(pref) >= 2 {
			matchPreFilter = []byte(pref)
		}
	}

	if len(targets) == 0 {
		targets = []string{"."}
	}

	var files []searchCandidate
	hasDirTarget := false
	hasErr := false
	for _, target := range targets {
		resolved, err := f.ResolvePath(hc.Dir, target)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "outline: %s: %v\n", target, err)
			hasErr = true
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "outline: %s: %v\n", target, err)
			hasErr = true
			continue
		}
		if info.IsDir() {
			hasDirTarget = true
			entries, _, werr := e.cache.WalkDirCached(resolved, defaultSkipDirs, opts.Fresh)
			if werr != nil {
				_, _ = fmt.Fprintf(hc.Stderr, "outline: %s: %v\n", target, werr)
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
				if ent.IsDir || !supportedOutlineExts[ent.ExtLower] {
					continue
				}
				if fenceActive {
					if _, ferr := f.ResolvePath(hc.Dir, ent.AbsPath); ferr != nil {
						continue
					}
				}
				disp := ent.RelSlash
				if relPrefix != "" {
					disp = relPrefix + ent.RelSlash
				}
				files = append(files, searchCandidate{
					absPath:     ent.AbsPath,
					displayPath: disp,
				})
			}
		} else {
			ext := strings.ToLower(filepath.Ext(resolved))
			if supportedOutlineExts[ext] {
				files = append(files, searchCandidate{
					absPath:     resolved,
					displayPath: relativeDisplayPath(nativeDir(hc.Dir), resolved, target),
				})
			}
		}
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].displayPath < files[j].displayPath
	})

	type outlineFileResult struct {
		displayPath string
		syms        []outlineSymbol
		err         error
	}
	results := make([]outlineFileResult, len(files))
	var anyHit atomic.Bool
	var nextIdx atomic.Int64
	totalFiles := int64(len(files))

	workers := runtime.NumCPU()
	if workers > 16 {
		workers = 16
	}
	if workers > len(files) {
		workers = len(files)
	}
	if workers < 1 {
		workers = 1
	}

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
				if int64(idx) >= totalFiles {
					return
				}
				file := files[idx]
				data, hit, err := e.cache.ReadFileView(file.absPath, opts.Fresh, hasDirTarget)
				if hit {
					anyHit.Store(true)
				}
				if err != nil {
					results[idx] = outlineFileResult{displayPath: file.displayPath, err: err}
					continue
				}
				// Whole-file AVX2 SIMD pre-filter when --match carries a literal needle.
				if len(matchPreFilter) > 0 && !bytes.Contains(data, matchPreFilter) {
					continue
				}
				ext := strings.ToLower(filepath.Ext(file.absPath))
				syms := extractOutlineSymbols(ext, data)
				if matchRe != nil && len(syms) > 0 {
					filtered := syms[:0]
					for _, sym := range syms {
						if matchRe.MatchString(sym.signature) {
							filtered = append(filtered, sym)
						}
					}
					syms = filtered
				}
				results[idx] = outlineFileResult{displayPath: file.displayPath, syms: syms}
			}
		}()
	}
	wg.Wait()

	for _, res := range results {
		if res.err != nil {
			_, _ = fmt.Fprintf(hc.Stderr, "outline: %s: %v\n", res.displayPath, res.err)
			hasErr = true
			continue
		}
		for _, sym := range res.syms {
			_, _ = fmt.Fprintf(hc.Stdout, "%s:%d: %s\n", res.displayPath, sym.line, sym.signature)
		}
	}

	if hasErr {
		return handledExit(1, anyHit.Load())
	}
	return handledOK(anyHit.Load())
}

func extractOutlineSymbols(ext string, data []byte) []outlineSymbol {
	lines := splitTextLines(data)
	switch ext {
	case ".go":
		if syms, ok := extractGoOutline(data, lines); ok {
			return syms
		}
		return extractRegexOutline(lines, reGoDecl)
	case ".rs":
		return extractRegexOutline(lines, reRustDecl)
	case ".py":
		return extractPythonOutline(lines)
	case ".js", ".ts", ".tsx", ".jsx", ".mjs", ".cjs":
		return extractRegexOutline(lines, reJSTSDecl)
	case ".java":
		return extractJavaOutline(lines)
	case ".c", ".cpp", ".cc", ".cxx", ".h", ".hpp":
		return extractCCppOutline(lines)
	default:
		return nil
	}
}

func extractGoOutline(data []byte, lines []string) ([]outlineSymbol, bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", data, parser.SkipObjectResolution)
	if err != nil {
		return nil, false
	}

	var syms []outlineSymbol
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			ln := fset.Position(d.Pos()).Line
			if ln >= 1 && ln <= len(lines) {
				syms = append(syms, outlineSymbol{
					line:      ln,
					signature: cleanSignature(lines[ln-1]),
				})
			}
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				ln := fset.Position(ts.Pos()).Line
				if ln >= 1 && ln <= len(lines) {
					sig := cleanSignature(lines[ln-1])
					if !strings.HasPrefix(sig, "type ") {
						sig = "type " + sig
					}
					syms = append(syms, outlineSymbol{
						line:      ln,
						signature: sig,
					})
				}
			}
		}
	}
	return syms, true
}

var (
	reGoDecl = regexp.MustCompile(`^(func\s+(?:\([^)]*\)\s*)?[A-Za-z_]\w*\s*\(|type\s+[A-Za-z_]\w*\b)`)

	reRustDecl = regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:(?:async|unsafe|const|default)\s+)*(?:extern\s+"[^"]*"\s+)?(?:fn|struct|enum|trait|impl|type|mod)\b`)

	rePyDecl = regexp.MustCompile(`^(?:async\s+)?def\s+[A-Za-z_]\w*\s*\(|^class\s+[A-Za-z_]\w*\b`)

	reJSTSDecl = regexp.MustCompile(`^(?:export\s+(?:default\s+)?)?(?:declare\s+)?(?:abstract\s+)?(?:(?:async\s+)?function\*?\s+[A-Za-z_$]\w*|(?:const\s+)?(?:class|interface|type|enum)\s+[A-Za-z_$]\w*|const\s+[A-Za-z_$]\w*\s*(?::[^=]+)?=\s*(?:async\s+)?\([^)]*\)\s*(?::[^=]+)?=>)`)

	reJavaType   = regexp.MustCompile(`^\s*(?:(?:public|protected|private|static|final|abstract|sealed|non-sealed|strictfp)\s+)*(?:class|interface|enum|record)\s+[A-Za-z_]\w*\b`)
	reJavaMethod = regexp.MustCompile(`^\s*(?:(?:public|protected|private|static|final|abstract|synchronized|native|default)\s+)+(?:<[^>]+>\s+)?[A-Za-z_][\w<>\[\]., ?]*\s+[A-Za-z_]\w*\s*\([^;]*$`)

	reCCppType = regexp.MustCompile(`^(?:template\s*<[^>]+>\s*)?(?:class|struct|enum(?:\s+class)?|union|namespace|typedef)\s+[A-Za-z_]\w*\b`)
	reCCppFunc = regexp.MustCompile(`^(?:(?:static|inline|extern|virtual|constexpr|consteval|unsigned|signed|const|struct|enum)\s+)*[A-Za-z_][\w:<>*&\s]*[\s*&]+([A-Za-z_~]\w*(?:::[A-Za-z_~]\w*)?)\s*\([^;]*\)\s*(?:const\s*)?(?:noexcept\s*)?(?:override\s*)?(?:final\s*)?(?:\{|;|$)`)
)

func extractRegexOutline(lines []string, re *regexp.Regexp) []outlineSymbol {
	var syms []outlineSymbol
	for i, raw := range lines {
		if re.MatchString(raw) {
			syms = append(syms, outlineSymbol{
				line:      i + 1,
				signature: cleanSignature(raw),
			})
		}
	}
	return syms
}

func extractPythonOutline(lines []string) []outlineSymbol {
	var syms []outlineSymbol
	for i, raw := range lines {
		trimmed := strings.TrimLeft(raw, " \t")
		indent := len(raw) - len(trimmed)
		// Top-level defs/classes (indent 0) and first-level class methods (indent <= 4).
		if indent <= 4 && rePyDecl.MatchString(trimmed) {
			syms = append(syms, outlineSymbol{
				line:      i + 1,
				signature: cleanSignature(raw),
			})
		}
	}
	return syms
}

func extractJavaOutline(lines []string) []outlineSymbol {
	var syms []outlineSymbol
	for i, raw := range lines {
		if reJavaType.MatchString(raw) || reJavaMethod.MatchString(raw) {
			trimmed := strings.TrimSpace(raw)
			if isControlFlowPrefix(trimmed) {
				continue
			}
			syms = append(syms, outlineSymbol{
				line:      i + 1,
				signature: cleanSignature(raw),
			})
		}
	}
	return syms
}

func extractCCppOutline(lines []string) []outlineSymbol {
	var syms []outlineSymbol
	for i, raw := range lines {
		if raw == "" || raw[0] == ' ' || raw[0] == '\t' || raw[0] == '#' || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/*") {
			continue
		}
		if isControlFlowPrefix(raw) {
			continue
		}
		if reCCppType.MatchString(raw) || reCCppFunc.MatchString(raw) {
			syms = append(syms, outlineSymbol{
				line:      i + 1,
				signature: cleanSignature(raw),
			})
		}
	}
	return syms
}

func isControlFlowPrefix(s string) bool {
	for _, kw := range []string{"if ", "if(", "for ", "for(", "while ", "while(", "switch ", "switch(", "catch ", "catch(", "return ", "else ", "else{"} {
		if strings.HasPrefix(s, kw) {
			return true
		}
	}
	return false
}

func cleanSignature(line string) string {
	s := strings.TrimSpace(line)
	s = strings.TrimSuffix(s, "{")
	s = strings.TrimSpace(s)
	return s
}
