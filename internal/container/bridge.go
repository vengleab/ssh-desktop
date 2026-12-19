package container

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"davish/internal/apperr"
)

// Options tunes the bridge; zero values take the defaults.
type Options struct {
	// CheckInterval is how often a quiet container is asked whether it is
	// still there (default 15s), and CheckMisses how many unanswered checks
	// in a row end the connection (default 3), which makes the manager
	// reconnect as it does for a server that went away.
	CheckInterval time.Duration
	CheckMisses   int
	// CheckTimeout bounds one check and the first one, in Dial (default 10s).
	CheckTimeout time.Duration
	Log          *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.CheckInterval == 0 {
		o.CheckInterval = 15 * time.Second
	}
	if o.CheckMisses == 0 {
		o.CheckMisses = 3
	}
	if o.CheckTimeout == 0 {
		o.CheckTimeout = 10 * time.Second
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return o
}

// Dial checks that the container answers and returns an SSH client whose
// sessions run in it. Closing the client ends every command it started.
func Dial(ctx context.Context, t Target, opts Options) (*ssh.Client, error) {
	opts = opts.withDefaults()
	cctx, cancel := context.WithTimeout(ctx, opts.CheckTimeout)
	err := t.Check(cctx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, apperr.Wrap(apperr.ConnNotConnected, "connecting was canceled", ctx.Err())
		}
		var ae *apperr.Error
		if errors.As(err, &ae) {
			return nil, err
		}
		return nil, apperr.Wrap(apperr.ConnContainer, "the container did not answer in time", err)
	}

	// A key for this connection only: the client checks it is talking to
	// this very bridge, and nothing is kept.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)

	near, far, err := pipePair()
	if err != nil {
		return nil, err
	}
	b := &bridge{target: t, opts: opts, log: opts.Log}
	ready := make(chan error, 1)
	// The bridge lives as long as the connection, not as long as ctx.
	go func() { //nolint:contextcheck // see above
		sc, chans, reqs, err := ssh.NewServerConn(far, cfg)
		ready <- err
		if err != nil {
			far.Close() //nolint:errcheck,gosec // handshake failed
			return
		}
		b.serve(sc, chans, reqs)
	}()

	login := t.User
	if login == "" {
		login = "container"
	}
	c, chans, reqs, err := ssh.NewClientConn(near, "container:"+t.Name, &ssh.ClientConfig{
		User:            login,
		HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()),
		Timeout:         opts.CheckTimeout,
	})
	if serr := <-ready; err == nil && serr != nil {
		err = serr
	}
	if err != nil {
		near.Close() //nolint:errcheck,gosec // handshake failed
		return nil, apperr.Wrap(apperr.Internal, "cannot start the container bridge", err)
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// bridge is the server end of one connection.
type bridge struct {
	target Target
	opts   Options
	log    *slog.Logger

	// mu guards info.
	mu   sync.Mutex
	info *containerInfo
}

// containerInfo is what SFTP needs to know about the container, asked once
// per connection.
type containerInfo struct {
	home       string // the user's home, where relative paths start
	sftpServer string // OpenSSH's sftp-server in the container, "" if none
}

func (b *bridge) serve(sc *ssh.ServerConn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.watch(ctx, sc)
	go func() {
		for r := range reqs {
			// keepalive@openssh.com and anything else: answered, so the
			// client's keepalives see a live connection; the container's own
			// liveness is watch's business.
			if r.WantReply {
				r.Reply(r.Type == "keepalive@openssh.com", nil) //nolint:errcheck,gosec // the client may be gone
			}
		}
	}()
	var wg sync.WaitGroup
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				newSession(b, ch).serve(ctx, creqs)
			}()
		case "direct-tcpip":
			wg.Add(1)
			go func() {
				defer wg.Done()
				b.forward(ctx, nc)
			}()
		default:
			nc.Reject(ssh.UnknownChannelType, "not supported in a container") //nolint:errcheck,gosec // the client may be gone
		}
	}
	cancel()
	wg.Wait()
}

// watch asks the container now and then whether it still answers, and ends
// the connection when it stops: the manager then reconnects, as for a
// server that went away.
func (b *bridge) watch(ctx context.Context, sc *ssh.ServerConn) {
	tick := time.NewTicker(b.opts.CheckInterval)
	defer tick.Stop()
	missed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		cctx, cancel := context.WithTimeout(ctx, b.opts.CheckTimeout)
		err := b.target.Check(cctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			missed = 0
			continue
		}
		if missed++; missed >= b.opts.CheckMisses {
			b.log.Warn("container stopped answering", "container", b.target.Name, "err", err.Error())
			sc.Close() //nolint:errcheck,gosec // ends the client, which reconnects
			return
		}
	}
}

// containerInfo asks the container for the user's home and its sftp-server,
// once per connection.
func (b *bridge) containerInfo(ctx context.Context) (containerInfo, error) {
	b.mu.Lock()
	if b.info != nil {
		info := *b.info
		b.mu.Unlock()
		return info, nil
	}
	b.mu.Unlock()

	out, err := b.target.run(ctx, nil, nil, append([]string{"/bin/sh", "-c", prelude + probeScript, "sh"}, sftpServers...)...)
	if err != nil {
		return containerInfo{}, err
	}
	home, server := parseProbe(string(out))
	info := containerInfo{home: home, sftpServer: server}
	b.mu.Lock()
	b.info = &info
	b.mu.Unlock()
	return info, nil
}

// forward opens a direct-tcpip channel (a tunnel to host:port as the
// container sees it) with whatever relay the container has.
func (b *bridge) forward(ctx context.Context, nc ssh.NewChannel) {
	var req struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil || req.Port == 0 || req.Port > 65535 || !safeHost(req.Host) {
		nc.Reject(ssh.ConnectionFailed, "bad address") //nolint:errcheck,gosec // the client may be gone
		return
	}
	marker := newMarker()
	cmd, err := b.target.command(ctx, false, []string{markerEnv(marker)}, "/bin/sh", "-c", forwardScript, "sh", req.Host, strconv.Itoa(int(req.Port)))
	if err != nil {
		nc.Reject(ssh.ConnectionFailed, err.Error()) //nolint:errcheck,gosec // the client may be gone
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	// A direct-tcpip channel has no stderr; what the relay says goes to
	// the log.
	var errb bytes.Buffer
	p, err := startPlain(cmd, ch, &limitedBuffer{buf: &errb, max: maxErr})
	if err != nil {
		ch.Close() //nolint:errcheck,gosec // nothing to relay
		return
	}
	p.marker = marker
	ended := make(chan struct{})
	go func() {
		code := p.wait()
		close(ended)
		if code != 0 && errb.Len() > 0 {
			b.log.Info("container tunnel ended", "container", b.target.Name, "code", code, "said", clip(errb.String()))
		}
		ch.CloseWrite() //nolint:errcheck,gosec // the client may be gone
		ch.Close()      //nolint:errcheck,gosec // done
	}()
	// The requests end when the channel closes: a relay still running then
	// is ended, here and in the container.
	for r := range reqs {
		if r.WantReply {
			r.Reply(false, nil) //nolint:errcheck,gosec // the client may be gone
		}
	}
	select {
	case <-ended:
	default:
		p.kill()
		b.hangUp(marker) //nolint:contextcheck // the cleanup outlives the tunnel
	}
}

// safeHost is a host name or address a tunnel may name.
func safeHost(h string) bool {
	if h == "" || len(h) > 255 || h[0] == '-' {
		return false
	}
	if net.ParseIP(h) != nil {
		return true
	}
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// newMarker names one command, so that its processes can be found in the
// container and ended when the session goes away before they do: the
// runtime does not end them when its exec client is killed.
func newMarker() string {
	b := make([]byte, 12)
	rand.Read(b) //nolint:errcheck,gosec // crypto/rand does not fail
	return hex.EncodeToString(b)
}

func markerEnv(marker string) string { return markerVar + "=" + marker }

// markerVar is the variable that carries a command's marker.
const markerVar = "DAVISH_SESSION"

// hangUp signals every process of marker's command in the container: HUP,
// as a closed terminal does, then TERM for those that ignore it. It runs in
// the background, bounded, and gives up quietly: the container may be gone.
func (b *bridge) hangUp(marker string, signals ...string) {
	if len(signals) == 0 {
		signals = []string{"HUP", "TERM"}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), b.opts.CheckTimeout)
		defer cancel()
		args := append([]string{"/bin/sh", "-c", killScript, "sh", markerEnv(marker)}, signals...)
		if _, err := b.target.run(ctx, nil, nil, args...); err != nil {
			b.log.Debug("could not signal a container command", "container", b.target.Name, "err", err.Error())
		}
	}()
}
