package container

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sync"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"davish/internal/localpty"
)

// session is one SSH session channel: at most one command, run in the
// container.
type session struct {
	b  *bridge
	ch ssh.Channel

	env []string // KEY=value pairs the client asked for
	pty *ptyRequest

	// mu guards running.
	mu      sync.Mutex
	running *proc
}

// ptyRequest is the terminal the client asked for.
type ptyRequest struct {
	term       string
	cols, rows int
}

// proc is a command that runs for a session.
type proc struct {
	marker string
	// wait blocks until the command has ended and its output is sent, and
	// returns its exit code.
	wait   func() int
	resize func(cols, rows int)
	// kill ends the runtime's exec client on this computer.
	kill func()

	// mu guards done.
	mu   sync.Mutex
	done bool
}

func (p *proc) finished() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

func newSession(b *bridge, ch ssh.Channel) *session { return &session{b: b, ch: ch} }

var (
	envName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	termName = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
)

// maxEnv bounds what a client can pile onto a command line.
const maxEnv = 64

// signals are the ones a client may send; ssh names them without SIG.
var signals = map[string]bool{
	"ABRT": true, "ALRM": true, "HUP": true, "INT": true, "KILL": true,
	"PIPE": true, "QUIT": true, "TERM": true, "USR1": true, "USR2": true,
}

// serve answers the session's requests until the channel closes, then ends
// a command that is still running.
func (s *session) serve(ctx context.Context, reqs <-chan *ssh.Request) {
	for r := range reqs {
		ok := false
		switch r.Type {
		case "env":
			ok = s.setEnv(r.Payload)
		case "pty-req":
			ok = s.setPty(r.Payload)
		case "window-change":
			var w struct{ Cols, Rows, Width, Height uint32 }
			if ssh.Unmarshal(r.Payload, &w) == nil {
				s.mu.Lock()
				p := s.running
				s.mu.Unlock()
				if p != nil && p.resize != nil {
					p.resize(clampSize(w.Cols), clampSize(w.Rows))
				}
				ok = true
			}
		case "shell", "exec", "subsystem":
			ok = s.start(ctx, r.Type, r.Payload)
		case "signal":
			var sig struct{ Signal string }
			if ssh.Unmarshal(r.Payload, &sig) == nil && signals[sig.Signal] {
				s.mu.Lock()
				p := s.running
				s.mu.Unlock()
				if p != nil && !p.finished() {
					s.b.hangUp(p.marker, sig.Signal) //nolint:contextcheck // runs on its own clock
					ok = true
				}
			}
		}
		if r.WantReply {
			r.Reply(ok, nil) //nolint:errcheck,gosec // the client may be gone
		}
	}
	// The client closed the channel; a command still running there is
	// ended, here and in the container.
	s.mu.Lock()
	p := s.running
	s.mu.Unlock()
	if p != nil && !p.finished() {
		p.kill()
		if p.marker != "" {
			s.b.hangUp(p.marker) //nolint:contextcheck // the cleanup outlives the session
		}
	}
}

func (s *session) setEnv(payload []byte) bool {
	var kv struct{ Name, Value string }
	if ssh.Unmarshal(payload, &kv) != nil || !envName.MatchString(kv.Name) || kv.Name == markerVar ||
		len(kv.Value) > 4096 || len(s.env) >= maxEnv {
		return false
	}
	for _, r := range kv.Value {
		if r == 0 {
			return false
		}
	}
	s.env = append(s.env, kv.Name+"="+kv.Value)
	return true
}

func (s *session) setPty(payload []byte) bool {
	var p struct {
		Term                      string
		Cols, Rows, Width, Height uint32
		Modes                     string
	}
	if ssh.Unmarshal(payload, &p) != nil {
		return false
	}
	term := p.Term
	if !termName.MatchString(term) {
		term = "xterm-256color"
	}
	s.pty = &ptyRequest{term: term, cols: clampSize(p.Cols), rows: clampSize(p.Rows)}
	return true
}

func clampSize(v uint32) int {
	switch {
	case v == 0:
		return 80
	case v > 1000:
		return 1000
	}
	return int(v)
}

// start runs what the client asked for. Only one command per session.
func (s *session) start(ctx context.Context, kind string, payload []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running != nil {
		return false
	}
	var p *proc
	var err error
	switch kind {
	case "shell":
		p, err = s.startCommand(ctx, shellScript)
	case "exec":
		var c struct{ Command string }
		if ssh.Unmarshal(payload, &c) != nil {
			return false
		}
		p, err = s.startCommand(ctx, execScript, c.Command)
	case "subsystem":
		var sub struct{ Name string }
		if ssh.Unmarshal(payload, &sub) != nil || sub.Name != "sftp" {
			return false
		}
		p, err = s.startSFTP(ctx)
	}
	if err != nil {
		s.b.log.Warn("container command did not start", "container", s.b.target.Name, "request", kind, "err", err.Error())
		return false
	}
	s.running = p
	go s.finish(p)
	return true
}

// finish waits for p and closes the channel as sshd does: EOF, the exit
// status, then close.
func (s *session) finish(p *proc) {
	code := p.wait()
	p.mu.Lock()
	p.done = true
	p.mu.Unlock()
	s.ch.CloseWrite() //nolint:errcheck,gosec // the client may be gone
	if code < 0 {
		code = 255
	}
	s.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)})) //nolint:errcheck,gosec // the client may be gone
	s.ch.Close()                                                                               //nolint:errcheck,gosec // done
}

// startCommand runs script with args in the container, on a terminal when
// the client asked for one.
func (s *session) startCommand(ctx context.Context, script string, args ...string) (*proc, error) {
	marker := newMarker()
	env := append([]string{markerEnv(marker)}, s.env...)
	cmd := append([]string{"/bin/sh", "-c", script, "sh"}, args...)
	if s.pty == nil {
		c, err := s.b.target.command(ctx, false, env, cmd...)
		if err != nil {
			return nil, err
		}
		p, err := startPlain(c, s.ch, s.ch.Stderr())
		if err != nil {
			return nil, err
		}
		p.marker = marker
		return p, nil
	}
	env = append(env, "TERM="+s.pty.term)
	bin, err := findCLI(s.b.target.Kind)
	if err != nil {
		return nil, err
	}
	pt, err := localpty.Start(bin, s.b.target.execArgs(true, env, cmd...), "", os.Environ(), s.pty.cols, s.pty.rows)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	go io.Copy(pt, s.ch) //nolint:errcheck // ends with the channel or the terminal
	return &proc{
		marker: marker,
		wait: func() int {
			io.Copy(s.ch, pt) //nolint:errcheck,gosec // ends when the terminal does
			code := pt.Wait()
			once.Do(pt.Close)
			return code
		},
		resize: func(cols, rows int) { pt.Resize(cols, rows) }, //nolint:errcheck,gosec // a lost resize is redrawn by the next
		kill:   func() { once.Do(pt.Close) },
	}, nil
}

// startPlain runs c with in as stdin, and out and errw as stdout and stderr.
func startPlain(c *exec.Cmd, ch io.ReadWriter, errw io.Writer) (*proc, error) {
	stdin, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	c.Stdout, c.Stderr = ch, errw
	if err := c.Start(); err != nil {
		return nil, err
	}
	go func() {
		io.Copy(stdin, ch) //nolint:errcheck,gosec // ends with the client's EOF
		stdin.Close()      //nolint:errcheck,gosec // passes the EOF on
	}()
	return &proc{
		wait: func() int { return exitCode(c.Wait()) },
		kill: func() { c.Process.Kill() }, //nolint:errcheck,gosec // it may have ended already
	}, nil
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// startSFTP serves the sftp subsystem: the container's own sftp-server when
// it has one, else Davish's, which does each operation with a shell
// command in the container.
func (s *session) startSFTP(ctx context.Context) (*proc, error) {
	info, err := s.b.containerInfo(ctx)
	if err != nil {
		return nil, err
	}
	if info.sftpServer != "" {
		marker := newMarker()
		c, err := s.b.target.command(ctx, false, []string{markerEnv(marker)}, "/bin/sh", "-c", sftpServerScript, "sh", info.sftpServer)
		if err != nil {
			return nil, err
		}
		p, err := startPlain(c, s.ch, io.Discard)
		if err != nil {
			return nil, err
		}
		p.marker = marker
		return p, nil
	}
	fs := &shellFS{target: s.b.target, home: info.home}
	rs := sftp.NewRequestServer(s.ch, sftp.Handlers{FileGet: fs, FilePut: fs, FileCmd: fs, FileList: fs},
		sftp.WithStartDirectory(info.home))
	return &proc{
		wait: func() int {
			if err := rs.Serve(); err != nil && !errors.Is(err, io.EOF) {
				return 1
			}
			return 0
		},
		kill: func() { rs.Close() }, //nolint:errcheck,gosec // ending anyway
	}, nil
}
