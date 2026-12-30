//go:build !windows

package localapp

import "os/exec"

func configureChildProcess(cmd *exec.Cmd) {}
