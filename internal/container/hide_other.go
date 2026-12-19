//go:build !windows

package container

import "os/exec"

// hide does nothing outside Windows: there is no console window to hide.
func hide(*exec.Cmd) {}
