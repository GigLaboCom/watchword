//go:build !unix

package gateway

import "os/exec"

func setProcessGroup(*exec.Cmd) {}

func terminateProcess(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func killProcess(cmd *exec.Cmd) { terminateProcess(cmd) }

// lockFile is a no-op where flock is unavailable; run one gateway process
// per token store there.
func lockFile(string) (func(), error) { return func() {}, nil }
