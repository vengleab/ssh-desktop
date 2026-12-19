package container

import (
	"net"
	"os"
	"sync"
	"time"
)

// pipePair is two connected ends of an in-process connection. net.Pipe will
// not do: it has no buffer, and both ends of an SSH handshake write their
// version line before reading the other's, so each would wait on the other
// for ever. Two OS pipes give each direction the kernel's buffer.
func pipePair() (net.Conn, net.Conn, error) {
	ar, bw, err := os.Pipe() // b writes, a reads
	if err != nil {
		return nil, nil, err
	}
	br, aw, err := os.Pipe() // a writes, b reads
	if err != nil {
		ar.Close() //nolint:errcheck,gosec // failing
		bw.Close() //nolint:errcheck,gosec // failing
		return nil, nil, err
	}
	return &pipeConn{r: ar, w: aw}, &pipeConn{r: br, w: bw}, nil
}

// pipeConn is one end of pipePair.
type pipeConn struct {
	r, w *os.File
	once sync.Once
}

func (c *pipeConn) Read(b []byte) (int, error)  { return c.r.Read(b) }
func (c *pipeConn) Write(b []byte) (int, error) { return c.w.Write(b) }

// Close ends both directions: the other end reads EOF and its writes fail.
func (c *pipeConn) Close() error {
	c.once.Do(func() {
		c.w.Close() //nolint:errcheck,gosec // closing anyway
		c.r.Close() //nolint:errcheck,gosec // closing anyway
	})
	return nil
}

func (c *pipeConn) LocalAddr() net.Addr  { return pipeAddr{} }
func (c *pipeConn) RemoteAddr() net.Addr { return pipeAddr{} }

// SSH sets no deadlines on a connection it did not dial.
func (c *pipeConn) SetDeadline(time.Time) error      { return nil }
func (c *pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *pipeConn) SetWriteDeadline(time.Time) error { return nil }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "container" }
