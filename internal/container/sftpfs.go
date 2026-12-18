package container

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
)

// shellFS serves SFTP for a container that has no sftp-server: each
// operation is one command in the container, run with its /bin/sh and the
// coreutils or busybox it ships. Paths arrive absolute, cleaned by the
// request server; values are always positional parameters.
type shellFS struct {
	target Target
	home   string
}

// opTimeout bounds one file operation that is not a transfer.
const opTimeout = 60 * time.Second

// fsEnv makes error messages the C locale's, which errFromText reads.
var fsEnv = []string{"LC_ALL=C"}

func (f *shellFS) sh(ctx context.Context, stdin []byte, script string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	out, err := f.target.run(ctx, stdin, fsEnv, append([]string{"/bin/sh", "-c", script, "sh"}, args...)...)
	if err != nil {
		return out, errFromText(err)
	}
	return out, nil
}

// errFromText turns what a failed command printed into the os error SFTP
// reports for it, so the client gets "no such file" or "permission
// denied" and not a bare failure.
func errFromText(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "No such file or directory"):
		return &os.PathError{Op: "sftp", Path: "", Err: os.ErrNotExist}
	case strings.Contains(msg, "Permission denied"), strings.Contains(msg, "Operation not permitted"):
		return &os.PathError{Op: "sftp", Path: "", Err: os.ErrPermission}
	case strings.Contains(msg, "File exists"):
		return &os.PathError{Op: "sftp", Path: "", Err: os.ErrExist}
	}
	return err
}

// statFormat is one file per line: raw mode in hex, size, modify time,
// uid, gid, then the name, which may hold spaces.
const statFormat = "%f %s %Y %u %g %n"

// fileInfo is a file as stat described it.
type fileInfo struct {
	name     string
	size     int64
	mode     os.FileMode
	mtime    time.Time
	uid, gid uint32
}

func (fi *fileInfo) Name() string       { return fi.name }
func (fi *fileInfo) Size() int64        { return fi.size }
func (fi *fileInfo) Mode() os.FileMode  { return fi.mode }
func (fi *fileInfo) ModTime() time.Time { return fi.mtime }
func (fi *fileInfo) IsDir() bool        { return fi.mode.IsDir() }
func (fi *fileInfo) Sys() any           { return nil }

// Uid and Gid make the owner reach the client (sftp.FileInfoUidGid).
func (fi *fileInfo) Uid() uint32 { return fi.uid } //nolint:revive // the name sftp looks for
func (fi *fileInfo) Gid() uint32 { return fi.gid } //nolint:revive // the name sftp looks for

var _ sftp.FileInfoUidGid = (*fileInfo)(nil)

// parseStat reads one statFormat line.
func parseStat(line string) (*fileInfo, bool) {
	f := strings.SplitN(line, " ", 6)
	if len(f) != 6 || f[5] == "" {
		return nil, false
	}
	raw, err1 := strconv.ParseUint(f[0], 16, 32)
	size, err2 := strconv.ParseInt(f[1], 10, 64)
	mt, err3 := strconv.ParseInt(f[2], 10, 64)
	uid, err4 := strconv.ParseUint(f[3], 10, 32)
	gid, err5 := strconv.ParseUint(f[4], 10, 32)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return nil, false
	}
	return &fileInfo{
		name:  path.Base(strings.TrimPrefix(f[5], "./")),
		size:  size,
		mode:  toFileMode(uint32(raw)),
		mtime: time.Unix(mt, 0),
		uid:   uint32(uid),
		gid:   uint32(gid),
	}, true
}

// POSIX file type and mode bits, as stat's %f gives them.
const (
	sIFMT   = 0o170000
	sIFSOCK = 0o140000
	sIFLNK  = 0o120000
	sIFBLK  = 0o060000
	sIFDIR  = 0o040000
	sIFCHR  = 0o020000
	sIFIFO  = 0o010000
	sISUID  = 0o4000
	sISGID  = 0o2000
	sISVTX  = 0o1000
)

func toFileMode(raw uint32) os.FileMode {
	m := os.FileMode(raw & 0o777)
	switch raw & sIFMT {
	case sIFDIR:
		m |= os.ModeDir
	case sIFLNK:
		m |= os.ModeSymlink
	case sIFIFO:
		m |= os.ModeNamedPipe
	case sIFSOCK:
		m |= os.ModeSocket
	case sIFBLK:
		m |= os.ModeDevice
	case sIFCHR:
		m |= os.ModeDevice | os.ModeCharDevice
	}
	if raw&sISUID != 0 {
		m |= os.ModeSetuid
	}
	if raw&sISGID != 0 {
		m |= os.ModeSetgid
	}
	if raw&sISVTX != 0 {
		m |= os.ModeSticky
	}
	return m
}

// posixPerm is the permission part of mode in the bits chmod takes.
func posixPerm(m os.FileMode) uint32 {
	p := uint32(m.Perm())
	if m&os.ModeSetuid != 0 {
		p |= sISUID
	}
	if m&os.ModeSetgid != 0 {
		p |= sISGID
	}
	if m&os.ModeSticky != 0 {
		p |= sISVTX
	}
	return p
}

// listing is a ListerAt over a fixed slice.
type listing []os.FileInfo

func (l listing) ListAt(out []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(out, l[off:])
	if n < len(out) {
		return n, io.EOF
	}
	return n, nil
}

const (
	statScript  = `exec stat -c "$2" "$1"`
	statLScript = `exec stat -L -c "$2" "$1"`
	// listScript lists a folder's entries, hidden ones included, one stat
	// line each; an entry that vanished meanwhile is left out.
	listScript = `cd "$1" || exit 1
if command -v find >/dev/null 2>&1; then
	find . -mindepth 1 -maxdepth 1 -exec stat -c "$2" {} + 2>/dev/null
else
	for f in .[!.]* ..?* *; do
		if [ -e "$f" ] || [ -L "$f" ]; then stat -c "$2" "./$f" 2>/dev/null; fi
	done
fi
exit 0`
)

// Filelist answers List, Stat and Readlink.
func (f *shellFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "List":
		out, err := f.sh(r.Context(), nil, listScript, r.Filepath, statFormat)
		if err != nil {
			return nil, err
		}
		var l listing
		for _, line := range strings.Split(string(out), "\n") {
			if fi, ok := parseStat(line); ok {
				l = append(l, fi)
			}
		}
		return l, nil
	case "Stat":
		return f.stat(r.Context(), r.Filepath, statLScript)
	case "Readlink":
		target, err := f.Readlink(r.Filepath)
		if err != nil {
			return nil, err
		}
		return listing{&fileInfo{name: target}}, nil
	}
	return nil, sftp.ErrSSHFxOpUnsupported
}

// Lstat is Stat without following a final link.
func (f *shellFS) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	return f.stat(r.Context(), r.Filepath, statScript)
}

func (f *shellFS) stat(ctx context.Context, p, script string) (sftp.ListerAt, error) {
	out, err := f.sh(ctx, nil, script, p, statFormat)
	if err != nil {
		return nil, err
	}
	fi, ok := parseStat(strings.TrimRight(string(out), "\n"))
	if !ok {
		return nil, errors.New("stat said something unexpected")
	}
	fi.name = path.Base(p)
	return listing{fi}, nil
}

// Readlink gives a link's target as it is written.
func (f *shellFS) Readlink(p string) (string, error) {
	out, err := f.sh(context.Background(), nil, `exec readlink "$1"`, p)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// RealPath resolves p, relative to the home folder, links and all. A path
// that does not exist resolves to itself, cleaned.
func (f *shellFS) RealPath(p string) (string, error) {
	if !path.IsAbs(p) {
		p = path.Join(f.home, p)
	}
	p = path.Clean(p)
	out, err := f.sh(context.Background(), nil, `realpath "$1" 2>/dev/null || readlink -f "$1"`, p)
	if res := strings.TrimSuffix(string(out), "\n"); err == nil && path.IsAbs(res) {
		return res, nil
	}
	return p, nil
}

// Filecmd answers Setstat, Rename, Rmdir, Mkdir, Link, Symlink and Remove.
func (f *shellFS) Filecmd(r *sftp.Request) error {
	ctx := r.Context()
	var err error
	switch r.Method {
	case "Setstat":
		return f.setstat(ctx, r)
	case "Rename":
		// SFTP's rename does not replace an existing file.
		_, err = f.sh(ctx, nil, `if [ -e "$2" ] || [ -L "$2" ]; then echo "$2: File exists" >&2; exit 1; fi
exec mv -f "$1" "$2"`, r.Filepath, r.Target)
	case "Rmdir":
		_, err = f.sh(ctx, nil, `exec rmdir "$1"`, r.Filepath)
	case "Mkdir":
		_, err = f.sh(ctx, nil, `exec mkdir "$1"`, r.Filepath)
	case "Link":
		_, err = f.sh(ctx, nil, `exec ln "$1" "$2"`, r.Filepath, r.Target)
	case "Symlink":
		// Filepath is the link's target, as given; Target is the new link.
		_, err = f.sh(ctx, nil, `exec ln -s -- "$1" "$2"`, r.Filepath, r.Target)
	case "Remove":
		_, err = f.sh(ctx, nil, `if [ ! -e "$1" ] && [ ! -L "$1" ]; then echo "$1: No such file or directory" >&2; exit 1; fi
if [ -d "$1" ] && [ ! -L "$1" ]; then echo "$1: Is a directory" >&2; exit 1; fi
exec rm -f "$1"`, r.Filepath)
	default:
		return sftp.ErrSSHFxOpUnsupported
	}
	return err
}

// PosixRename replaces the target, as rename(2) does.
func (f *shellFS) PosixRename(r *sftp.Request) error {
	_, err := f.sh(r.Context(), nil, `if [ -d "$2" ] && [ ! -L "$2" ]; then echo "$2: Is a directory" >&2; exit 1; fi
exec mv -f "$1" "$2"`, r.Filepath, r.Target)
	return err
}

// setstat changes owner, then mode (chown clears setuid), size and times.
func (f *shellFS) setstat(ctx context.Context, r *sftp.Request) error {
	flags, attrs := r.AttrFlags(), r.Attributes()
	own, mode, size, mtime := "", "", "", ""
	if flags.UidGid {
		own = strconv.FormatUint(uint64(attrs.UID), 10) + ":" + strconv.FormatUint(uint64(attrs.GID), 10)
	}
	if flags.Permissions {
		mode = strconv.FormatUint(uint64(posixPerm(attrs.FileMode())), 8)
	}
	if flags.Size {
		size = strconv.FormatUint(attrs.Size, 10)
	}
	if flags.Acmodtime {
		mtime = "@" + strconv.FormatUint(uint64(attrs.Mtime), 10)
	}
	_, err := f.sh(ctx, nil, `p=$1
if [ -n "$2" ]; then chown "$2" "$p" || exit 1; fi
if [ -n "$3" ]; then chmod "$3" "$p" || exit 1; fi
if [ -n "$4" ]; then truncate -s "$4" "$p" || exit 1; fi
if [ -n "$5" ]; then touch -c -d "$5" "$p" || exit 1; fi
exit 0`, r.Filepath, own, mode, size, mtime)
	return err
}

// Fileread opens a file for reading. Its content is copied to a temporary
// file here as it arrives, and reads wait for the part they want: the
// client reads many parts at once, in any order.
func (f *shellFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	return f.openRead(r.Filepath)
}

func (f *shellFS) openRead(p string) (*spool, error) {
	ctx, cancel := context.WithCancel(context.Background())
	c, err := f.target.command(ctx, false, fsEnv, "/bin/sh", "-c", `exec cat "$1"`, "sh", p)
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	var errb bytes.Buffer
	c.Stderr = &limitedBuffer{buf: &errb, max: maxErr}
	tmp, err := os.CreateTemp("", "davish-container-*")
	if err != nil {
		cancel()
		return nil, err
	}
	if err := c.Start(); err != nil {
		cancel()
		tmp.Close()           //nolint:errcheck,gosec // unused
		os.Remove(tmp.Name()) //nolint:errcheck,gosec // unused
		return nil, err
	}
	s := &spool{f: tmp, cancel: cancel}
	s.cond = sync.NewCond(&s.mu)
	go s.fill(out, func() error {
		if err := c.Wait(); err != nil {
			return errFromText(&runError{err: err, stderr: clip(errb.String())})
		}
		return nil
	})
	// Wait for the first bytes or the end, so that a file that cannot be
	// read fails the open, as it would over SSH.
	s.mu.Lock()
	for s.n == 0 && !s.done {
		s.cond.Wait()
	}
	failed := s.done && s.err != nil
	err = s.err
	s.mu.Unlock()
	if failed {
		s.Close() //nolint:errcheck,gosec // failed
		return nil, err
	}
	return s, nil
}

// limitedBuffer keeps at most max bytes of what is written to it.
type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// spool is a file being copied from the container, readable at any offset
// already copied.
type spool struct {
	f      *os.File
	cancel context.CancelFunc

	mu   sync.Mutex
	cond *sync.Cond
	n    int64 // bytes copied so far
	done bool
	err  error // why the copy ended early, nil after a clean EOF
}

func (s *spool) fill(r io.Reader, wait func() error) {
	buf := make([]byte, 64<<10)
	var off int64
	var err error
	for {
		k, rerr := r.Read(buf)
		if k > 0 {
			if _, werr := s.f.WriteAt(buf[:k], off); werr != nil {
				err = werr
				break
			}
			off += int64(k)
			s.mu.Lock()
			s.n = off
			s.cond.Broadcast()
			s.mu.Unlock()
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				err = rerr
			}
			break
		}
	}
	if werr := wait(); err == nil {
		err = werr
	}
	s.mu.Lock()
	s.done, s.err = true, err
	s.cond.Broadcast()
	s.mu.Unlock()
}

// ReadAt waits until the bytes asked for have arrived or the file ended.
func (s *spool) ReadAt(p []byte, off int64) (int, error) {
	end := off + int64(len(p))
	s.mu.Lock()
	for !s.done && s.n < end {
		s.cond.Wait()
	}
	n, err := s.n, s.err
	s.mu.Unlock()
	if off >= n {
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	k := min(int64(len(p)), n-off)
	got, rerr := s.f.ReadAt(p[:k], off)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return got, rerr
	}
	if int64(got) < int64(len(p)) {
		if err != nil {
			return got, err
		}
		return got, io.EOF
	}
	return got, nil
}

// Close stops the copy and deletes the temporary file.
func (s *spool) Close() error {
	s.cancel()
	s.mu.Lock()
	for !s.done {
		s.cond.Wait()
	}
	s.mu.Unlock()
	s.f.Close()                  //nolint:errcheck,gosec // read-only from here
	return os.Remove(s.f.Name()) //nolint:gosec // ours
}

// Filewrite opens a file for writing.
func (f *shellFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	return f.openWrite(r)
}

// OpenFile opens a file for reading and writing.
func (f *shellFS) OpenFile(r *sftp.Request) (sftp.WriterAtReaderAt, error) {
	return f.openWrite(r)
}

// openWrite creates or truncates the file now, as the flags ask, and
// collects the writes in a temporary file here; Close sends the result.
// A file opened without truncation starts from its current content.
func (f *shellFS) openWrite(r *sftp.Request) (*draft, error) {
	fl := r.Pflags()
	ctx := r.Context()
	mode := "keep"
	switch {
	case fl.Creat && fl.Excl:
		mode = "excl"
	case fl.Trunc && fl.Creat:
		mode = "trunc"
	case fl.Trunc:
		mode = "trunc-existing"
	case fl.Creat:
		mode = "create"
	}
	// Prints the current content when the file is kept as it is.
	out, err := f.shWithOutput(ctx, `p=$1
case $2 in
excl) set -C; : >"$p" || exit 1 ;;
trunc) : >"$p" || exit 1 ;;
trunc-existing) if [ ! -e "$p" ]; then echo "$p: No such file or directory" >&2; exit 1; fi; : >"$p" || exit 1 ;;
create) if [ ! -e "$p" ]; then : >"$p" || exit 1; fi; exec cat "$p" ;;
*) exec cat "$p" ;;
esac`, r.Filepath, mode)
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp("", "davish-container-*")
	if err != nil {
		return nil, err
	}
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()           //nolint:errcheck,gosec // failed
		os.Remove(tmp.Name()) //nolint:errcheck,gosec // failed
		return nil, err
	}
	return &draft{fs: f, path: r.Filepath, f: tmp}, nil
}

// shWithOutput is sh without its time limit: an existing file's content,
// however large, comes back through it.
func (f *shellFS) shWithOutput(ctx context.Context, script string, args ...string) ([]byte, error) {
	out, err := f.target.run(ctx, nil, fsEnv, append([]string{"/bin/sh", "-c", script, "sh"}, args...)...)
	if err != nil {
		return nil, errFromText(err)
	}
	return out, nil
}

// draft is a file being written: the writes land in a temporary file here
// and Close copies it into the container in one go.
type draft struct {
	fs    *shellFS
	path  string
	f     *os.File
	mu    sync.Mutex
	dirty bool
	once  sync.Once
	err   error
}

func (d *draft) WriteAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	d.dirty = true
	d.mu.Unlock()
	return d.f.WriteAt(p, off)
}

func (d *draft) ReadAt(p []byte, off int64) (int, error) { return d.f.ReadAt(p, off) }

// Close sends what was written, if anything was, and deletes the
// temporary file.
func (d *draft) Close() error {
	d.once.Do(func() {
		defer os.Remove(d.f.Name()) //nolint:errcheck // ours
		defer d.f.Close()           //nolint:errcheck // ours
		d.mu.Lock()
		dirty := d.dirty
		d.mu.Unlock()
		if !dirty {
			return
		}
		if _, err := d.f.Seek(0, io.SeekStart); err != nil {
			d.err = err
			return
		}
		c, err := d.fs.target.command(context.Background(), false, fsEnv, "/bin/sh", "-c", `exec cat >"$1"`, "sh", d.path)
		if err != nil {
			d.err = err
			return
		}
		var errb bytes.Buffer
		c.Stdin, c.Stderr = d.f, &limitedBuffer{buf: &errb, max: maxErr}
		if err := c.Run(); err != nil {
			d.err = errFromText(&runError{err: err, stderr: clip(errb.String())})
		}
	})
	return d.err
}
