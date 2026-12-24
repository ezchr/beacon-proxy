//go:build windows

package plugins

import "os/exec"

func setProcAttr(*exec.Cmd) {}

// interrupt: Windows has no SIGTERM for another process; the plugin got the shutdown
// notification and is killed after the stop timeout.
func interrupt(*exec.Cmd) {}

func kill(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
