//go:build !windows

package commands

import (
	"os/exec"
	"syscall"
)

// Scripts spawn builds, servers and test runners; killing only /bin/sh on a
// timeout would leave those running. The script gets its own process group
// and the whole group is killed.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
