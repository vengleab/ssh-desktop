package container

import "strings"

// The scripts below run with the container's /bin/sh, which may be dash,
// busybox ash or bash: POSIX only. Values never go into the text of a
// script; they are its positional parameters, each its own argument.

// prelude makes a command's environment look like an SSH login's, which
// sshd sets up and `docker exec` does not: USER, LOGNAME and SHELL (from
// /etc/passwd, /bin/sh when the account has none or a nologin one), and
// the home folder as the working directory.
const prelude = `u=$(id -un 2>/dev/null) || u=
export USER="${USER:-$u}" LOGNAME="${LOGNAME:-$u}"
if [ -z "$SHELL" ] || [ ! -x "$SHELL" ]; then
	s=
	if [ -n "$u" ] && [ -r /etc/passwd ]; then
		while IFS=: read -r n _ _ _ _ _ x; do
			if [ "$n" = "$u" ]; then s=$x; break; fi
		done </etc/passwd
	fi
	case $s in */nologin|*/false) s= ;; esac
	if [ -z "$s" ] || [ ! -x "$s" ]; then s=/bin/sh; fi
	export SHELL="$s"
fi
if [ -n "$HOME" ]; then cd "$HOME" 2>/dev/null; fi
`

// shellScript starts the login shell, as sshd does for a session that asks
// for no command.
const shellScript = prelude + `if "$SHELL" -l -c : 2>/dev/null; then exec "$SHELL" -l; fi
exec "$SHELL"
`

// execScript runs $1 with the login shell's -c, as sshd runs a command.
const execScript = prelude + `exec "$SHELL" -c "$1"
`

// probeScript prints the home folder, then the first of its parameters
// that is an executable: OpenSSH's sftp-server, where distributions put it.
const probeScript = `pwd
for p; do
	if [ -x "$p" ]; then printf '%s\n' "$p"; break; fi
done
`

// sftpServers are where distributions install OpenSSH's sftp-server: Debian
// and Ubuntu, Fedora and RHEL, Arch, Alpine, and the rest. Tests empty it.
var sftpServers = []string{
	"/usr/lib/openssh/sftp-server",
	"/usr/libexec/openssh/sftp-server",
	"/usr/lib/ssh/sftp-server",
	"/usr/libexec/sftp-server",
	"/usr/lib/sftp-server",
	"/usr/sbin/sftp-server",
}

// parseProbe reads probeScript's answer.
func parseProbe(out string) (home, sftpServer string) {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) > 0 {
		home = strings.TrimSpace(lines[0])
	}
	if !strings.HasPrefix(home, "/") {
		home = "/"
	}
	if len(lines) > 1 {
		sftpServer = strings.TrimSpace(lines[1])
	}
	return home, sftpServer
}

// sftpServerScript runs sftp-server ($1) from the home folder, where
// relative paths start.
const sftpServerScript = prelude + `exec "$1"
`

// forwardScript relays stdin and stdout to TCP $1 port $2 with whatever the
// container has: socat, nc, or bash's /dev/tcp.
const forwardScript = `if command -v socat >/dev/null 2>&1; then exec socat - "TCP:$1:$2"; fi
if command -v nc >/dev/null 2>&1; then exec nc "$1" "$2"; fi
if command -v bash >/dev/null 2>&1; then
	exec bash -c 'exec 3<>"/dev/tcp/$1/$2" || exit 1; cat <&3 & cat >&3; kill $! 2>/dev/null' bash "$1" "$2"
fi
echo "the container has no socat, nc or bash to open a tunnel with" >&2
exit 127
`

// killScript sends each signal after $1 to every process whose environment
// holds $1 (DAVISH_SESSION=<marker>). Only the user's own processes can be
// read, and those are the only ones it may signal anyway.
const killScript = `m=$1; shift
for sig; do
	for d in /proc/[0-9]*; do
		if tr '\0' '\n' <"$d/environ" 2>/dev/null | grep -qx "$m"; then
			kill -s "$sig" "${d#/proc/}" 2>/dev/null
		fi
	done
done
exit 0
`
