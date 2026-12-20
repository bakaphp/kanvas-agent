//go:build windows

package commands

import "os/exec"

func setProcessGroup(cmd *exec.Cmd) {}
