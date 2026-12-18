//go:build windows

package term

import (
	"os"
	"os/exec"
)

// localShell is PowerShell 7 when installed, else Windows PowerShell, else
// cmd.exe.
func localShell() (string, []string) {
	for _, name := range []string{"pwsh.exe", "powershell.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, []string{"-NoLogo"}
		}
	}
	if c := os.Getenv("ComSpec"); c != "" {
		return c, nil
	}
	return `C:\Windows\System32\cmd.exe`, nil
}

// Windows consoles are UTF-16; there is no locale to set.
func defaultUTF8Locale() string { return "" }

// withPrompt leaves PowerShell and cmd as they are: Davish's prompt is for
// bash and zsh.
func (s *Service) withPrompt(_ string, args, env []string) ([]string, []string) { return args, env }
