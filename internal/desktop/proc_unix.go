//go:build !windows

package desktop

import (
	"os/exec"
	"syscall"
)

// The controller is a PyInstaller bootloader that forks the real Python
// process; signalling only the bootloader could leave that one running. It
// gets its own process group and the whole group is signalled.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminate(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
}

func kill(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
