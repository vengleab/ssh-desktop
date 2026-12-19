//go:build !windows

package term

import (
	"os"
	"runtime"
)

// localShell is the user's login shell. An app opened from the Finder or a
// desktop menu may have no $SHELL; then the system's usual one.
func localShell() (string, []string) {
	if sh := os.Getenv("SHELL"); sh != "" {
		if _, err := os.Stat(sh); err == nil { //nolint:gosec // the user's own $SHELL, run as the user
			return sh, []string{"-l"}
		}
	}
	for _, sh := range fallbackShells() {
		if _, err := os.Stat(sh); err == nil {
			return sh, []string{"-l"}
		}
	}
	return "/bin/sh", nil
}

func fallbackShells() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/bin/zsh", "/bin/bash"}
	}
	return []string{"/bin/bash"}
}

func defaultUTF8Locale() string {
	if runtime.GOOS == "darwin" {
		return "en_US.UTF-8"
	}
	return "C.UTF-8"
}
