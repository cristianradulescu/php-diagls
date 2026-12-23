//go:build unix

package container

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// killProcessGroupOnCancel makes cmd's context kill every process cmd started.
// By default only the shell would be killed, leaving the tool (and the workers
// phpstan spawns) running. The `timeout` wrapper doesn't escape the group: it
// is exec'd by the shell, so it already leads it.
func killProcessGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
