package sshconn

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// ErrNoCredentials means that there is nothing to log in with: no key that can
// be used and no password. It comes in a *LoginError.
var ErrNoCredentials = errors.New("no SSH key that can be used, and no password")

// KeyError is a Config.KeyFile that cannot be used.
type KeyError struct {
	File string
	Err  error
}

func (e *KeyError) Error() string { return fmt.Sprintf("SSH key %s: %v", e.File, e.Err) }
func (e *KeyError) Unwrap() error { return e.Err }

// credentials are what a login offers, in order.
type credentials struct {
	keys []ssh.Signer
	// needAgent are key files with a passphrase nobody gave, which the agent
	// does not hold.
	needAgent []string
	// agent is what its keys sign through, nil without one.
	agent net.Conn
}

func (c *credentials) until(t time.Time) {
	if c.agent != nil {
		_ = c.agent.SetDeadline(t)
	}
}

func (c *credentials) close() {
	if c.agent != nil {
		_ = c.agent.Close()
	}
}

// add leaves out a key that is there already: a server gives up after a few.
func (c *credentials) add(keys ...ssh.Signer) {
	for _, k := range keys {
		if !slices.ContainsFunc(c.keys, func(have ssh.Signer) bool { return same(have.PublicKey(), k.PublicKey()) }) {
			c.keys = append(c.keys, k)
		}
	}
}

func same(a, b ssh.PublicKey) bool { return bytes.Equal(a.Marshal(), b.Marshal()) }

// usual are the keys ssh itself looks for in ~/.ssh.
var usual = []string{"id_ed25519", "id_ecdsa", "id_rsa"}

func findCredentials(ctx context.Context, cfg Config) (*credentials, error) {
	held, conn, agentErr := agentKeys(ctx, cfg.Timeout)
	if err := ctx.Err(); err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, err
	}
	c := &credentials{agent: conn}
	files, named := []string{expandHome(cfg.KeyFile)}, cfg.KeyFile != ""
	if !named {
		files = nil
		if home, err := os.UserHomeDir(); err == nil {
			for _, name := range usual {
				files = append(files, filepath.Join(home, ".ssh", name))
			}
		}
	}
	var fromFiles, wanted []ssh.Signer
	for _, p := range files {
		signer, pub, err := readKey(p, cfg.Passphrase)
		switch {
		case err != nil && named:
			c.close()
			return nil, &KeyError{p, err}
		case err != nil && !errors.Is(err, x509.IncorrectPasswordError):
		case signer != nil:
			fromFiles = append(fromFiles, signer)
		default: // the agent has to have it
			i := slices.IndexFunc(held, func(k ssh.Signer) bool { return pub != nil && same(k.PublicKey(), pub) })
			if i >= 0 {
				wanted = append(wanted, held[i])
			} else if pub != nil || len(held) == 0 {
				c.needAgent = append(c.needAgent, p)
			}
		}
	}
	if named {
		c.add(fromFiles...)
	}
	c.add(wanted...)
	c.add(held...)
	c.add(fromFiles...)
	if len(c.keys) == 0 && cfg.Password == "" {
		c.close()
		err := ErrNoCredentials
		if agentErr != nil {
			err = fmt.Errorf("%w (%w)", err, agentErr)
		}
		return nil, &LoginError{NeedAgent: c.needAgent, Err: err}
	}
	return c, nil
}

// readKey is the key in a file. One with a passphrase that was not given, or
// wrong, has no signer, and its public half if the file or the .pub beside it tells.
func readKey(p, passphrase string) (ssh.Signer, ssh.PublicKey, error) {
	buf, err := os.ReadFile(p)
	if err != nil {
		return nil, nil, err
	}
	signer, err := ssh.ParsePrivateKey(buf)
	var encrypted *ssh.PassphraseMissingError
	if !errors.As(err, &encrypted) {
		return signer, nil, err
	}
	err = nil
	if passphrase != "" {
		if signer, err = ssh.ParsePrivateKeyWithPassphrase(buf, []byte(passphrase)); err == nil {
			return signer, nil, nil
		}
	}
	if encrypted.PublicKey != nil {
		return nil, encrypted.PublicKey, err
	}
	if buf, e := os.ReadFile(p + ".pub"); e == nil {
		if pub, _, _, _, e := ssh.ParseAuthorizedKey(buf); e == nil {
			return nil, pub, err
		}
	}
	return nil, nil, err
}

// agentKeys are the keys of the running ssh-agent. One that does not answer
// within limit is given up. Whoever signs with them sets a new limit.
func agentKeys(ctx context.Context, limit time.Duration) ([]ssh.Signer, net.Conn, error) {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil, nil, nil
	}
	d := net.Dialer{Timeout: limit}
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, nil, fmt.Errorf("ssh-agent: %w", err)
	}
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	keys, err := func() ([]ssh.Signer, error) {
		if err := conn.SetDeadline(time.Now().Add(limit)); err != nil {
			return nil, err
		}
		return agent.NewClient(conn).Signers()
	}()
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("ssh-agent: %w", err)
	}
	return keys, conn, nil
}

// methods are the ways to log in. All keys go into one: x/crypto uses only the
// first method of each kind.
func (c *credentials) methods(password string) []ssh.AuthMethod {
	var m []ssh.AuthMethod
	if len(c.keys) > 0 {
		m = append(m, ssh.PublicKeys(c.keys...))
	}
	if password != "" {
		m = append(m, ssh.Password(password), ssh.KeyboardInteractive(
			func(_, _ string, questions []string, echo []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					// What is typed in the open is not the password.
					if !echo[i] {
						answers[i] = password
					}
				}
				return answers, nil
			}))
	}
	return m
}

// expandHome is p with a leading ~ replaced by the home folder.
func expandHome(p string) string {
	rest, ok := strings.CutPrefix(p, "~")
	if !ok || rest != "" && rest[0] != '/' && (runtime.GOOS != "windows" || rest[0] != '\\') {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, rest)
}
