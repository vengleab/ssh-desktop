//go:build windows

package container

import (
	"os/exec"
	"syscall"
)

// createNoWindow keeps a console program from flashing a window of its own.
const createNoWindow = 0x08000000

// hide starts the runtime without a console window: Davish is a GUI app.
func hide(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
