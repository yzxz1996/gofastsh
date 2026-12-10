package fence

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ErrOutsideRoot is returned when a target path escapes the configured --root directory.
var ErrOutsideRoot = errors.New("path escapes --root fence")

// Fence enforces optional directory containment for built-in filesystem operations and cwd.
type Fence struct {
	rootAbs   string
	rootCanon string
	enabled   bool
}

// New creates a Fence. Empty root disables path restriction.
func New(root string) (*Fence, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return &Fence{enabled: false}, nil
	}
	root = NormalizePOSIXPath(root)
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root %q: %w", root, err)
	}
	canon, err := canonicalizeDeep(abs)
	if err != nil {
		return nil, fmt.Errorf("canonicalize root %q: %w", root, err)
	}
	return &Fence{
		rootAbs:   filepath.Clean(abs),
		rootCanon: canon,
		enabled:   true,
	}, nil
}

// Enabled reports whether a root boundary is active.
func (f *Fence) Enabled() bool {
	return f != nil && f.enabled
}

// Root returns the canonicalized root directory, or empty string if unrestricted.
func (f *Fence) Root() string {
	if f == nil || !f.enabled {
		return ""
	}
	return f.rootCanon
}

// ResolvePath resolves target relative to cwd (if relative) and verifies it stays inside Root (if enabled).
// It eagerly resolves symlinks and NTFS junctions on existing parent segments to block symlink escapes.
func (f *Fence) ResolvePath(cwd, target string) (string, error) {
	if strings.TrimSpace(target) == "" {
		return "", errors.New("empty path")
	}
	candidate := NormalizePOSIXPath(target)
	if !filepath.IsAbs(candidate) {
		base := NormalizePOSIXPath(cwd)
		if base == "" {
			var err error
			base, err = os.Getwd()
			if err != nil {
				return "", err
			}
		}
		candidate = filepath.Join(base, candidate)
	}
	abs, err := filepath.Abs(candidate)
	if err != nil {
		return "", err
	}
	if f == nil || !f.enabled {
		// No --root containment active: skip multi-segment EvalSymlinks Win32 walk.
		return filepath.Clean(abs), nil
	}
	canon, err := canonicalizeDeep(abs)
	if err != nil {
		return "", err
	}
	if !isWithin(f.rootCanon, canon) {
		return "", fmt.Errorf("%w: %q is outside %q", ErrOutsideRoot, target, f.rootCanon)
	}
	return canon, nil
}

// ResolveCwd validates cwd (defaulting to Root if enabled, else current process working dir).
func (f *Fence) ResolveCwd(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		if f != nil && f.enabled {
			return f.rootCanon, nil
		}
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		return filepath.Clean(wd), nil
	}
	return f.ResolvePath("", cwd)
}

// canonicalizeDeep resolves symlinks/junctions for the deepest existing ancestor
// and appends any non-existent trailing path segments cleanly.
func canonicalizeDeep(abs string) (string, error) {
	clean := filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved), nil
	}

	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			// Reached volume/filesystem root without finding an existing segment.
			return clean, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			out := resolved
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out), nil
		}
	}
}

func isWithin(root, candidate string) bool {
	r := filepath.Clean(root)
	c := filepath.Clean(candidate)
	if runtime.GOOS == "windows" {
		r = strings.ToLower(r)
		c = strings.ToLower(c)
	}
	if c == r {
		return true
	}
	sep := string(os.PathSeparator)
	if !strings.HasSuffix(r, sep) {
		r += sep
	}
	return strings.HasPrefix(c, r)
}

// NormalizePOSIXPath translates MSYS2/Git Bash filesystem paths on Windows
// (such as /c/Users/..., /d/work, /d, /tmp, /tmp/foo) into native Windows paths.
// On non-Windows platforms or for ordinary Windows/relative paths, it returns p unchanged.
func NormalizePOSIXPath(p string) string {
	if runtime.GOOS != "windows" || len(p) < 2 || p[0] != '/' {
		return p
	}
	// /tmp or /tmp/... -> os.TempDir()
	if p == "/tmp" || strings.HasPrefix(p, "/tmp/") {
		tmp := os.TempDir()
		if len(p) == 4 {
			return tmp
		}
		rest := strings.TrimPrefix(p[4:], "/")
		if rest == "" {
			return tmp
		}
		return filepath.Join(tmp, filepath.FromSlash(rest))
	}
	// /c or /c/... -> c:\ or c:\...
	drive := p[1]
	if (drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z') {
		if len(p) == 2 {
			return string(drive) + `:\`
		}
		if p[2] == '/' {
			return string(drive) + ":" + filepath.FromSlash(p[2:])
		}
	}
	return p
}

// ToPOSIXPath converts a native Windows drive path (e.g. D:\search\gofastsh or C:\Users\demo)
// into MSYS2/Git Bash POSIX format (/d/search/gofastsh, /c/Users/demo).
// On non-Windows platforms or for paths without a drive prefix, it returns p unchanged.
func ToPOSIXPath(p string) string {
	if runtime.GOOS != "windows" || len(p) < 2 {
		return p
	}
	drive := p[0]
	if !((drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z')) || p[1] != ':' {
		return p
	}
	lowerDrive := strings.ToLower(string(drive))
	rest := filepath.ToSlash(p[2:])
	rest = strings.TrimRight(rest, "/")
	if rest == "" {
		return "/" + lowerDrive
	}
	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	return "/" + lowerDrive + rest
}
