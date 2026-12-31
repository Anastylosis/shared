package sshconn

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

var ctx = context.Background()

func itoa(n int) string { return strconv.Itoa(n) }

func dial(t *testing.T, cfg Config) *Conn {
	t.Helper()
	c, err := Dial(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func files(t *testing.T, c *Conn) *sftp.Client {
	t.Helper()
	s, err := c.SFTP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Every source of keys is tried, not only the first that has one, in an order
// that does not wear a server out.
func TestKeysOfEverySource(t *testing.T) {
	want, other, third := newKey(t), newKey(t), newKey(t)
	for name, tc := range map[string]struct {
		files map[string]crypto.PrivateKey // in ~/.ssh; "x!" has a passphrase
		agent []crypto.PrivateKey          // nil: none runs
		cfg   Config
		order []crypto.Signer // what the server is offered
		fails bool
	}{
		"a default key":                    {files: map[string]crypto.PrivateKey{"id_ed25519": want}, order: []crypto.Signer{want}},
		"an empty agent, a default key":    {files: map[string]crypto.PrivateKey{"id_rsa": want}, agent: []crypto.PrivateKey{}, order: []crypto.Signer{want}},
		"the agent, then default keys":     {files: map[string]crypto.PrivateKey{"id_ecdsa": other, "id_rsa": want}, agent: []crypto.PrivateKey{third}, order: []crypto.Signer{third, other, want}},
		"a key file, then the agent":       {files: map[string]crypto.PrivateKey{"nas": other}, agent: []crypto.PrivateKey{want}, cfg: Config{KeyFile: "~/.ssh/nas"}, order: []crypto.Signer{other, want}},
		"no default key beside a key file": {files: map[string]crypto.PrivateKey{"nas": other, "id_rsa": want}, cfg: Config{KeyFile: "~/.ssh/nas"}, order: []crypto.Signer{other}, fails: true},
		"a key in both places, once":       {files: map[string]crypto.PrivateKey{"id_ed25519": want}, agent: []crypto.PrivateKey{want}, order: []crypto.Signer{want}},
		"the agent's copy of a key file":   {files: map[string]crypto.PrivateKey{"nas!": want}, agent: []crypto.PrivateKey{other, third, want}, cfg: Config{KeyFile: "~/.ssh/nas"}, order: []crypto.Signer{want}},
		"the agent's copy of a default":    {files: map[string]crypto.PrivateKey{"id_rsa!": want}, agent: []crypto.PrivateKey{other, want}, order: []crypto.Signer{want}},
		"a passphrase":                     {files: map[string]crypto.PrivateKey{"nas!": want}, cfg: Config{KeyFile: "~/.ssh/nas", Passphrase: "secret"}, order: []crypto.Signer{want}},
		"a passphrase nobody needs":        {files: map[string]crypto.PrivateKey{"id_ed25519": want}, cfg: Config{Passphrase: "x"}, order: []crypto.Signer{want}},
		"a wrong passphrase, another key":  {files: map[string]crypto.PrivateKey{"id_ed25519!": other, "id_rsa": want}, cfg: Config{Passphrase: "x"}, order: []crypto.Signer{want}},
		"refused keys, then the password":  {files: map[string]crypto.PrivateKey{"id_rsa": other}, agent: []crypto.PrivateKey{third}, cfg: Config{Password: "pw"}, order: []crypto.Signer{third, other}},
	} {
		t.Run(name, func(t *testing.T) {
			dot := newHome(t)
			for f, k := range tc.files {
				f, encrypted := strings.CutSuffix(f, "!")
				writeKey(t, filepath.Join(dot, f), k, map[bool]string{true: "secret"}[encrypted])
			}
			if tc.agent != nil {
				runAgent(t, tc.agent...)
			}
			s := serve(t, &server{}, public(t, want))
			cfg := s.config(t, s.keys...)
			cfg.KeyFile, cfg.Passphrase, cfg.Password = tc.cfg.KeyFile, tc.cfg.Passphrase, tc.cfg.Password
			c, err := Dial(ctx, cfg)
			var le *LoginError
			if tc.fails && (!errors.As(err, &le) || !le.Refused) || !tc.fails && err != nil {
				t.Fatalf("%v", err)
			}
			if err == nil {
				_ = c.Close()
			}
			var order []ssh.PublicKey
			for _, k := range tc.order {
				order = append(order, public(t, k))
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if !slices.EqualFunc(slices.CompactFunc(s.offered, same), order, same) {
				t.Errorf("%d keys offered, want %d", len(s.offered), len(order))
			}
		})
	}
}

// Who has a key in the wrong place is told which.
func TestAKeyThatNeedsTheAgent(t *testing.T) {
	dot := newHome(t)
	want := newKey(t)
	s := serve(t, &server{}, public(t, want))
	usual := writeKey(t, filepath.Join(dot, "id_ed25519"), want, "secret")
	cfg := s.config(t, s.keys...)
	cfg.Password = ""
	fails := func(why string, refused bool) {
		t.Helper()
		for _, key := range []string{usual, ""} {
			cfg.KeyFile = key
			var le *LoginError
			if _, err := Dial(ctx, cfg); !errors.As(err, &le) || !slices.Equal(le.NeedAgent, []string{usual}) ||
				le.Refused != refused || errors.Is(err, ErrNoCredentials) == refused || !strings.Contains(err.Error(), usual) {
				t.Errorf("%s, key %q: %v", why, key, err)
			}
		}
	}
	fails("no agent", false)
	runAgent(t)
	fails("an empty agent", false)
	runAgent(t, newKey(t))
	fails("an agent with another key", true)
	runAgent(t, newKey(t), want)
	for _, key := range []string{usual, ""} {
		cfg.KeyFile = key
		_ = dial(t, cfg).Close()
	}
	// Any other key is just not known there.
	cfg.KeyFile = writeKey(t, filepath.Join(dot, "other"), newKey(t), "")
	runAgent(t)
	var le *LoginError
	if _, err := Dial(ctx, cfg); !errors.As(err, &le) || !le.Refused || le.NeedAgent != nil || le.Addr != s.addr() {
		t.Errorf("%v", err)
	}
}

// Old key files do not say which key they hold; the .pub beside them does.
func TestTheOldKeyFormat(t *testing.T) {
	dot := newHome(t)
	want := rsaKey(t)
	//nolint:staticcheck // that is the format ssh-keygen wrote for years
	block, err := x509.EncryptPEMBlock(rand.Reader, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(want.(*rsa.PrivateKey)), []byte("secret"), x509.PEMCipherAES128)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dot, "id_rsa")
	write(t, p, string(pem.EncodeToMemory(block)))
	runAgent(t, newKey(t), want)
	c, err := findCredentials(ctx, Config{Timeout: time.Minute})
	if err != nil || len(c.keys) != 2 || same(c.keys[0].PublicKey(), public(t, want)) || c.needAgent != nil {
		t.Fatalf("without a .pub: %+v %v", c, err)
	}
	c.close()
	write(t, p+".pub", string(ssh.MarshalAuthorizedKey(public(t, want))))
	if c, err = findCredentials(ctx, Config{Timeout: time.Minute}); err != nil || !same(c.keys[0].PublicKey(), public(t, want)) {
		t.Fatalf("%+v %v", c, err)
	}
	c.close()
	runAgent(t, newKey(t))
	if c, err = findCredentials(ctx, Config{Timeout: time.Minute}); err != nil || !slices.Equal(c.needAgent, []string{p}) {
		t.Fatalf("%+v %v", c, err)
	}
	c.close()
}

func TestNothingToLogInWith(t *testing.T) {
	dot := newHome(t)
	s := serve(t, &server{}, nil)
	cfg := s.config(t, s.keys...)
	cfg.Password = ""
	var le *LoginError
	if _, err := Dial(ctx, cfg); !errors.Is(err, ErrNoCredentials) || !errors.As(err, &le) || le.NeedAgent != nil {
		t.Errorf("%v", err)
	}
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(dot, "gone"))
	if _, err := Dial(ctx, cfg); !errors.Is(err, ErrNoCredentials) || !strings.Contains(err.Error(), "ssh-agent: ") {
		t.Errorf("a broken agent is not named: %v", err)
	}
	cfg.Password = "pw"
	_ = dial(t, cfg).Close()
	cfg.Password = "wrong"
	if _, err := Dial(ctx, cfg); !errors.As(err, &le) || !le.Refused {
		t.Errorf("%v", err)
	}

	for name, tc := range map[string]struct{ file, passphrase string }{
		"missing":          {filepath.Join(dot, "none"), ""},
		"no key":           {writeText(t, dot, "junk"), ""},
		"wrong passphrase": {writeKey(t, filepath.Join(dot, "nas"), newKey(t), "secret"), "x"},
	} {
		cfg := cfg
		cfg.KeyFile, cfg.Passphrase = tc.file, tc.passphrase
		var ke *KeyError
		if _, err := Dial(ctx, cfg); !errors.As(err, &ke) || ke.File != tc.file {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Dial(ctx, Config{Host: "nas.example"}); err == nil {
		t.Error("no user")
	}
}

func writeText(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	write(t, p, "nothing\n")
	return p
}

// An agent that takes the connection and then says nothing keeps neither the
// login nor a connection.
func TestASilentAgent(t *testing.T) {
	newHome(t)
	l := listenUnix(t)
	ended := make(chan struct{})
	go func() {
		if c, err := l.Accept(); err == nil {
			_, _ = io.Copy(io.Discard, c)
		}
		close(ended)
	}()
	if keys, conn, err := agentKeys(ctx, 20*time.Millisecond); err == nil || conn != nil || keys != nil {
		t.Errorf("%v", err)
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Error("its connection stays open")
	}
}

// The agent waits for a person who is not there.
func TestAnAgentThatNeverSigns(t *testing.T) {
	newHome(t)
	want := newKey(t)
	a := asking{asked: make(chan struct{}, 9), agreed: make(chan struct{})}
	defer close(a.agreed)
	runAgentWith(t, func(ring agent.Agent) agent.Agent { return asking{ring, a.asked, a.agreed} }, want)
	s := serve(t, &server{}, public(t, want))
	cfg := s.config(t, s.keys...)
	cfg.Password, cfg.Timeout = "", 100*time.Millisecond
	var le *LoginError
	if _, err := Dial(ctx, cfg); !errors.As(err, &le) || le.Refused {
		t.Errorf("%v", err)
	}
	<-a.asked
	cfg.Timeout = time.Hour
	brief, cancel := context.WithCancel(ctx)
	go func() { <-a.asked; cancel() }()
	if _, err := Dial(brief, cfg); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	if _, err := Dial(brief, cfg); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

// A wrong passphrase for a key nobody named is told, or the agent has the key.
func TestAWrongPassphrase(t *testing.T) {
	dot := newHome(t)
	want := newKey(t)
	p := writeKey(t, filepath.Join(dot, "id_ed25519"), want, "secret")
	var le *LoginError
	if _, err := findCredentials(ctx, Config{Passphrase: "x", Timeout: time.Minute}); !errors.As(err, &le) || !slices.Equal(le.NeedAgent, []string{p}) {
		t.Errorf("%v", err)
	}
	runAgent(t, newKey(t), want)
	c, err := findCredentials(ctx, Config{Passphrase: "x", Timeout: time.Minute})
	if err != nil || !same(c.keys[0].PublicKey(), public(t, want)) || c.needAgent != nil {
		t.Fatalf("%+v %v", c, err)
	}
	c.close()
}

// sshd counts the keys it is offered.
func TestTooManyKeys(t *testing.T) {
	dot := newHome(t)
	p := writeKey(t, filepath.Join(dot, "id_ed25519"), newKey(t), "secret")
	runAgent(t, newKey(t), newKey(t), newKey(t), newKey(t))
	s := serveWith(t, &server{}, &ssh.ServerConfig{MaxAuthTries: 2, PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return nil, errors.New("no")
	}})
	cfg := s.config(t, s.keys...)
	cfg.Password = ""
	var le *LoginError
	if _, err := Dial(ctx, cfg); !errors.As(err, &le) || !le.Refused || !slices.Equal(le.NeedAgent, []string{p}) {
		t.Errorf("%v", err)
	}
}

// A host that asks its own questions gets the password only for a hidden one.
func TestQuestions(t *testing.T) {
	newHome(t)
	var got []string
	s := serveWith(t, &server{}, &ssh.ServerConfig{
		KeyboardInteractiveCallback: func(_ ssh.ConnMetadata, ask ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			var err error
			got, err = ask("", "", []string{"Name in the open: ", "Password: "}, []bool{true, false})
			return nil, err
		},
	})
	_ = dial(t, s.config(t, s.keys...)).Close()
	if !slices.Equal(got, []string{"", "pw"}) {
		t.Errorf("%q", got)
	}
}

func TestHostKeys(t *testing.T) {
	newHome(t)
	ed, ec, rs := newKey(t), ecdsaKey(t), rsaKey(t)
	s := serve(t, &server{keys: []crypto.Signer{ec, rs, ed}}, nil)
	// Whichever type is on record, it is the one that is asked for.
	for _, k := range []crypto.Signer{ed, ec, rs} {
		for _, acceptNew := range []bool{false, true} {
			cfg := s.config(t, k)
			cfg.AcceptNewHostKey = acceptNew
			before := read(t, cfg.KnownHostsFile)
			_ = dial(t, cfg).Close()
			if read(t, cfg.KnownHostsFile) != before {
				t.Error("known_hosts was written for a host in it")
			}
		}
	}
	var hk *HostKeyError
	cfg := s.config(t)
	if _, err := Dial(ctx, cfg); !errors.As(err, &hk) || hk.Changed || hk.File != cfg.KnownHostsFile {
		t.Errorf("an unknown host: %v", err)
	}
	cfg.AcceptNewHostKey = true
	_ = dial(t, cfg).Close()
	cfg.AcceptNewHostKey = false
	_ = dial(t, cfg).Close()

	// No option takes a key that has changed, of the same type or another.
	for _, k := range []crypto.Signer{newKey(t), ecdsaKey(t)} {
		one := serve(t, &server{keys: []crypto.Signer{ed}}, nil)
		cfg = one.config(t, k)
		cfg.AcceptNewHostKey = true
		before := read(t, cfg.KnownHostsFile)
		if _, err := Dial(ctx, cfg); !errors.As(err, &hk) || !hk.Changed || read(t, cfg.KnownHostsFile) != before {
			t.Errorf("a changed key: %v", err)
		}
	}
	cfg = s.config(t)
	cfg.AcceptNewHostKey = true
	for _, k := range []crypto.Signer{ed, ec, rs} {
		write(t, cfg.KnownHostsFile, read(t, cfg.KnownHostsFile)+"@revoked * "+string(ssh.MarshalAuthorizedKey(public(t, k))))
	}
	if _, err := Dial(ctx, cfg); !errors.As(err, &hk) || !hk.Revoked || hk.Changed || !strings.Contains(err.Error(), "revoked") {
		t.Errorf("a revoked key: %v", err)
	}
	cfg = serve(t, &server{keys: []crypto.Signer{ed}}, nil).config(t, newKey(t))
	if _, err := Dial(ctx, cfg); !errors.As(err, &hk) || !hk.Changed {
		t.Errorf("a changed key: %v", err)
	}

	cfg = s.config(t)
	cfg.KnownHostsFile = filepath.Join(t.TempDir(), "new", "known_hosts")
	if _, err := Dial(ctx, cfg); !errors.Is(err, ErrNoKnownHosts) || !strings.Contains(err.Error(), cfg.KnownHostsFile) {
		t.Errorf("no known_hosts: %v", err)
	}
	cfg.AcceptNewHostKey = true
	_ = dial(t, cfg).Close()
	if !strings.Contains(read(t, cfg.KnownHostsFile), "127.0.0.1") {
		t.Error("the new host is not on record")
	}
	write(t, cfg.KnownHostsFile, "not a known_hosts line\n")
	if _, err := Dial(ctx, cfg); err == nil || !strings.Contains(err.Error(), "known_hosts") {
		t.Errorf("a broken known_hosts: %v", err)
	}
}

// Somebody else gets to know the host first, by the same key or another one.
func TestTwoFirstContacts(t *testing.T) {
	cfg := Config{KnownHostsFile: filepath.Join(t.TempDir(), "known_hosts"), AcceptNewHostKey: true}
	var both []*hostKeys
	for range 3 {
		h, err := openKnownHosts(cfg)
		if err != nil {
			t.Fatal(err)
		}
		both = append(both, h)
	}
	k, at := public(t, newKey(t)), &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 22}
	for _, h := range both[:2] {
		if err := h.check("nas.example:22", at, k); err != nil {
			t.Fatal(err)
		}
	}
	var hk *HostKeyError
	if err := both[2].check("nas.example:22", at, public(t, newKey(t))); !errors.As(err, &hk) || !hk.Changed {
		t.Errorf("another key: %v", err)
	}
	if n := strings.Count(read(t, cfg.KnownHostsFile), "\n"); n != 1 {
		t.Errorf("%d lines", n)
	}
}

func TestAKnownHostsNobodyCanWrite(t *testing.T) {
	newHome(t)
	s := serve(t, &server{}, nil)
	cfg := s.config(t)
	cfg.AcceptNewHostKey = true
	if err := os.Chmod(cfg.KnownHostsFile, 0o400); err != nil {
		t.Fatal(err)
	}
	if f, err := os.OpenFile(cfg.KnownHostsFile, os.O_WRONLY, 0); err == nil {
		_ = f.Close()
		t.Skip("this user may write everything")
	}
	if _, err := Dial(ctx, cfg); err == nil || !strings.Contains(err.Error(), "record the key") {
		t.Errorf("%v", err)
	}
}

func TestTheDefaultKnownHosts(t *testing.T) {
	dot := newHome(t)
	s := serve(t, &server{}, nil)
	cfg := s.config(t)
	cfg.KnownHostsFile, cfg.AcceptNewHostKey = "", true
	_ = dial(t, cfg).Close()
	if !strings.Contains(read(t, filepath.Join(dot, "known_hosts")), "127.0.0.1") {
		t.Error("the new host is not in ~/.ssh/known_hosts")
	}
}

// An editor may leave the last line without its end.
func TestAnUnfinishedKnownHosts(t *testing.T) {
	newHome(t)
	s := serve(t, &server{}, nil)
	cfg := s.config(t)
	old := knownhosts.Line([]string{"other.example"}, public(t, newKey(t)))
	write(t, cfg.KnownHostsFile, old)
	cfg.AcceptNewHostKey = true
	_ = dial(t, cfg).Close()
	lines := strings.Split(read(t, cfg.KnownHostsFile), "\n")
	if len(lines) != 3 || lines[0] != old || lines[2] != "" {
		t.Errorf("%q", lines)
	}
	cfg.AcceptNewHostKey = false
	_ = dial(t, cfg).Close()
}

func TestAlgorithms(t *testing.T) {
	ed, ec, rs := public(t, newKey(t)), public(t, ecdsaKey(t)), public(t, rsaKey(t))
	line := func(host string, k ssh.PublicKey) string { return knownhosts.Line([]string{host}, k) }
	for name, tc := range map[string]struct {
		lines []string
		want  []string
	}{
		"unknown":      {nil, nil},
		"ed25519":      {[]string{line("nas.example", ed)}, []string{ssh.KeyAlgoED25519}},
		"two":          {[]string{line("nas.example", ec), line("nas.example", ed)}, []string{ssh.KeyAlgoECDSA256, ssh.KeyAlgoED25519}},
		"rsa":          {[]string{line("nas.example", rs)}, []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}},
		"another host": {[]string{line("other.example", ed)}, nil},
		"an authority": {[]string{"@cert-authority nas.example " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ed)))}, nil},
	} {
		kh := filepath.Join(t.TempDir(), "known_hosts")
		write(t, kh, strings.Join(tc.lines, "\n")+"\n")
		h, err := openKnownHosts(Config{KnownHostsFile: kh})
		if err != nil {
			t.Fatal(err)
		}
		if got := h.algorithms("nas.example:22", &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 22}); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if algorithmsFor("none") != nil {
		t.Error("an algorithm nobody has")
	}
}

// A host that takes the connection and then says nothing.
func TestASilentHost(t *testing.T) {
	newHome(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{port: l.Addr().(*net.TCPAddr).Port}
	cfg := s.config(t)
	cfg.Timeout = 100 * time.Millisecond
	var le *LoginError
	if _, err := Dial(ctx, cfg); !errors.As(err, &le) || le.Refused || !strings.Contains(err.Error(), "handshake") {
		t.Errorf("%v", err)
	}
	cfg.Timeout = time.Hour
	brief, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := Dial(brief, cfg); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
	_ = l.Close()
	var ne net.Error
	if _, err := Dial(ctx, cfg); !errors.As(err, &ne) || !strings.Contains(err.Error(), "connect to") {
		t.Errorf("nothing listens: %v", err)
	}
}

func TestSFTP(t *testing.T) {
	newHome(t)
	s := serve(t, &server{}, nil)
	cfg := s.config(t, s.keys...)
	cfg.Timeout = 300 * time.Millisecond
	c := dial(t, cfg)
	f := files(t, c)
	time.Sleep(2 * cfg.Timeout) // the limit is not one for the connection
	if _, err := f.ReadDir("/"); err != nil {
		t.Fatal(err)
	}
	if c.String() != "me@"+s.addr() {
		t.Error(c)
	}
	if _, err := f.Stat("/none"); errors.Is(c.Check(err), ErrDown) || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%v", err)
	}
	if err := c.Ready(ctx); err != nil {
		t.Errorf("a missing file took the connection down: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}

	bare := serve(t, &server{noSFTP: true}, nil)
	c = dial(t, bare.config(t, bare.keys...))
	if _, err := c.SFTP(ctx); err == nil || errors.Is(err, ErrDown) {
		t.Errorf("no SFTP there: %v", err)
	}

	// The program for files ends at once: that is not the connection.
	ends := serve(t, &server{endsSFTP: true}, nil)
	c = dial(t, ends.config(t, ends.keys...))
	_, err := c.SFTP(ctx)
	if err == nil || errors.Is(err, ErrDown) || c.Check(err) != err || c.Ready(ctx) != nil { //nolint:errorlint // the very same
		t.Errorf("%v, then %v", err, c.Ready(ctx))
	}

	mute := serve(t, &server{silent: true}, nil)
	cfg = mute.config(t, mute.keys...)
	cfg.Timeout = 500 * time.Millisecond
	c = dial(t, cfg)
	if _, err := c.SFTP(ctx); err == nil || !strings.Contains(err.Error(), "no answer within") {
		t.Errorf("SFTP without an answer: %v", err)
	}
	if err := c.Ready(ctx); !errors.Is(err, ErrDown) {
		t.Errorf("%v", err)
	}
	for len(mute.asked) > 0 {
		<-mute.asked
	}
	cfg.Timeout = time.Hour
	brief, cancel := context.WithCancel(ctx)
	c = dial(t, cfg)
	go func() { <-mute.asked; cancel() }()
	for range 2 {
		if _, err := c.SFTP(brief); !errors.Is(err, context.Canceled) {
			t.Errorf("%v", err)
		}
	}
	// Whoever comes later did not cancel anything.
	if err := c.Ready(ctx); !errors.Is(err, ErrDown) || errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for start := time.Now(); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("never: %s", what)
		}
	}
}

// The connection drops, or the host falls silent: every use after that says so.
func TestDown(t *testing.T) {
	newHome(t)
	for name, tc := range map[string]struct {
		breaks func(*server)
		cause  string
	}{
		"it drops":    {func(s *server) { _ = s.conn.Load().Close() }, "the connection ended"},
		"it is quiet": {func(s *server) { s.mute.Store(true) }, "keepalive: no answer"},
	} {
		s := serve(t, &server{}, nil)
		cfg := s.config(t, s.keys...)
		cfg.KeepAlive = 40 * time.Millisecond
		c := dial(t, cfg)
		f := files(t, c)
		eventually(t, "two signs of life", func() bool { return s.keepalives.Load() >= 2 })
		if _, err := f.ReadDir("/"); err != nil {
			t.Fatalf("%s: before that: %v", name, err)
		}
		tc.breaks(s)
		eventually(t, "down", func() bool { return c.Ready(ctx) != nil })
		if err := c.Ready(ctx); !errors.Is(err, ErrDown) || !strings.Contains(err.Error(), tc.cause) {
			t.Errorf("%s: %v", name, err)
		}
		_, err := f.ReadDir("/")
		if got := c.Check(err); !errors.Is(got, ErrDown) {
			t.Errorf("%s: %v", name, got)
		}
		if _, err := c.SFTP(ctx); !errors.Is(err, ErrDown) {
			t.Errorf("%s: %v", name, err)
		}
		if err := c.Close(); err != nil {
			t.Errorf("%s: closing it: %v", name, err)
		}
	}
}

// A command that ends without a status died with the connection, or did not.
func TestACommandWithoutAnEnd(t *testing.T) {
	newHome(t)
	s := serve(t, &server{}, nil)
	c := dial(t, s.config(t, s.keys...))
	missing := fmt.Errorf("wait: %w", &ssh.ExitMissingError{})
	if err := c.Check(missing); errors.Is(err, ErrDown) || c.Ready(ctx) != nil {
		t.Errorf("%v", err)
	}
	_ = s.conn.Load().Close()
	if err := c.Check(missing); !errors.Is(err, ErrDown) {
		t.Errorf("%v", err)
	}
}

// Closing is not the connection failing, and it does not wait for a host that
// is gone.
func TestClose(t *testing.T) {
	newHome(t)
	defer func(d time.Duration) { closeGrace = d }(closeGrace)
	closeGrace = 50 * time.Millisecond
	s := serve(t, &server{}, nil)
	c := dial(t, s.config(t, s.keys...))
	files(t, c)
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	if c.down != nil {
		t.Errorf("closed, so down: %v", c.down)
	}
	if err := c.Ready(ctx); !errors.Is(err, ErrDown) {
		t.Errorf("ready after Close: %v", err)
	}

	s = serve(t, &server{staysOpen: true}, nil)
	c = dial(t, s.config(t, s.keys...))
	files(t, c)
	start := time.Now()
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	if d := time.Since(start); d < closeGrace || d > 5*time.Second {
		t.Errorf("a host that does not end the session: %s", d)
	}
}

func TestLost(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"nil":                 {nil, false},
		"connection lost":     {sftp.ErrSSHFxConnectionLost, true},
		"status":              {&sftp.StatusError{Code: 7}, true},
		"EOF":                 {io.EOF, true},
		"unexpected EOF":      {fmt.Errorf("read: %w", io.ErrUnexpectedEOF), true},
		"closed pipe":         {io.ErrClosedPipe, true},
		"closed":              {net.ErrClosed, true},
		"reset":               {&net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, true},
		"permission":          {sftp.ErrSSHFxPermissionDenied, false},
		"no such file":        {os.ErrNotExist, false},
		"failure":             {&sftp.StatusError{Code: 4}, false},
		"a caller's limit":    {fmt.Errorf("copy: %w", context.DeadlineExceeded), false},
		"a caller that stops": {context.Canceled, false},
		"a full disk":         {&os.PathError{Op: "write", Err: syscall.ENOSPC}, false},
		"a file for a folder": {&os.PathError{Op: "mkdir", Err: syscall.ENOTDIR}, false},
		"a command":           {&ssh.ExitError{}, false},
		"anything else":       {errors.New("boom"), false},
	} {
		if got := Lost(tc.err); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestExpandHome(t *testing.T) {
	home := filepath.Dir(newHome(t))
	for in, want := range map[string]string{
		"": "", "~": home, "~/.ssh/id": filepath.Join(home, ".ssh", "id"), "/x/~": "/x/~", "~other/id": "~other/id",
	} {
		if got := expandHome(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if runtime.GOOS != "windows" {
		t.Setenv("HOME", "")
		if got := expandHome("~/x"); got != "~/x" {
			t.Errorf("no home: %q", got)
		}
	}
}
