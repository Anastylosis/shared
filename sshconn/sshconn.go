// Package sshconn is one SSH connection to a host: how to log in, how to know
// that it is the right host, and how to notice that the connection is gone.
// What is done over it is up to the app.
package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// ErrDown means that the connection is gone. It stays gone: nothing connects
// again by itself, so that work stops before it changes anything else.
var ErrDown = errors.New("the SSH connection is down")

// Config is how to reach a host. Only Host and User are needed.
type Config struct {
	Host, User string
	Port       int // 22 if zero

	// KeyFile is tried first, then the keys of ssh-agent. Without it that is
	// the agent, then ~/.ssh/id_ed25519, id_ecdsa and id_rsa. A leading ~ is
	// the home folder, here and in KnownHostsFile.
	KeyFile string
	// Passphrase opens the key files that have one. Without it the agent has
	// to hold their keys.
	Passphrase string
	// Password is tried after all keys.
	Password string

	KnownHostsFile string // ~/.ssh/known_hosts if empty
	// AcceptNewHostKey writes a host that is not in known_hosts yet into it.
	// A host whose key has changed is refused all the same.
	AcceptNewHostKey bool

	Timeout   time.Duration // for connecting and logging in, 15s if zero
	KeepAlive time.Duration // between two signs of life, 30s if zero
}

// LoginError is a login that failed.
type LoginError struct {
	Addr string // empty if there was nothing to log in with
	// Refused says that the host took none of what was offered.
	Refused bool
	// NeedAgent are the key files that have a passphrase and are not in
	// ssh-agent. One of them may be the key the host wants.
	NeedAgent []string
	Err       error
}

func (e *LoginError) Error() string {
	var b strings.Builder
	switch {
	case e.Addr == "":
	case e.Refused:
		b.WriteString(e.Addr + " refused the login: ")
	default:
		b.WriteString("SSH handshake with " + e.Addr + ": ")
	}
	if len(e.NeedAgent) > 0 {
		b.WriteString("not in ssh-agent, but with a passphrase: " + strings.Join(e.NeedAgent, ", ") + ": ")
	}
	return b.String() + e.Err.Error()
}

func (e *LoginError) Unwrap() error { return e.Err }

// Conn is a connection. It is safe for use by several goroutines.
type Conn struct {
	client  *ssh.Client
	label   string
	timeout time.Duration

	closing   chan struct{}
	closeOnce sync.Once
	closeErr  error
	watching  sync.WaitGroup

	mu       sync.Mutex
	down     error
	sessions []*sftp.Client
}

// Dial connects and logs in.
//
// It fails with a *LoginError, a *KeyError, a *HostKeyError, ErrNoKnownHosts
// or the error of the network.
func Dial(ctx context.Context, cfg Config) (*Conn, error) {
	if cfg.Host == "" || cfg.User == "" {
		return nil, errors.New("SSH needs a host and a user")
	}
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.KeepAlive <= 0 {
		cfg.KeepAlive = 30 * time.Second
	}
	creds, err := findCredentials(cfg)
	if err != nil {
		return nil, err
	}
	defer creds.close()
	hosts, err := openKnownHosts(cfg)
	if err != nil {
		return nil, err
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	d := net.Dialer{Timeout: cfg.Timeout}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", addr, err)
	}
	client, err := login(ctx, raw, addr, cfg, creds, hosts)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	c := &Conn{client: client, label: cfg.User + "@" + addr, timeout: cfg.Timeout, closing: make(chan struct{})}
	c.watching.Go(func() { c.keepAlive(cfg.KeepAlive) })
	c.watching.Go(func() {
		err := client.Wait()
		if err == nil {
			err = io.EOF
		}
		c.lost(fmt.Errorf("the connection ended: %w", err))
	})
	return c, nil
}

func login(ctx context.Context, raw net.Conn, addr string, cfg Config, creds *credentials, hosts *hostKeys) (*ssh.Client, error) {
	// The handshake has no limit of its own, and a host half asleep may take
	// the connection and then say nothing. The limit is lifted afterwards.
	if err := raw.SetDeadline(time.Now().Add(cfg.Timeout)); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	sc, chans, reqs, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{
		User:              cfg.User,
		Auth:              creds.methods(cfg.Password),
		HostKeyCallback:   hosts.check,
		HostKeyAlgorithms: hosts.algorithms(addr, raw.RemoteAddr()),
		Timeout:           cfg.Timeout,
	})
	if err != nil {
		var hk *HostKeyError
		if errors.As(err, &hk) {
			return nil, hk
		}
		if ctx.Err() != nil {
			return nil, &LoginError{Addr: addr, Err: ctx.Err()}
		}
		e := &LoginError{Addr: addr, Err: err}
		// x/crypto has no type for this. A host that has seen too many bad
		// logins may also just hang up.
		e.Refused = strings.Contains(err.Error(), "unable to authenticate")
		if e.Refused || errors.Is(err, io.EOF) {
			e.NeedAgent = creds.needAgent
		}
		return nil, e
	}
	if err := raw.SetDeadline(time.Time{}); err != nil {
		_ = sc.Close()
		return nil, err
	}
	return ssh.NewClient(sc, chans, reqs), nil
}

// String is user@host:port.
func (c *Conn) String() string { return c.label }

// Client is for everything that goes over the connection. Conn closes it.
func (c *Conn) Client() *ssh.Client { return c.client }

// SFTP opens a session for files, which Close ends too. It gives up when ctx
// does or after Config.Timeout, and the connection is closed then: the host
// has stopped answering.
func (c *Conn) SFTP(ctx context.Context, opts ...sftp.ClientOption) (*sftp.Client, error) {
	if err := c.Ready(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, c.timeout, fmt.Errorf("no answer within %s", c.timeout))
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		c.lost(context.Cause(ctx))
		_ = c.client.Close()
	})
	s, err := sftp.NewClient(c.client, opts...)
	if !stop() {
		if err == nil {
			_ = s.Close()
		}
		return nil, fmt.Errorf("start SFTP on %s: %w", c.label, context.Cause(ctx))
	}
	if err != nil {
		return nil, fmt.Errorf("start SFTP on %s: %w", c.label, c.Check(err))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessions = append(c.sessions, s)
	return s, nil
}

// keepAlive asks the host for a sign of life every so often. Without that, a
// connection that died in silence would hold whatever uses it for as long as
// the system waits, which is many minutes. Any answer will do, also "unknown
// request".
func (c *Conn) keepAlive(every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-c.closing:
			return
		case <-tick.C:
		}
		if err := c.alive(every); err != nil {
			c.lost(fmt.Errorf("keepalive: %w", err))
			_ = c.client.Close() // ends what waits for an answer
			return
		}
	}
}

func (c *Conn) alive(limit time.Duration) error {
	replied := make(chan error, 1)
	go func() {
		_, _, err := c.client.SendRequest("keepalive@openssh.com", true, nil)
		replied <- err
	}()
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case err := <-replied:
		return err
	case <-t.C:
		return fmt.Errorf("no answer within %s", limit)
	case <-c.closing:
		return nil
	}
}

// lost keeps the first cause, which is the one worth reading. After Close
// there is none: that is not the connection failing.
func (c *Conn) lost(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.closing:
	default:
		if c.down == nil {
			c.down = cause
		}
	}
}

// Ready comes before everything that uses the connection: it is the error of
// ctx, or ErrDown with the cause, also after Close.
func (c *Conn) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.closing:
		return c.downErr(errClosed)
	default:
	}
	if c.down != nil {
		return c.downErr(c.down)
	}
	return nil
}

var errClosed = errors.New("it was closed")

func (c *Conn) downErr(cause error) error {
	return fmt.Errorf("%w: %s: %w", ErrDown, c.label, cause)
}

// Check comes after it: an error of the connection becomes ErrDown, now and for
// every later Ready. Any other, such as a file that is not there, is returned
// as it is. The end of a file, io.EOF, looks like the end of a connection, so
// it must not get here.
func (c *Conn) Check(err error) error {
	if errors.Is(err, ErrDown) || !Lost(err) {
		return err
	}
	c.lost(err)
	return c.downErr(err)
}

// Lost says whether err means that a connection is gone, rather than that
// something is wrong with one file or command. A time limit that ran out is
// not that: it may be the caller's own.
func Lost(err error) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	for _, e := range []error{sftp.ErrSSHFxConnectionLost, sftp.ErrSSHFxNoConnection, io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe, net.ErrClosed} {
		if errors.Is(err, e) {
			return true
		}
	}
	var st *sftp.StatusError
	if errors.As(err, &st) {
		return st.FxCode() == sftp.ErrSSHFxConnectionLost || st.FxCode() == sftp.ErrSSHFxNoConnection
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// closeGrace is how long Close waits for the host to end the file sessions.
// On a dead connection that never comes.
var closeGrace = 5 * time.Second

// Close ends the connection and everything on it.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		close(c.closing)
		sessions, down := c.sessions, c.down != nil
		c.mu.Unlock()
		ended := make(chan error, 1)
		go func() {
			var errs []error
			for _, s := range sessions {
				errs = append(errs, s.Close())
			}
			ended <- errors.Join(errs...)
		}()
		grace := time.NewTimer(closeGrace)
		defer grace.Stop()
		select {
		case c.closeErr = <-ended:
		case <-grace.C:
		}
		if err := c.client.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			c.closeErr = errors.Join(c.closeErr, err)
		}
		if down {
			c.closeErr = nil // that is known already
		}
		c.watching.Wait()
	})
	return c.closeErr
}
