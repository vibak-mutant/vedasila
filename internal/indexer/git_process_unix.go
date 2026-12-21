//go:build unix

package indexer

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// A timed-out fetch must also stop ssh, credential helpers and HTTP transports.
func configureGitCancellation(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
