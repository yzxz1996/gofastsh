package shim

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"gofastsh/internal/fence"
)

const (
	// VersionString matches GNU Bash's --version header format so host tools
	// checking `bash --version` regexes accept fastsh-sh transparently.
	VersionString = "GNU bash, version 5.2.0(1)-release (gofastsh-shim windows/amd64)"

	// maxScriptBytes caps script file and stdin reads at 16 MiB to guard memory.
	maxScriptBytes = 16 * 1024 * 1024
)

var (
	errScriptIsDir   = errors.New("is a directory")
	errScriptTooBig  = errors.New("script exceeds 16 MiB limit")
	errInvalidOption = errors.New("invalid option")
)

// Invocation represents a parsed POSIX/Bash shell CLI invocation.
type Invocation struct {
	Command      string   // Script text to execute (from -c, script file, or stdin)
	ScriptName   string   // $0 when passed after -c <cmd> <arg0> or script file path
	ScriptArgs   []string // Positional parameters ($1, $2, ...)
	ExitOnErr    bool     // -e / -o errexit
	UnsetErr     bool     // -u / -o nounset
	Pipefail     bool     // -o pipefail
	PrintVersion bool     // --version
	PrintHelp    bool     // --help
	FromStdin    bool     // -s or no command & piped stdin

	// Additional standard POSIX/Bash execution flags.
	XTrace     bool   // -x / -o xtrace
	Allexport  bool   // -a / -o allexport
	NoGlob     bool   // -f / -o noglob
	NoClobber  bool   // -C / -o noclobber
	NoExec     bool   // -n / -o noexec
	ScriptFile string // Resolved path when Command was loaded from a script file
	explicitS  bool   // True when -s was explicitly specified on the command line
}

// ParseBashArgs faithfully parses standard POSIX/Bash invocation arguments
// passed by coding agents (Claude Code, OpenCode, Codex), Make, npm, and developers.
func ParseBashArgs(args []string) (Invocation, error) {
	var inv Invocation
	wantCommand := false

	i := 0
	for i < len(args) {
		arg := args[i]

		// End of options markers.
		if arg == "--" || arg == "-" {
			i++
			break
		}

		// Long options (--...).
		if strings.HasPrefix(arg, "--") {
			switch {
			case arg == "--version":
				inv.PrintVersion = true
				return inv, nil
			case arg == "--help":
				inv.PrintHelp = true
				return inv, nil
			case isAcceptedNoArgLongOpt(arg):
				i++
				continue
			case arg == "--rcfile" || arg == "--init-file":
				if i+1 >= len(args) {
					return Invocation{}, fmt.Errorf("fastsh-sh: %s: option requires an argument: %w", arg, errInvalidOption)
				}
				i += 2
				continue
			case strings.HasPrefix(arg, "--rcfile=") || strings.HasPrefix(arg, "--init-file="):
				i++
				continue
			default:
				return Invocation{}, fmt.Errorf("fastsh-sh: %s: %w", arg, errInvalidOption)
			}
		}

		// Bare "+" is an operand (not an option cluster).
		if arg == "+" || len(arg) < 2 || (arg[0] != '-' && arg[0] != '+') {
			break
		}

		// Short option cluster: e.g. -lc, -ec, -elc, -ce, -euoc, +e, -o, +o.
		prefix := arg[0]
		enable := prefix == '-'
		cluster := arg[1:]

		for j := 0; j < len(cluster); j++ {
			ch := cluster[j]
			switch ch {
			case 'c':
				if !enable {
					return Invocation{}, fmt.Errorf("fastsh-sh: +%c: %w", ch, errInvalidOption)
				}
				wantCommand = true
			case 's':
				if !enable {
					return Invocation{}, fmt.Errorf("fastsh-sh: +%c: %w", ch, errInvalidOption)
				}
				inv.FromStdin = true
				inv.explicitS = true
			case 'e':
				inv.ExitOnErr = enable
			case 'u':
				inv.UnsetErr = enable
			case 'x':
				inv.XTrace = enable
			case 'a':
				inv.Allexport = enable
			case 'f':
				inv.NoGlob = enable
			case 'C':
				inv.NoClobber = enable
			case 'n':
				inv.NoExec = enable
			case 'o':
				// In GNU Bash, -o/+o inside a cluster (e.g. -euoc pipefail 'cmd')
				// always consumes the next argv element as the option name while
				// remaining letters in the cluster are still processed as flags.
				if i+1 >= len(args) {
					return Invocation{}, fmt.Errorf("fastsh-sh: %co: option requires an argument: %w", prefix, errInvalidOption)
				}
				i++
				optName := args[i]
				if err := applyNamedOption(&inv, optName, enable); err != nil {
					return Invocation{}, err
				}
			case 'O':
				// Bash shopt flag (-O extglob / +O extglob): consume option argument.
				if i+1 >= len(args) {
					return Invocation{}, fmt.Errorf("fastsh-sh: %cO: option requires an argument: %w", prefix, errInvalidOption)
				}
				i++
			case 'l', 'i', 'r', 'v', 'h', 'b', 'm', 'B', 'H', 'P', 'T', 'E', 'p', 't', 'k':
				// Standard Bash/POSIX invocation flags accepted for transparent compatibility.
			default:
				return Invocation{}, fmt.Errorf("fastsh-sh: %c%c: %w", prefix, ch, errInvalidOption)
			}
		}
		i++
	}

	rest := args[i:]

	if wantCommand {
		if len(rest) == 0 {
			return Invocation{}, fmt.Errorf("fastsh-sh: -c: option requires an argument: %w", errInvalidOption)
		}
		inv.Command = rest[0]
		inv.FromStdin = false
		if len(rest) >= 2 {
			inv.ScriptName = rest[1]
		}
		if len(rest) >= 3 {
			inv.ScriptArgs = append([]string(nil), rest[2:]...)
		}
		return inv, nil
	}

	if inv.FromStdin {
		if len(rest) > 0 {
			inv.ScriptArgs = append([]string(nil), rest...)
		}
		return inv, nil
	}

	if len(rest) > 0 {
		scriptPath := rest[0]
		content, resolvedPath, err := readScriptFile(scriptPath)
		if err != nil {
			return Invocation{}, err
		}
		inv.Command = content
		inv.ScriptName = scriptPath
		inv.ScriptFile = resolvedPath
		if len(rest) > 1 {
			inv.ScriptArgs = append([]string(nil), rest[1:]...)
		}
		return inv, nil
	}

	// No -c and no script file: read from stdin.
	inv.FromStdin = true
	return inv, nil
}

// BuildScript prepends any active CLI option flags (set -e, set -u, set -o pipefail, etc.)
// and positional argument bindings (set -- ...) to rawScript before execution.
// If rawScript is empty or whitespace-only, rawScript is returned unchanged.
func BuildScript(inv Invocation, rawScript string) string {
	if strings.TrimSpace(rawScript) == "" {
		return rawScript
	}

	var preamble []string

	// Inject positional parameters ($1, $2, ..., $@, $#) before shell options
	// so set -x does not trace the internal set -- line.
	if len(inv.ScriptArgs) > 0 {
		quoted := make([]string, len(inv.ScriptArgs))
		for idx, a := range inv.ScriptArgs {
			quoted[idx] = posixSingleQuote(a)
		}
		preamble = append(preamble, "set -- "+strings.Join(quoted, " "))
	}

	var setFlags []string
	if inv.ExitOnErr {
		setFlags = append(setFlags, "-e")
	}
	if inv.UnsetErr {
		setFlags = append(setFlags, "-u")
	}
	if inv.Pipefail {
		setFlags = append(setFlags, "-o", "pipefail")
	}
	if inv.Allexport {
		setFlags = append(setFlags, "-a")
	}
	if inv.NoGlob {
		setFlags = append(setFlags, "-f")
	}
	if inv.NoClobber {
		setFlags = append(setFlags, "-C")
	}
	if inv.NoExec {
		setFlags = append(setFlags, "-n")
	}
	if inv.XTrace {
		setFlags = append(setFlags, "-x")
	}
	if len(setFlags) > 0 {
		preamble = append(preamble, "set "+strings.Join(setFlags, " "))
	}

	if len(preamble) == 0 {
		return rawScript
	}
	return strings.Join(preamble, "\n") + "\n" + rawScript
}

func isAcceptedNoArgLongOpt(arg string) bool {
	switch arg {
	case "--login",
		"--noprofile",
		"--norc",
		"--posix",
		"--noediting",
		"--restricted",
		"--verbose",
		"--debugger",
		"--dump-strings",
		"--dump-po-strings",
		"--protected",
		"--wordexp",
		"--pretty-print":
		return true
	default:
		return false
	}
}

func applyNamedOption(inv *Invocation, name string, enable bool) error {
	switch name {
	case "pipefail":
		inv.Pipefail = enable
	case "errexit":
		inv.ExitOnErr = enable
	case "nounset":
		inv.UnsetErr = enable
	case "allexport":
		inv.Allexport = enable
	case "xtrace":
		inv.XTrace = enable
	case "noglob":
		inv.NoGlob = enable
	case "noclobber":
		inv.NoClobber = enable
	case "noexec":
		inv.NoExec = enable
	case "braceexpand",
		"emacs",
		"errtrace",
		"functrace",
		"hashall",
		"histexpand",
		"history",
		"ignoreeof",
		"interactive-comments",
		"keyword",
		"monitor",
		"notify",
		"onecmd",
		"physical",
		"posix",
		"privileged",
		"verbose",
		"vi":
		// Recognized standard Bash -o option; accepted cleanly.
	default:
		return fmt.Errorf("fastsh-sh: %s: invalid option name: %w", name, errInvalidOption)
	}
	return nil
}

func readScriptFile(path string) (string, string, error) {
	resolved := path
	info, err := os.Stat(resolved)
	if err != nil && runtime.GOOS == "windows" {
		if winPath, ok := msysToWindowsPath(path); ok {
			if altInfo, altErr := os.Stat(winPath); altErr == nil {
				resolved = winPath
				info = altInfo
				err = nil
			}
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("fastsh-sh: %s: %w", path, err)
	}
	if info.IsDir() {
		return "", "", fmt.Errorf("fastsh-sh: %s: %w", path, errScriptIsDir)
	}
	if info.Size() > maxScriptBytes {
		return "", "", fmt.Errorf("fastsh-sh: %s: %w", path, errScriptTooBig)
	}

	f, err := os.Open(resolved)
	if err != nil {
		return "", "", fmt.Errorf("fastsh-sh: %s: %w", path, err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxScriptBytes+1))
	if err != nil {
		return "", "", fmt.Errorf("fastsh-sh: %s: %w", path, err)
	}
	if len(raw) > maxScriptBytes {
		return "", "", fmt.Errorf("fastsh-sh: %s: %w", path, errScriptTooBig)
	}

	return normalizeScriptText(raw), resolved, nil
}

func normalizeScriptText(raw []byte) string {
	// Strip UTF-8 BOM if present so mvdan/sh never chokes on BOM-prefixed files.
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}

func msysToWindowsPath(p string) (string, bool) {
	// Convert MSYS2 / Git Bash style paths like /d/path/script.sh or /tmp/script.sh.
	norm := fence.NormalizePOSIXPath(p)
	if norm != p {
		return norm, true
	}
	return "", false
}

func posixSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
