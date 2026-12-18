//go:build !windows

package container

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"davish/internal/apperr"
)

// fakeRuntime stands in for docker: it takes exec's flags as docker does
// and runs the command here, on this computer, with the variables given
// with -e. A container named "gone" does not exist.
const fakeRuntime = `#!/bin/sh
[ "$1" = sandbox ] && shift
[ "$1" = exec ] && shift
while [ $# -gt 0 ]; do
	case $1 in
	-i|-t) shift ;;
	-u) shift 2 ;;
	-e) export "$2"; shift 2 ;;
	*) break ;;
	esac
done
name=$1; shift
if [ "$name" = gone ]; then echo "Error response from daemon: No such container: gone" >&2; exit 1; fi
exec "$@"
`

// fake installs fakeRuntime as the runtime and gives tests a home folder.
func fake(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(fakeRuntime), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	useCLI(t, func(Kind) (string, error) { return bin, nil })
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	return home
}

// useCLI makes find the runtime's program with f for the rest of the test.
func useCLI(t *testing.T, f func(Kind) (string, error)) {
	t.Helper()
	old := cliOverride.Swap(&f)
	t.Cleanup(func() { cliOverride.Store(old) })
}

func dial(t *testing.T, opts Options) *ssh.Client {
	t.Helper()
	c, err := Dial(context.Background(), Target{Kind: KindDocker, Name: "app"}, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestExecArgs(t *testing.T) {
	cases := []struct {
		t    Target
		tty  bool
		want string
	}{
		{Target{Kind: KindDocker, Name: "web"}, false, "exec -i web sh -c x"},
		{Target{Name: "web", User: "www-data"}, true, "exec -i -t -u www-data web sh -c x"},
		{Target{Kind: KindSandbox, Name: "claude-box"}, false, "sandbox exec -i claude-box sh -c x"},
		{Target{Kind: KindSbx, Name: "box", User: "1000:1000"}, false, "exec -i -u 1000:1000 box sh -c x"},
	}
	for _, c := range cases {
		got := strings.Join(c.t.execArgs(c.tty, nil, "sh", "-c", "x"), " ")
		if got != c.want {
			t.Errorf("%+v: got %q, want %q", c.t, got, c.want)
		}
	}
	if got := strings.Join(Target{Name: "a"}.execArgs(false, []string{"TERM=xterm"}, "id"), " "); got != "exec -i -e TERM=xterm a id" {
		t.Errorf("env: got %q", got)
	}
	if KindSbx.program() != "sbx" || KindSandbox.program() != "docker" || Kind("").program() != "docker" {
		t.Error("wrong program")
	}
}

func TestValid(t *testing.T) {
	for _, n := range []string{"web", "my_app-1", "3f2a9c", "a.b"} {
		if !ValidName(n) {
			t.Errorf("%q should be valid", n)
		}
	}
	for _, n := range []string{"", "-it", "a b", "a;b", "_x", strings.Repeat("a", 129)} {
		if ValidName(n) {
			t.Errorf("%q should be invalid", n)
		}
	}
	for _, u := range []string{"", "root", "1000", "1000:1000", "www-data:www-data"} {
		if !ValidUser(u) {
			t.Errorf("user %q should be valid", u)
		}
	}
	for _, u := range []string{"-u", "a b", "a:", ":g", "x;y"} {
		if ValidUser(u) {
			t.Errorf("user %q should be invalid", u)
		}
	}
}

func TestExecOutputStatusAndStdin(t *testing.T) {
	home := fake(t)
	c := dial(t, Options{})

	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	s.Stdout, s.Stderr = &out, &errb
	err = s.Run(`pwd; echo "$USER" >/dev/null; echo oops >&2; exit 3`)
	var ee *ssh.ExitError
	if !errors.As(err, &ee) || ee.ExitStatus() != 3 {
		t.Fatalf("want exit 3, got %v", err)
	}
	if strings.TrimSpace(out.String()) != home {
		t.Errorf("a command starts in the home folder: got %q, want %q", out.String(), home)
	}
	if strings.TrimSpace(errb.String()) != "oops" {
		t.Errorf("stderr: got %q", errb.String())
	}

	s, err = c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	s.Stdin = strings.NewReader("hello from stdin")
	got, err := s.Output("cat")
	if err != nil || string(got) != "hello from stdin" {
		t.Fatalf("stdin: got %q, %v", got, err)
	}

	s, err = c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	got, err = s.Output(`printf %s "$SHELL"`)
	if err != nil || string(got) != "/bin/sh" {
		t.Fatalf("SHELL: got %q, %v", got, err)
	}
}

func TestGoneContainer(t *testing.T) {
	fake(t)
	_, err := Dial(context.Background(), Target{Name: "gone"}, Options{})
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code != apperr.ConnContainer {
		t.Fatalf("want CONN_CONTAINER, got %v", err)
	}
	if !strings.Contains(apperr.Detail(err), "No such container") {
		t.Errorf("the runtime's words should be kept: %q", apperr.Detail(err))
	}
}

func TestNoRuntime(t *testing.T) {
	useCLI(t, func(Kind) (string, error) { return "", apperr.New(apperr.ConnContainer, "docker was not found") })
	_, err := Dial(context.Background(), Target{Name: "app"}, Options{})
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code != apperr.ConnContainer {
		t.Fatalf("want CONN_CONTAINER, got %v", err)
	}
}

func TestTerminal(t *testing.T) {
	fake(t)
	c := dial(t, Options{})
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RequestPty("xterm-256color", 30, 100, ssh.TerminalModes{ssh.ECHO: 0}); err != nil {
		t.Fatal(err)
	}
	in, _ := s.StdinPipe()
	out, _ := s.StdoutPipe()
	if err := s.Start(`stty size; [ -t 0 ] && echo tty; echo "term=$TERM"`); err != nil {
		t.Fatal(err)
	}
	_ = in.Close()
	b, _ := io.ReadAll(out)
	if err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	got := strings.ReplaceAll(string(b), "\r", "")
	for _, want := range []string{"30 100", "tty", "term=xterm-256color"} {
		if !strings.Contains(got, want) {
			t.Errorf("terminal output %q lacks %q", got, want)
		}
	}
}

func TestSFTPWithoutServer(t *testing.T) {
	home := fake(t)
	old := sftpServers
	sftpServers = nil
	t.Cleanup(func() { sftpServers = old })
	c := dial(t, Options{})
	sc, err := sftp.NewClient(c, sftp.UseConcurrentWrites(true))
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close() //nolint:errcheck,gosec // test cleanup

	wd, err := sc.Getwd()
	if err != nil || wd != home {
		t.Fatalf("Getwd: got %q, %v; want %q", wd, err, home)
	}

	// Big enough for many concurrent, out-of-order writes and reads.
	data := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	p := filepath.Join(home, "a file.txt")
	f, err := sc.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadFrom(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// SFTP v3 has no "exists" status: a plain failure, as OpenSSH gives.
	if _, err := sc.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL); err == nil {
		t.Error("O_EXCL on an existing file must fail")
	}
	onDisk, err := os.ReadFile(p) //nolint:gosec // the test's own file
	if err != nil || !bytes.Equal(onDisk, data) {
		t.Fatalf("written content differs (%d bytes, %v)", len(onDisk), err)
	}

	r, err := sc.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	var back bytes.Buffer
	if _, err := r.WriteTo(&back); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	if !bytes.Equal(back.Bytes(), data) {
		t.Fatalf("read back %d bytes, want %d", back.Len(), len(data))
	}

	fi, err := sc.Stat(p)
	if err != nil || fi.Size() != int64(len(data)) || fi.Name() != "a file.txt" || !fi.Mode().IsRegular() {
		t.Fatalf("Stat: %v %v", fi, err)
	}
	if err := sc.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o640 {
		t.Errorf("Chmod: mode %v", fi.Mode())
	}

	if err := sc.Mkdir(filepath.Join(home, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := sc.Symlink("a file.txt", filepath.Join(home, ".link")); err != nil {
		t.Fatal(err)
	}
	if target, err := sc.ReadLink(filepath.Join(home, ".link")); err != nil || target != "a file.txt" {
		t.Errorf("ReadLink: %q %v", target, err)
	}
	if resolved, err := sc.RealPath(".link"); err != nil || resolved != p {
		t.Errorf("RealPath: %q %v", resolved, err)
	}
	list, err := sc.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]os.FileMode{}
	for _, e := range list {
		names[e.Name()] = e.Mode()
	}
	if !names["sub"].IsDir() || names[".link"]&os.ModeSymlink == 0 || !names["a file.txt"].IsRegular() || len(names) != 3 {
		t.Errorf("ReadDir: %v", names)
	}
	if st, ok := list[0].Sys().(*sftp.FileStat); !ok || int(st.UID) != os.Getuid() {
		t.Errorf("owner did not come through: %#v", list[0].Sys())
	}

	if err := sc.PosixRename(p, filepath.Join(home, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := sc.Rename(filepath.Join(home, "b.txt"), filepath.Join(home, "sub")); err == nil {
		t.Error("Rename onto an existing name must fail")
	}
	if err := sc.Remove(filepath.Join(home, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Stat(filepath.Join(home, "b.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat of a removed file: %v", err)
	}
	if _, err := sc.Open(filepath.Join(home, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Open of a missing file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "sub", "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sc.RemoveDirectory(filepath.Join(home, "sub")); err == nil {
		t.Error("removing a folder that is not empty must fail")
	}
	if err := sc.Remove(filepath.Join(home, "sub", "x")); err != nil {
		t.Fatal(err)
	}
	if err := sc.RemoveDirectory(filepath.Join(home, "sub")); err != nil {
		t.Error(err)
	}

	// Writing into an existing file without truncating keeps the rest.
	q := filepath.Join(home, "keep.txt")
	if err := os.WriteFile(q, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err = sc.OpenFile(q, os.O_WRONLY)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("HELLO"), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(q); string(b) != "HELLO world" { //nolint:gosec // the test's own file
		t.Errorf("partial write: %q", b)
	}
}

func TestSFTPWithServer(t *testing.T) {
	var server string
	for _, p := range sftpServers {
		if _, err := os.Stat(p); err == nil {
			server = p
		}
	}
	if server == "" {
		t.Skip("no sftp-server on this computer")
	}
	home := fake(t)
	c := dial(t, Options{})
	sc, err := sftp.NewClient(c)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close() //nolint:errcheck,gosec // test cleanup
	if wd, err := sc.Getwd(); err != nil || wd != home {
		t.Fatalf("Getwd: %q %v", wd, err)
	}
}

func TestTunnel(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	fake(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() //nolint:errcheck,gosec // test cleanup
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close() //nolint:errcheck,gosec // test cleanup
		buf := make([]byte, 5)
		if _, err := io.ReadFull(conn, buf); err == nil {
			conn.Write(append([]byte("echo:"), buf...)) //nolint:errcheck,gosec // test server
		}
	}()
	c := dial(t, Options{})
	conn, err := c.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck,gosec // test cleanup
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 10)
	conn.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck,gosec // test
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "echo:hello" {
		t.Fatalf("tunnel: %q %v", got, err)
	}
}

// A command still running when its session closes is ended in the
// container too, which the runtime does not do on its own.
func TestHangUpOnClose(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("finds processes through /proc")
	}
	home := fake(t)
	c := dial(t, Options{})
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(home, "pid")
	if err := s.Start(`echo $$ >pid; exec sleep 300`); err != nil {
		t.Fatal(err)
	}
	var pid string
	for i := 0; i < 100 && pid == ""; i++ {
		time.Sleep(50 * time.Millisecond)
		b, _ := os.ReadFile(pidFile) //nolint:gosec // the test's own file
		pid = strings.TrimSpace(string(b))
	}
	if pid == "" {
		t.Fatal("the command did not start")
	}
	_ = s.Close()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat("/proc/" + pid); os.IsNotExist(err) { //nolint:gosec // a pid this test read back
			return
		}
		b, _ := os.ReadFile("/proc/" + pid + "/stat") //nolint:gosec // reading /proc
		if f := strings.Fields(string(b)); len(f) > 2 && f[2] == "Z" {
			return // ended, not yet reaped
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the command kept running after its session closed")
}

// A container that stops answering ends the connection, so the manager
// reconnects.
func TestWatchEndsConnection(t *testing.T) {
	fake(t)
	c, err := Dial(context.Background(), Target{Name: "app"}, Options{CheckInterval: 20 * time.Millisecond, CheckMisses: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close() //nolint:errcheck,gosec // test cleanup
	useCLI(t, func(Kind) (string, error) { return "", apperr.New(apperr.ConnContainer, "gone") })
	done := make(chan struct{})
	go func() {
		c.Wait() //nolint:errcheck,gosec // only the end matters
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection outlived its container")
	}
}

func TestParseStat(t *testing.T) {
	fi, ok := parseStat("41ed 4096 1700000000 0 0 ./my dir")
	if !ok || fi.Name() != "my dir" || !fi.IsDir() || fi.Mode().Perm() != 0o755 || fi.ModTime().Unix() != 1700000000 {
		t.Fatalf("%+v %v", fi, ok)
	}
	fi, ok = parseStat("a1ff 7 1 1000 1000 link")
	if !ok || fi.Mode()&os.ModeSymlink == 0 || fi.Uid() != 1000 {
		t.Fatalf("%+v %v", fi, ok)
	}
	if fi, _ := parseStat("89ed 1 1 0 0 su"); fi.Mode()&os.ModeSetuid == 0 || posixPerm(fi.Mode()) != 0o4755 {
		t.Errorf("setuid lost: %v", fi.Mode())
	}
	for _, bad := range []string{"", "zz 1 1 0 0 x", "81a4 1 1 0 0"} {
		if _, ok := parseStat(bad); ok {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestParseProbe(t *testing.T) {
	if h, s := parseProbe("/root\n/usr/lib/openssh/sftp-server\n"); h != "/root" || s != "/usr/lib/openssh/sftp-server" {
		t.Errorf("%q %q", h, s)
	}
	if h, s := parseProbe("\n"); h != "/" || s != "" {
		t.Errorf("%q %q", h, s)
	}
}

func TestParseLists(t *testing.T) {
	ps := parsePS("web\tnginx:1\tUp 2 hours\ndb,db-alias\tpostgres:16\tUp 3 days\n\n-bad\tx\ty\n")
	if len(ps) != 2 || ps[0] != (Info{"web", "nginx:1", "Up 2 hours"}) || ps[1].Name != "db" {
		t.Errorf("parsePS: %+v", ps)
	}
	table := "SANDBOX ID     NAME           AGENT    STATUS    WORKSPACE\n" +
		"a1b2c3d4e5f6   claude-myapp   claude   running   /Users/me/myapp\n" +
		"0f9e8d7c6b5a   gemini-x       gemini   stopped   /Users/me/x\n"
	got := parseTable(table)
	if len(got) != 2 || got[0] != (Info{"claude-myapp", "claude", "running"}) || got[1].Status != "stopped" {
		t.Errorf("parseTable: %+v", got)
	}
	if got := parseTable("only a header\n"); got != nil {
		t.Errorf("header only: %+v", got)
	}
}

func TestListRuns(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\n[ \"$1\" = ps ] && printf 'web\\tnginx\\tUp\\n' && exit 0\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	useCLI(t, func(Kind) (string, error) { return bin, nil })
	list, err := List(context.Background(), KindDocker)
	if err != nil || len(list) != 1 || list[0].Name != "web" {
		t.Fatalf("%+v %v", list, err)
	}
	var ae *apperr.Error
	if _, err := List(context.Background(), KindSandbox); !errors.As(err, &ae) || ae.Code != apperr.ConnContainer {
		t.Errorf("a failing runtime: %v", err)
	}
}
