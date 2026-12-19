//go:build !windows

package conn

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"davish/internal/platform"
	"davish/internal/store"
)

// fakeDocker runs `docker exec … NAME CMD…` here, on this computer.
const fakeDocker = `#!/bin/sh
[ "$1" = exec ] && shift
while [ $# -gt 0 ]; do
	case $1 in
	-i|-t) shift ;;
	-u) shift 2 ;;
	-e) export "$2"; shift 2 ;;
	*) break ;;
	esac
done
shift
exec "$@"
`

// A container server connects without host key, login or network, and its
// sessions, SFTP and OS detection work as a server's do.
func TestConnectContainer(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	t.Setenv("HOME", home)

	st := &statusLog{}
	m := NewManager(oneServer{ID: "c", Name: "app", Protocol: store.ProtocolContainer, Container: "app", ContainerKind: "docker", Host: "app"},
		passphraseOnly(""), NewHostKeys(filepath.Join(t.TempDir(), "known_hosts")), st, slog.New(slog.DiscardHandler), Options{})
	t.Cleanup(m.Close)
	if err := m.Connect(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	client, err := m.Client("c")
	if err != nil {
		t.Fatal(err)
	}
	s, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Output("echo hi")
	if err != nil || strings.TrimSpace(string(out)) != "hi" {
		t.Fatalf("exec: %q %v", out, err)
	}
	sc, err := m.SFTP("c")
	if err != nil {
		t.Fatal(err)
	}
	if wd, err := sc.Getwd(); err != nil || wd != home {
		t.Errorf("Getwd: %q %v", wd, err)
	}
	if os := m.WaitPlatform(context.Background(), "c"); os != platform.Linux && os != platform.Darwin {
		t.Errorf("platform: %v", os)
	}
	if err := m.CheckKeyLogin(context.Background(), "c"); err == nil {
		t.Error("a container has no key login to check")
	}
}
