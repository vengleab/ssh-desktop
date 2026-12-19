// Package localpty runs a program on a pseudo terminal on this computer:
// creack/pty on macOS and Linux, ConPTY on Windows (ADR 0034). The local
// terminal uses it for the user's shell, and the container bridge for
// `docker exec -t`, which wants a terminal of its own to forward.
package localpty

import "io"

// Proc is a program running on a PTY.
type Proc interface {
	io.Reader // the program's output, until it ends
	io.Writer // keys and pasted text
	Resize(cols, rows int) error
	// Close hangs up the terminal; the program ends and output stops. Call
	// it once.
	Close()
	// Wait returns the exit code once the program has ended (-1 if unknown).
	Wait() int
}

// Start runs name with args in dir and env on a new PTY of cols×rows.
// Both sizes must be within 1..1000.
func Start(name string, args []string, dir string, env []string, cols, rows int) (Proc, error) {
	return start(name, args, dir, env, cols, rows)
}
