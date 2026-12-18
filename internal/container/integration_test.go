//go:build integration

package container

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/pkg/sftp"
)

// testImage is the image the integration test starts a container from;
// DAVISH_TEST_IMAGE picks another (an Alpine one tries busybox).
func testImage() string {
	if img := os.Getenv("DAVISH_TEST_IMAGE"); img != "" {
		return img
	}
	return "debian:stable-slim"
}

// startContainer runs a throwaway container that sleeps, as user when set.
func startContainer(t *testing.T, user string) string {
	t.Helper()
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker is not running")
	}
	args := []string{"run", "-d", "--rm"}
	if user != "" {
		args = append(args, "-u", user)
	}
	args = append(args, testImage(), "sleep", "infinity")
	out, err := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // test
	if err != nil {
		t.Skipf("cannot start a container: %s", out)
	}
	id := strings.TrimSpace(string(out))[:12]
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", id).Run() }) //nolint:errcheck,gosec // test cleanup
	return id
}

func TestDockerIntegration(t *testing.T) {
	for _, tc := range []struct{ name, runAs, execAs string }{
		{"root", "", ""},
		{"exec as another user", "", "1000:1000"},
		{"container's own user", "1000:1000", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := startContainer(t, tc.runAs)
			c, err := Dial(context.Background(), Target{Kind: KindDocker, Name: id, User: tc.execAs}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close() //nolint:errcheck,gosec // test cleanup

			s, err := c.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			out, err := s.CombinedOutput(`printf '%s|%s|' "$SHELL" "$(pwd)"; uname -s`)
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			t.Logf("shell|pwd|os: %s", out)
			if !strings.HasSuffix(strings.TrimSpace(string(out)), "Linux") {
				t.Errorf("unexpected: %q", out)
			}

			s, _ = c.NewSession()
			if err := s.RequestPty("xterm-256color", 24, 80, nil); err != nil {
				t.Fatal(err)
			}
			out, err = s.CombinedOutput("tty; stty size")
			if err != nil || !strings.Contains(string(out), "24 80") {
				t.Errorf("pty: %q %v", out, err)
			}

			sc, err := sftp.NewClient(c)
			if err != nil {
				t.Fatal(err)
			}
			defer sc.Close() //nolint:errcheck,gosec // test cleanup
			home, err := sc.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			dir := "/tmp/davish-it"
			if err := sc.MkdirAll(dir); err != nil {
				t.Fatal(err)
			}
			data := bytes.Repeat([]byte("davish "), 100000)
			f, err := sc.Create(dir + "/f.txt")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.ReadFrom(bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			r, err := sc.Open(dir + "/f.txt")
			if err != nil {
				t.Fatal(err)
			}
			var back bytes.Buffer
			if _, err := r.WriteTo(&back); err != nil {
				t.Fatal(err)
			}
			_ = r.Close()
			if !bytes.Equal(back.Bytes(), data) {
				t.Errorf("read back %d bytes, want %d", back.Len(), len(data))
			}
			list, err := sc.ReadDir("/etc")
			if err != nil || len(list) < 5 {
				t.Errorf("ReadDir /etc: %d entries, %v", len(list), err)
			}
			if _, err := sc.Stat("/etc/os-release"); err != nil {
				t.Error(err)
			}
			t.Logf("home %s, %d entries in /etc", home, len(list))
		})
	}
}
