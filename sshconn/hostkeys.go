package sshconn

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// ErrNoKnownHosts means that the known_hosts file is not there.
var ErrNoKnownHosts = errors.New("there is no known_hosts file")

// HostKeyError means that the host did not prove who it is.
type HostKeyError struct {
	Addr, File string
	// Changed says that the host is known, by another key. That is what
	// somebody in between looks like, so no option accepts it.
	Changed bool
	// Revoked says that known_hosts forbids the key. No option accepts it either.
	Revoked bool
	Err     error
}

func (e *HostKeyError) Error() string {
	if e.Revoked {
		return fmt.Sprintf("the key of %s is revoked in %s", e.Addr, e.File)
	}
	if e.Changed {
		return fmt.Sprintf("the key of %s is not the one in %s: it was set up anew, or something else answers in its place", e.Addr, e.File)
	}
	return fmt.Sprintf("%s is not in %s: %v", e.Addr, e.File, e.Err)
}
func (e *HostKeyError) Unwrap() error { return e.Err }

// hostKeys checks a host against known_hosts.
type hostKeys struct {
	file      string
	strict    ssh.HostKeyCallback // answers from the file alone
	acceptNew bool
}

func openKnownHosts(cfg Config) (*hostKeys, error) {
	p := expandHome(cfg.KnownHostsFile)
	if p == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("known_hosts: %w", err)
		}
		p = filepath.Join(home, ".ssh", "known_hosts")
	}
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		if !cfg.AcceptNewHostKey {
			return nil, fmt.Errorf("%w: %s", ErrNoKnownHosts, p)
		}
		// What cannot be written here fails again once there is a key to keep.
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_ = f.Close()
		}
	}
	strict, err := knownhosts.New(p)
	if err != nil {
		return nil, fmt.Errorf("known_hosts: %w", err)
	}
	return &hostKeys{file: p, strict: strict, acceptNew: cfg.AcceptNewHostKey}, nil
}

func (h *hostKeys) check(addr string, remote net.Addr, key ssh.PublicKey) error {
	err := h.verdict(h.strict, addr, remote, key)
	var hk *HostKeyError
	if h.acceptNew && errors.As(err, &hk) && !hk.Changed && !hk.Revoked {
		return h.remember(addr, remote, key)
	}
	return err
}

func (h *hostKeys) verdict(strict ssh.HostKeyCallback, addr string, remote net.Addr, key ssh.PublicKey) error {
	err := strict(addr, remote, key)
	if err == nil {
		return nil
	}
	var ke *knownhosts.KeyError
	var revoked *knownhosts.RevokedError
	switch {
	case errors.As(err, &revoked):
		return &HostKeyError{Addr: addr, File: h.file, Revoked: true, Err: err}
	case errors.As(err, &ke):
		return &HostKeyError{Addr: addr, File: h.file, Changed: len(ke.Want) > 0, Err: err}
	}
	return fmt.Errorf("check the key of %s: %w", addr, err)
}

// recording keeps two connections of this process from writing at once.
var recording sync.Mutex

// remember writes down a host that is new, unless somebody else did since the
// file was read. Then that one counts.
func (h *hostKeys) remember(addr string, remote net.Addr, key ssh.PublicKey) error {
	recording.Lock()
	defer recording.Unlock()
	strict, err := knownhosts.New(h.file)
	if err == nil {
		err = h.verdict(strict, addr, remote, key)
		var hk *HostKeyError
		if err == nil || errors.As(err, &hk) && (hk.Changed || hk.Revoked) {
			return err
		}
	}
	if err := appendLine(h.file, knownhosts.Line([]string{addr}, key)); err != nil {
		return fmt.Errorf("record the key of %s: %w", addr, err)
	}
	return nil
}

func appendLine(file, line string) (err error) {
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	line += "\n"
	// A last line without its end would swallow this one, and break both.
	if size, err := f.Seek(0, io.SeekEnd); err == nil && size > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, size-1); err == nil && last[0] != '\n' {
			line = "\n" + line
		}
	}
	_, err = f.WriteString(line)
	return err
}

// algorithms are the ones to ask the host for: those of the keys known_hosts
// has for it, or nil if it has none.
//
// A host with several keys shows the first type the client lists. x/crypto
// lists ecdsa and rsa before ed25519, of which OpenSSH keeps the line, so a
// host that is known perfectly well would seem to have changed its key. What
// is known comes from asking about a key nobody has: that way known_hosts'
// own rules for names, patterns and ports stay in one place.
func (h *hostKeys) algorithms(addr string, remote net.Addr) []string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil
	}
	probe, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil
	}
	var ke *knownhosts.KeyError
	if !errors.As(h.strict(addr, remote, probe), &ke) {
		return nil
	}
	var out []string
	for _, known := range ke.Want {
		if isAuthority(known.Filename, known.Line) {
			// The authority's key says nothing about the type of the host's.
			return nil
		}
		for _, a := range algorithmsFor(known.Key.Type()) {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// algorithmsFor is how a host can sign with a key of that type. Only for RSA
// do the names differ.
func algorithmsFor(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	if slices.Contains(ssh.SupportedAlgorithms().HostKeys, keyType) ||
		slices.Contains(ssh.InsecureAlgorithms().HostKeys, keyType) {
		return []string{keyType}
	}
	return nil
}

// isAuthority says whether line n of a known_hosts file, counted from 1, is a
// @cert-authority one, which knownhosts does not tell.
func isAuthority(file string, n int) bool {
	buf, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	lines := strings.Split(string(buf), "\n")
	return n >= 1 && n <= len(lines) && strings.HasPrefix(strings.TrimSpace(lines[n-1]), "@cert-authority")
}
