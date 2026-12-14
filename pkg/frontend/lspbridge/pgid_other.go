//go:build !unix

package lspbridge

import "os/exec"

func configureLSPProcessGroup(_ *exec.Cmd) {}

func killLSPProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func killLSPProcessGroupByPID(_ int) error {
	return nil
}

func isLSPProcessAlive(_ int) bool {
	return false
}

func forceKillPID(_ int) {}
