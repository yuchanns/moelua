//go:build !unix && !windows

package vm

import (
	"context"
	"os/exec"
)

func shellCommand(ctx context.Context, cmdStr string) *exec.Cmd {
	if ctx != nil {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", cmdStr)
		configureCancelableCmd(cmd)
		return cmd
	}
	return exec.Command("/bin/sh", "-c", cmdStr)
}

func configureCancelableCmd(_ *exec.Cmd) {}

func execExitInfo(ee *exec.ExitError) (kind string, code int64) {
	return "exit", int64(ee.ExitCode())
}

func processCPUTime() (float64, bool) {
	return 0, false
}
