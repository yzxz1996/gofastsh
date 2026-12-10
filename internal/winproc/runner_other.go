//go:build !windows

package winproc

import (
	"context"
	"errors"

	"gofastsh/internal/types"
)

// Runner is a non-Windows stub implementing types.ProcessRunner.
type Runner struct{}

var _ types.ProcessRunner = (*Runner)(nil)

func NewRunner() *Runner {
	return &Runner{}
}

func DetectGitBash() string {
	return ""
}

func GitBashBinDirs() []string {
	return nil
}

func AugmentWindowsPath(pathVal string) string {
	return pathVal
}

func (r *Runner) DecodeBytes(raw []byte, fallbackEnc string) (string, string) {
	return DecodeBytes(raw, fallbackEnc)
}

func (r *Runner) ExecExternal(ctx context.Context, name string, args []string, opts types.RunOptions) types.RunResult {
	return types.RunResult{
		Command:  name,
		ExitCode: 1,
		Tier:     "tier2_exec",
		Error:    "winproc requires Windows",
	}
}

func (r *Runner) ExecWarmShell(ctx context.Context, shellKind string, script string, opts types.RunOptions) types.RunResult {
	return types.RunResult{
		Command:  script,
		ExitCode: 1,
		Tier:     "tier1_warm",
		Error:    "winproc requires Windows",
	}
}

func (r *Runner) ListSessions() []types.SessionInfo {
	return nil
}

func (r *Runner) KillSession(id string) error {
	return errors.New("winproc requires Windows")
}

func (r *Runner) Close() error {
	return nil
}
