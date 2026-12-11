//go:build !unix

package claudecli

import "os/exec"

// setProcessGroup: without Unix process groups, cancellation kills claude
// itself (exec's default).
func setProcessGroup(cmd *exec.Cmd) {}
