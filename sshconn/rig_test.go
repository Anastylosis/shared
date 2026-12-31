package sshconn

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func ecdsaKey(t *testing.T) crypto.Signer {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func rsaKey(t *testing.T) crypto.Signer {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func public(t *testing.T, k crypto.Signer) ssh.PublicKey {
	t.Helper()
	p, err := ssh.NewPublicKey(k.Public())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func writeKey(t *testing.T, p string, k crypto.PrivateKey, passphrase string) string {
	t.Helper()
	var block *pem.Block
	var err error
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(k, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(k, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	write(t, p, string(pem.EncodeToMemory(block)))
	return p
}

func write(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newHome is a home folder without keys, agent or known_hosts, away from the
// person's own. dot is its ~/.ssh.
func newHome(t *testing.T) (dot string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	return filepath.Join(home, ".ssh")
}

func listenUnix(t *testing.T) net.Listener {
	t.Helper()
	dir, err := os.MkdirTemp("", "ag") // t.TempDir can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(dir, "s"))
	return l
}

func runAgent(t *testing.T, keys ...crypto.PrivateKey) {
	t.Helper()
	runAgentWith(t, func(a agent.Agent) agent.Agent { return a }, keys...)
}

func runAgentWith(t *testing.T, change func(agent.Agent) agent.Agent, keys ...crypto.PrivateKey) {
	t.Helper()
	ring := agent.NewKeyring()
	for _, k := range keys {
		if err := ring.Add(agent.AddedKey{PrivateKey: k}); err != nil {
			t.Fatal(err)
		}
	}
	l := listenUnix(t)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(change(ring), c); _ = c.Close() }()
		}
	}()
}

// server is an SSH server on loopback that serves files from memory.
type server struct {
	port int
	keys []crypto.Signer // the host's

	mu      sync.Mutex
	offered []ssh.PublicKey

	keepalives atomic.Int32
	mute       atomic.Bool // takes keepalives without an answer
	noSFTP     bool
	endsSFTP   bool          // takes the request, and ends the session at once
	staysOpen  bool          // the session does, after the app ended it
	silent     bool          // never answers a request for SFTP
	asked      chan struct{} // hears of each
	conn       atomic.Pointer[ssh.ServerConn]
}

// serve takes only the key want, and the password "pw".
func serve(t *testing.T, s *server, want ssh.PublicKey) *server {
	t.Helper()
	cfg := &ssh.ServerConfig{
		MaxAuthTries: 20,
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.offered = append(s.offered, k)
			if want != nil && bytes.Equal(k.Marshal(), want.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if string(pw) != "pw" {
				return nil, errors.New("wrong password")
			}
			return nil, nil
		},
	}
	return serveWith(t, s, cfg)
}

func serveWith(t *testing.T, s *server, cfg *ssh.ServerConfig) *server {
	t.Helper()
	if s.keys == nil {
		s.keys = []crypto.Signer{newKey(t)}
	}
	s.asked = make(chan struct{}, 9)
	for _, k := range s.keys {
		signer, err := ssh.NewSignerFromSigner(k)
		if err != nil {
			t.Fatal(err)
		}
		cfg.AddHostKey(signer)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s.port = l.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			raw, err := l.Accept()
			if err != nil {
				return
			}
			go s.handle(raw, cfg)
		}
	}()
	return s
}

func (s *server) handle(raw net.Conn, cfg *ssh.ServerConfig) {
	defer func() { _ = raw.Close() }()
	conn, chans, reqs, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	s.conn.Store(conn)
	go func() {
		for req := range reqs {
			if req.Type == "keepalive@openssh.com" {
				s.keepalives.Add(1)
				if s.mute.Load() {
					continue
				}
			}
			_ = req.Reply(false, nil)
		}
	}()
	for nc := range chans {
		ch, chReqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for req := range chReqs {
				if s.silent {
					s.asked <- struct{}{}
					continue
				}
				ok := req.Type == "subsystem" && strings.HasSuffix(string(req.Payload), "sftp") && !s.noSFTP
				_ = req.Reply(ok, nil)
				if ok && s.endsSFTP {
					_ = ch.Close()
				} else if ok {
					go func() {
						_ = sftp.NewRequestServer(ch, sftp.InMemHandler()).Serve()
						if !s.staysOpen {
							_ = ch.Close() // as sshd does
						}
					}()
				}
			}
		}()
	}
}

func (s *server) addr() string { return net.JoinHostPort("127.0.0.1", itoa(s.port)) }

// config reaches the server with the password, with known in known_hosts.
func (s *server) config(t *testing.T, known ...crypto.Signer) Config {
	t.Helper()
	var lines []string
	for _, k := range known {
		lines = append(lines, knownhosts.Line([]string{s.addr()}, public(t, k))+"\n")
	}
	kh := filepath.Join(t.TempDir(), "known_hosts")
	write(t, kh, strings.Join(lines, ""))
	return Config{Host: "127.0.0.1", Port: s.port, User: "me", Password: "pw", KnownHostsFile: kh, Timeout: 10 * time.Second}
}

// asking is an agent that waits for a person before it signs.
type asking struct {
	agent.Agent
	asked  chan struct{}
	agreed chan struct{}
}

func (a asking) Sign(k ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	a.asked <- struct{}{}
	<-a.agreed
	return a.Agent.Sign(k, data)
}

func (a asking) SignWithFlags(k ssh.PublicKey, data []byte, _ agent.SignatureFlags) (*ssh.Signature, error) {
	return a.Sign(k, data)
}
