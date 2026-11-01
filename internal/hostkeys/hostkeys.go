// Package hostkeys verifies SSH server keys against an OpenSSH known_hosts
// file. Unknown hosts are trusted on first use (TOFU) and appended to the file;
// a key that changes afterwards is rejected.
package hostkeys

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/crypto/ssh"
	sshknownhosts "golang.org/x/crypto/ssh/knownhosts"
)

// Verifier is a concurrency-safe SSH host-key callback backed by path.
type Verifier struct {
	path string
	mu   sync.Mutex
}

// New returns a verifier backed by an OpenSSH known_hosts file. The file and
// its parent directory are created lazily on the first connection.
func New(path string) *Verifier { return &Verifier{path: path} }

// Callback implements ssh.HostKeyCallback. A previously unseen host is added
// to known_hosts, matching OpenSSH's StrictHostKeyChecking=accept-new behavior.
// Revoked keys, malformed files and changed keys are always rejected.
func (v *Verifier) Callback(hostname string, remote net.Addr, key ssh.PublicKey) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if err := v.ensureFile(); err != nil {
		return fmt.Errorf("prepare known_hosts: %w", err)
	}
	check, err := sshknownhosts.New(v.path)
	if err != nil {
		return fmt.Errorf("load known_hosts: %w", err)
	}
	if err := check(hostname, remote, key); err == nil {
		return nil
	} else {
		var unknown *sshknownhosts.KeyError
		if !errors.As(err, &unknown) {
			return fmt.Errorf("verify SSH host key for %s: %w", hostname, err)
		}
		if len(unknown.Want) != 0 {
			return fmt.Errorf(
				"SSH host key changed for %s (received %s); check or remove the old entry in %s: %w",
				hostname, ssh.FingerprintSHA256(key), v.path, err,
			)
		}
	}

	line := sshknownhosts.Line([]string{sshknownhosts.Normalize(hostname)}, key)
	if err := appendLine(v.path, line); err != nil {
		return fmt.Errorf("trust first SSH host key for %s: %w", hostname, err)
	}
	return nil
}

func (v *Verifier) ensureFile() error {
	if v.path == "" {
		return errors.New("known_hosts path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(v.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(v.path, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// appendLine preserves a final line that lacks a newline instead of joining the
// new host key onto it and corrupting both entries.
func appendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() > 0 {
		last := []byte{0}
		if _, err := f.ReadAt(last, fi.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			if _, err := f.WriteString("\n"); err != nil {
				return err
			}
		}
	}
	_, err = f.WriteString(line + "\n")
	return err
}

// probeKey is a throwaway key used only to ask known_hosts which keys it holds
// for a host: checking it always fails, and the error lists the known keys.
var probeKey = func() ssh.PublicKey {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		panic(err)
	}
	return k
}()

// Algorithms returns the host-key algorithms to ask addr ("host:port") for:
// those of the keys known_hosts already holds for it, or nil (Go's default
// order) for a host not seen yet.
//
// Go's client asks for the first algorithm in its own preference list, and
// knownhosts then reports a known host that presented a key of another type
// as "key mismatch". A server offering ECDSA and Ed25519, with only Ed25519
// in known_hosts (what OpenSSH stored), was rejected as "host key changed"
// although nothing changed. OpenSSH avoids this by preferring the algorithms
// it already knows for the host; this does the same.
func (v *Verifier) Algorithms(addr string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()

	check, err := sshknownhosts.New(v.path)
	if err != nil {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = addr, "22"
	}
	remote := &net.TCPAddr{IP: net.ParseIP(host)}
	if p, err := net.LookupPort("tcp", port); err == nil {
		remote.Port = p
	}
	var ke *sshknownhosts.KeyError
	if err := check(addr, remote, probeKey); !errors.As(err, &ke) || len(ke.Want) == 0 {
		return nil
	}
	var algos []string
	seen := map[string]bool{}
	add := func(a ...string) {
		for _, x := range a {
			if !seen[x] {
				seen[x] = true
				algos = append(algos, x)
			}
		}
	}
	for _, k := range ke.Want {
		switch t := k.Key.Type(); t {
		case ssh.KeyAlgoRSA:
			// An RSA key is used with the SHA-2 signature algorithms.
			add(ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA)
		default:
			add(t)
		}
	}
	return algos
}
