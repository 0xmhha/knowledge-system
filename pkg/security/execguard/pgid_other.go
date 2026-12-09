//go:build !unix

package execguard

import "os/exec"

// configureProcessGroup is a no-op on non-Unix platforms.
func configureProcessGroup(_ *exec.Cmd) {}

// killProcessGroup falls back to terminating the direct child process on non-Unix platforms.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
