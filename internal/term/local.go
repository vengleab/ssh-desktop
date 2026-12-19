package term

import (
	"io"
	"os"
	"sync"

	"davish/internal/apperr"
	"davish/internal/events"
	"davish/internal/localpty"
)

// localProc is a shell running on a PTY on this computer (ADR 0034).
type localProc = localpty.Proc

// localControl adapts a localProc to control. close runs once: the
// frontend's Close and shutdown's CloseAll can both reach the same shell.
type localControl struct {
	p    localProc
	once *sync.Once
}

func (c localControl) resize(cols, rows int) error { return c.p.Resize(cols, rows) }
func (c localControl) hangup()                     { c.once.Do(c.p.Close) }
func (c localControl) kill()                       { c.once.Do(c.p.Close) }

// nopCloser lets a localProc stand as a session's stdin; the PTY is closed
// through control, never through stdin.
type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// StartLocal opens the user's shell on this computer, sized cols×rows, in
// the home folder, and returns its ID. Output, exit, Write, Resize and Close
// work as for a server's terminal. Nothing is recorded in the command log:
// these are the user's own keys, not commands Davish runs for them.
// With prompt, a zsh or bash (4 and later) shell gets Davish's prompt after
// the user's own startup files, as a server's bash does.
func (s *Service) StartLocal(cols, rows int, prompt bool) (string, error) {
	if err := checkSize(cols, rows); err != nil {
		return "", err
	}
	name, args := localShell()
	env := localEnv()
	if prompt {
		args, env = s.withPrompt(name, args, env)
	}
	return s.openLocal(cols, rows, name, args, env)
}

// localEnv is this app's environment for a shell in a terminal. An app
// opened from the Finder or a desktop menu may have no locale; without a
// UTF-8 one, zsh and readline miscount wide characters.
func localEnv() []string {
	env := append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	if os.Getenv("LC_ALL") == "" && os.Getenv("LC_CTYPE") == "" && os.Getenv("LANG") == "" {
		if l := defaultUTF8Locale(); l != "" {
			env = append(env, "LANG="+l)
		}
	}
	return env
}

func (s *Service) openLocal(cols, rows int, name string, args, env []string) (string, error) {
	dir, err := os.UserHomeDir()
	if err != nil {
		dir = ""
	}
	p, err := localpty.Start(name, args, dir, env, cols, rows)
	if err != nil {
		s.log.Warn("local terminal failed", "err", err)
		return "", apperr.Wrap(apperr.Internal, "cannot start a shell on this computer", err)
	}
	id, err := newID()
	if err != nil {
		p.Close()
		return "", err
	}
	s.mu.Lock()
	s.sessions[id] = &session{ctl: localControl{p: p, once: new(sync.Once)}, stdin: nopCloser{p}}
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.pump(id, p)
		code := p.Wait()
		s.mu.Lock()
		sess := s.sessions[id]
		delete(s.sessions, id)
		s.mu.Unlock()
		if sess != nil {
			sess.ctl.kill() // releases the PTY if the shell ended on its own
		}
		s.emit.Emit(events.TermExit, Exit{ID: id, Code: code})
		s.log.Info("local terminal closed", "code", code)
	}()
	s.log.Info("local terminal opened")
	return id, nil
}
