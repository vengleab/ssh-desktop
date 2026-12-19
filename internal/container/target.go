// Package container reaches a Docker container, a Docker sandbox or an sbx
// sandbox on this computer as if it were an SSH server. Every app in Davish
// talks to an *ssh.Client and an *sftp.Client; Dial gives one whose other
// end is an SSH server inside this process, and that server runs each
// session with the container runtime's own exec command (`docker exec`,
// `docker sandbox exec`, `sbx exec`). Nothing is installed in the
// container: commands run through its /bin/sh, files go through its own
// sftp-server when it has one and through cat, stat and friends when not.
package container

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"davish/internal/apperr"
)

// Kind is the runtime that owns the container.
type Kind string

// The runtimes Davish knows how to exec into.
const (
	// KindDocker is a container of Docker Engine or Docker Desktop:
	// `docker exec`. Docker contexts and DOCKER_HOST apply as in a terminal.
	KindDocker Kind = "docker"
	// KindSandbox is a Docker Desktop sandbox: `docker sandbox exec`.
	KindSandbox Kind = "sandbox"
	// KindSbx is a sandbox of the standalone Docker Sandboxes CLI:
	// `sbx exec`.
	KindSbx Kind = "sbx"
)

// Valid tells whether k is a known runtime; empty counts as KindDocker.
func (k Kind) Valid() bool {
	switch k {
	case "", KindDocker, KindSandbox, KindSbx:
		return true
	}
	return false
}

// Target is the container to reach.
type Target struct {
	Kind Kind
	// Name is the container's (or sandbox's) name or ID.
	Name string
	// User runs every command as this user (or uid[:gid]); empty is the
	// container's default user.
	User string
}

var (
	// name is what docker accepts as a container name or ID; the first
	// character keeps it from ever reading as an option.
	name = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	// user is a login or uid, with an optional group or gid.
	user = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@-]{0,63}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,63})?$`)
)

// ValidName tells whether s can be a container name or ID.
func ValidName(s string) bool { return name.MatchString(s) }

// ValidUser tells whether s can be given to exec's --user; empty is valid.
func ValidUser(s string) bool { return s == "" || user.MatchString(s) }

// program is the executable a runtime is driven with.
func (k Kind) program() string {
	if k == KindSbx {
		return "sbx"
	}
	return "docker"
}

// prefix is the subcommand before exec's own flags.
func (k Kind) prefix() []string {
	switch k {
	case KindSandbox:
		return []string{"sandbox", "exec"}
	case KindSbx:
		return []string{"exec"}
	}
	return []string{"exec"}
}

// execArgs is the argument list (program excluded) that runs cmd in the
// container, stdin attached, on a terminal when tty is set, with env added.
// Every value is its own argument: nothing goes through a local shell.
func (t Target) execArgs(tty bool, env []string, cmd ...string) []string {
	args := append([]string{}, t.Kind.prefix()...)
	args = append(args, "-i")
	if tty {
		args = append(args, "-t")
	}
	if t.User != "" {
		args = append(args, "-u", t.User)
	}
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	args = append(args, t.Name)
	return append(args, cmd...)
}

// cliOverride, when set, replaces lookCLI: tests point it at a fake runtime.
var cliOverride atomic.Pointer[func(Kind) (string, error)]

// findCLI locates the runtime's program.
func findCLI(k Kind) (string, error) {
	if f := cliOverride.Load(); f != nil {
		return (*f)(k)
	}
	return lookCLI(k)
}

// lookCLI finds the program on PATH, then where installers put it: an app
// opened from the Finder or a desktop menu gets a short PATH that often
// leaves out /usr/local/bin and Homebrew.
func lookCLI(k Kind) (string, error) {
	prog := k.program()
	if p, err := exec.LookPath(prog); err == nil {
		return p, nil
	}
	for _, dir := range cliDirs() {
		p := filepath.Join(dir, prog)
		if runtime.GOOS == "windows" {
			p += ".exe"
		}
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", apperr.New(apperr.ConnContainer, prog+" was not found; install it or add it to PATH")
}

func cliDirs() []string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" {
		return []string{
			filepath.Join(os.Getenv("ProgramFiles"), "Docker", "Docker", "resources", "bin"),
			filepath.Join(home, ".docker", "bin"),
		}
	}
	return []string{
		"/usr/local/bin",
		"/opt/homebrew/bin",
		"/usr/bin",
		filepath.Join(home, ".docker", "bin"),
		filepath.Join(home, ".local", "bin"),
		"/Applications/Docker.app/Contents/Resources/bin",
	}
}

// command is exec.Cmd for args in the container. The runtime inherits this
// app's environment, so DOCKER_HOST, DOCKER_CONTEXT and the like apply.
func (t Target) command(ctx context.Context, tty bool, env []string, cmd ...string) (*exec.Cmd, error) {
	bin, err := findCLI(t.Kind)
	if err != nil {
		return nil, err
	}
	c := exec.CommandContext(ctx, bin, t.execArgs(tty, env, cmd...)...) //nolint:gosec // the runtime the user chose, every value its own argument
	hide(c)
	// The runtime has nothing left to say once killed; do not wait on a
	// pipe some helper of it still holds.
	c.WaitDelay = 2 * time.Second
	return c, nil
}

// maxErr keeps a runtime's complaint short enough for an error dialog.
const maxErr = 1024

// run runs cmd in the container with stdin and returns its stdout. A
// failure carries what the runtime or the command said on stderr.
func (t Target) run(ctx context.Context, stdin []byte, env []string, cmd ...string) ([]byte, error) {
	c, err := t.command(ctx, false, env, cmd...)
	if err != nil {
		return nil, err
	}
	var out, errb bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(stdin), &out, &errb
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return out.Bytes(), &runError{err: err, stderr: clip(errb.String())}
	}
	return out.Bytes(), nil
}

// runError is a command that failed, with its stderr.
type runError struct {
	err    error
	stderr string
}

func (e *runError) Error() string {
	if e.stderr != "" {
		return e.stderr
	}
	return e.err.Error()
}

func (e *runError) Unwrap() error { return e.err }

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxErr {
		s = s[:maxErr] + "…"
	}
	return s
}

// Check makes sure the container answers: the runtime is there, its daemon
// is up and the container is running with a shell to run commands in.
func (t Target) Check(ctx context.Context) error {
	if !ValidName(t.Name) {
		return apperr.New(apperr.InvalidInput, "not a valid container name")
	}
	if !t.Kind.Valid() {
		return apperr.New(apperr.InvalidInput, "unknown container runtime")
	}
	if !ValidUser(t.User) {
		return apperr.New(apperr.InvalidInput, "not a valid container user")
	}
	_, err := t.run(ctx, nil, nil, "/bin/sh", "-c", ":")
	if err == nil {
		return nil
	}
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return err
	}
	if ctx.Err() != nil {
		return apperr.Wrap(apperr.ConnNotConnected, "connecting was canceled", ctx.Err())
	}
	return apperr.Wrap(apperr.ConnContainer, "the container did not answer", err)
}
