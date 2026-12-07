//go:build !windows

package vm

import (
	"context"
	"os/exec"
)

// shellCommand runs cmdStr through /bin/sh -c, like C system()/popen().
func shellCommand(ctx context.Context, cmdStr string) *exec.Cmd {
	if ctx != nil {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", cmdStr)
		configureCancelableCmd(cmd)
		return cmd
	}
	return exec.Command("/bin/sh", "-c", cmdStr)
}
