package hostkeys

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	sshknownhosts "golang.org/x/crypto/ssh/knownhosts"
)

// sshServer starts a server offering an ECDSA and an Ed25519 host key, like a
// stock OpenSSH, and returns its address and the Ed25519 public key.
func sshServer(t *testing.T) (string, ssh.PublicKey) {
	t.Helper()
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	_, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	ecPriv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	var edPub ssh.PublicKey
	for _, k := range []any{ecPriv, edPriv} {
		s, err := ssh.NewSignerFromKey(k)
		if err != nil {
			t.Fatal(err)
		}
		cfg.AddHostKey(s)
		if s.PublicKey().Type() == ssh.KeyAlgoED25519 {
			edPub = s.PublicKey()
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					c.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					ch.Reject(ssh.Prohibited, "test")
				}
				sc.Close()
			}()
		}
	}()
	return ln.Addr().String(), edPub
}

// A host known only by its Ed25519 key (what OpenSSH stored) must not be
// reported as "host key changed" because Go would have asked for ECDSA.
func TestAlgorithmsPreferKnownKeyType(t *testing.T) {
	addr, edPub := sshServer(t)
	path := filepath.Join(t.TempDir(), "known_hosts")
	line := sshknownhosts.Line([]string{sshknownhosts.HashHostname(sshknownhosts.Normalize(addr))}, edPub)
	if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := New(path)

	dial := func(algos []string) error {
		c, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
			User: "u", HostKeyCallback: v.Callback, HostKeyAlgorithms: algos,
		})
		if c != nil {
			c.Close()
		}
		return err
	}
	// Without the hint Go asks for ECDSA and the known host "changed".
	if err := dial(nil); err == nil || !strings.Contains(err.Error(), "host key changed") {
		t.Fatalf("default algorithms: want host key changed, got %v", err)
	}
	algos := v.Algorithms(addr)
	if len(algos) != 1 || algos[0] != ssh.KeyAlgoED25519 {
		t.Fatalf("Algorithms = %v, want [ssh-ed25519]", algos)
	}
	if err := dial(algos); err != nil {
		t.Fatalf("with known algorithms: %v", err)
	}
	if got := v.Algorithms("192.0.2.99:22"); got != nil {
		t.Fatalf("unknown host: Algorithms = %v, want nil", got)
	}
}

func TestAlgorithmsRSAUsesSHA2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	// A real 2048-bit RSA key is slow to generate; any parseable RSA key works.
	const rsaLine = "host.example ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAAAgQDDHr/jh2Jy4yALcK4JyWbVkPRaWmhck3IgCoeOO3z1e2dBowLh64QAM+Qb72pxekALga2oi4GvT+TlWNhzPH4V4Mw1ZXa/0kPPZOI6F8fuxD9VR3HH4hGXH5fN8x/hhp82ZmAWFHA7ehwOWsVphumaY+kqnwM2S1hunM2x9BGt0Q==\n"
	if err := os.WriteFile(path, []byte(rsaLine), 0o600); err != nil {
		t.Fatal(err)
	}
	got := New(path).Algorithms("host.example:22")
	want := []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Algorithms = %v, want %v", got, want)
	}
}
