//go:build !unix

package indexer

import (
	"os/exec"
	"runtime"
	"strconv"
)

func configureGitCancellation(cmd *exec.Cmd) {
	if runtime.GOOS == "windows" {
		cmd.Cancel = func() error {
			if err := exec.Command("taskkill", "/pid", strconv.Itoa(cmd.Process.Pid), "/t", "/f").Run(); err != nil {
				return cmd.Process.Kill()
			}
			return nil
		}
	}
}
