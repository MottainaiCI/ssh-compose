/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/
package executor

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MottainaiCI/ssh-compose/pkg/helpers/socks"
	log "github.com/MottainaiCI/ssh-compose/pkg/logger"
	"github.com/MottainaiCI/ssh-compose/pkg/specs"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"
)

func TestMain(m *testing.M) {
	l := log.NewSshCLogger(specs.NewSshComposeConfig(nil))
	l.SetAsDefault()
	os.Exit(m.Run())
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	s, err := ssh.NewSignerFromKey(k)
	must(t, err)
	return s
}

func line(k ssh.PublicKey) string { return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) }

// server is a SSH server with password (pass) and public key (any)
// authentication, port forwarding and commands (the output is the command).
type server struct {
	host     string
	port     int
	forwards atomic.Int32
	open     atomic.Int32
}

func (s *server) address() string { return net.JoinHostPort(s.host, strconv.Itoa(s.port)) }

func startServer(t *testing.T, keys ...ssh.Signer) *server {
	t.Helper()
	conf := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			if string(p) != "pass" {
				return nil, fmt.Errorf("refused")
			}
			return nil, nil
		},
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil },
	}
	for _, k := range keys {
		conf.AddHostKey(k)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { l.Close() })
	s := &server{host: "127.0.0.1", port: l.Addr().(*net.TCPAddr).Port}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c, conf)
		}
	}()
	return s
}

func (s *server) serve(c net.Conn, conf *ssh.ServerConfig) {
	defer c.Close()
	conn, chans, reqs, err := ssh.NewServerConn(c, conf)
	if err != nil {
		return
	}
	s.open.Add(1)
	defer s.open.Add(-1)
	defer conn.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		switch nc.ChannelType() {
		case "direct-tcpip":
			var m struct {
				Host  string
				Port  uint32
				OHost string
				OPort uint32
			}
			_ = ssh.Unmarshal(nc.ExtraData(), &m)
			up, err := net.Dial("tcp", net.JoinHostPort(m.Host, strconv.Itoa(int(m.Port))))
			if err != nil {
				_ = nc.Reject(ssh.ConnectionFailed, err.Error())
				continue
			}
			s.forwards.Add(1)
			ch, r, err := nc.Accept()
			if err != nil {
				up.Close()
				continue
			}
			go ssh.DiscardRequests(r)
			go func() {
				go func() { _, _ = io.Copy(ch, up); _ = ch.CloseWrite() }()
				_, _ = io.Copy(up, ch)
				_ = up.(*net.TCPConn).CloseWrite()
			}()
		case "session":
			ch, r, err := nc.Accept()
			if err != nil {
				continue
			}
			go func() {
				for q := range r {
					_ = q.Reply(q.Type == "exec", nil)
					if q.Type == "exec" {
						_, _ = ch.Write(q.Payload[4:])
						_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
						ch.Close()
					}
				}
			}()
		}
	}
}

func (s *server) remote() *specs.Remote {
	r := specs.NewRemote(s.host, "tcp", specs.AuthMethodPassword, s.port)
	r.SetUser("u")
	r.SetPass("pass")
	return r
}

func setup(t *testing.T, r *specs.Remote) (*SshCExecutor, error) {
	t.Helper()
	e, err := NewSshCExecutorFromRemote("test", r)
	must(t, err)
	err = e.Setup()
	t.Cleanup(e.Close)
	return e, err
}

func check(t *testing.T, e *SshCExecutor) {
	t.Helper()
	s, err := e.Client.NewSession()
	must(t, err)
	out, err := s.Output("hello")
	if err != nil || string(out) != "hello" {
		t.Fatalf("unexpected output %q: %v", out, err)
	}
}

func accepted(t *testing.T, r *specs.Remote) {
	t.Helper()
	e, err := setup(t, r)
	must(t, err)
	check(t, e)
}

func refused(t *testing.T, r *specs.Remote, message string) {
	t.Helper()
	if _, err := setup(t, r); err == nil || !strings.Contains(err.Error(), message) {
		t.Errorf("expected error %q, got: %v", message, err)
	}
}

func TestHostKeyModes(t *testing.T) {
	first, second := newSigner(t), newSigner(t)
	s := startServer(t, first)
	known := filepath.Join(t.TempDir(), "dir", "known_hosts")

	accepted(t, s.remote()) // Default: every key.

	r := s.remote()
	r.KnownHosts, r.HostKeyCheck = known, "strict"
	refused(t, r, "can't be verified")
	r.HostKeyCheck = "accept-new"
	accepted(t, r)
	data, err := os.ReadFile(known)
	must(t, err)
	if !strings.Contains(string(data), line(first.PublicKey())) {
		t.Errorf("key not stored: %s", data)
	}
	accepted(t, r)
	if again, _ := os.ReadFile(known); !bytes.Equal(again, data) {
		t.Errorf("file changed: %s", again)
	}
	r.HostKeyCheck = "strict"
	accepted(t, r)

	other := startServer(t, second)
	o := other.remote()
	o.KnownHosts, o.HostKeyCheck = known, "strict"
	refused(t, o, "host is unknown")

	// The key of the host is changed.
	must(t, os.WriteFile(known, []byte(fmt.Sprintf("[%s]:%d %s", s.host, s.port, line(second.PublicKey()))), 0600))
	r.HostKeyCheck = "accept-new"
	refused(t, r, "THE KEY IS CHANGED")
	// The last line has no newline: the new one doesn't corrupt it.
	third := startServer(t, first)
	n := third.remote()
	n.KnownHosts, n.HostKeyCheck = known, "accept-new"
	accepted(t, n)
	refused(t, r, "THE KEY IS CHANGED")

	r.HostKeyCheck = "yes"
	refused(t, r, "invalid host_key_check")
}

// The server has more keys and prefers one that isn't known.
func TestHostKeyTypes(t *testing.T) {
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	rs, err := ssh.NewSignerFromKey(rk)
	must(t, err)
	s := startServer(t, newSigner(t), rs)
	known := filepath.Join(t.TempDir(), "known_hosts")
	must(t, os.WriteFile(known, []byte(fmt.Sprintf("[%s]:%d %s\n", s.host, s.port, line(rs.PublicKey()))), 0600))
	r := s.remote()
	r.KnownHosts, r.HostKeyCheck = known, "strict"
	accepted(t, r)
	r = s.remote()
	r.HostKeys = []string{line(rs.PublicKey())}
	accepted(t, r)
}

func TestHostKeysOfRemote(t *testing.T) {
	k := newSigner(t)
	s := startServer(t, k)
	r := s.remote()
	r.HostKeys = []string{line(newSigner(t).PublicKey()), line(k.PublicKey())}
	accepted(t, r)
	r.HostKeyCheck, r.HostKeys = "insecure", r.HostKeys[:1]
	refused(t, r, "isn't one of those of the remote")
	r.HostKeys = []string{"wrong"}
	refused(t, r, "invalid key on host_keys")
	r.HostKeys, r.Options = nil, map[string]string{"host_key": line(k.PublicKey())}
	accepted(t, r)
}

func certificate(t *testing.T, ca, key ssh.Signer, principal string, validity time.Duration) ssh.Signer {
	t.Helper()
	c := &ssh.Certificate{Key: key.PublicKey(), CertType: ssh.HostCert, ValidPrincipals: []string{principal},
		ValidAfter: uint64(time.Now().Add(-time.Hour).Unix()), ValidBefore: uint64(time.Now().Add(validity).Unix())}
	must(t, c.SignCert(rand.Reader, ca))
	s, err := ssh.NewCertSigner(c, key)
	must(t, err)
	return s
}

func TestHostCertificates(t *testing.T) {
	ca, k := newSigner(t), newSigner(t)
	valid := startServer(t, certificate(t, ca, k, "127.0.0.1", time.Hour))
	expired := startServer(t, certificate(t, ca, k, "127.0.0.1", -time.Minute))
	wrong := startServer(t, certificate(t, ca, k, "other", time.Hour))
	unknownCA := startServer(t, certificate(t, newSigner(t), k, "127.0.0.1", time.Hour))
	known := filepath.Join(t.TempDir(), "known_hosts")
	plain := startServer(t, k)
	data := ""
	for _, s := range []*server{valid, expired, wrong, unknownCA, plain} {
		data += fmt.Sprintf("@cert-authority [127.0.0.1]:%d %s\n", s.port, line(ca.PublicKey()))
	}
	must(t, os.WriteFile(known, []byte(data), 0600))

	for name, f := range map[string]func(*specs.Remote){
		"host_ca_keys": func(r *specs.Remote) { r.HostCAKeys = []string{line(ca.PublicKey())} },
		"known_hosts":  func(r *specs.Remote) { r.KnownHosts, r.HostKeyCheck = known, "accept-new" },
	} {
		t.Run(name, func(t *testing.T) {
			r := valid.remote()
			f(r)
			accepted(t, r)
			for _, s := range []*server{expired, wrong, unknownCA, plain} {
				r := s.remote()
				f(r)
				refused(t, r, "handshake failed")
			}
		})
	}
	// Without a CA the certificate is verified with its key.
	r := unknownCA.remote()
	r.HostKeys = []string{line(k.PublicKey())}
	accepted(t, r)
}

func TestChain(t *testing.T) {
	keys := []ssh.Signer{newSigner(t), newSigner(t), newSigner(t)}
	h1, h2, target := startServer(t, keys[0]), startServer(t, keys[1]), startServer(t, keys[2])
	r := target.remote()
	r.Chain = []specs.Remote{*h1.remote(), *h2.remote()}
	r.KnownHosts, r.HostKeyCheck = filepath.Join(t.TempDir(), "known_hosts"), "accept-new"
	accepted(t, r)
	data, err := os.ReadFile(r.KnownHosts)
	must(t, err)
	for _, k := range keys { // The hops use the options of the remote.
		if !strings.Contains(string(data), line(k.PublicKey())) {
			t.Errorf("key not stored: %s", data)
		}
	}
	if h1.forwards.Load() != 1 || h2.forwards.Load() != 1 {
		t.Error("hops not used")
	}

	// With the local port the key verified is that of the remote.
	r.TunLocalBind, r.TunLocalAddr, r.HostKeyCheck = true, "localhost", "strict"
	e, err := setup(t, r)
	must(t, err)
	check(t, e)

	// Close stops also the first hop, with a client still connected.
	c, err := net.Dial("tcp", e.LocalListener.Addr().String())
	must(t, err)
	defer c.Close()
	_, err = io.ReadFull(c, make([]byte, 3))
	must(t, err)
	done := make(chan struct{})
	go func() { e.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("close blocked")
	}

	r.Chain[1].HostKeys = []string{line(keys[0].PublicKey())}
	refused(t, r, "hop 2")
	// Only the first connection, not closed by its test, is still open.
	for i := 0; h1.open.Load() > 1; i++ {
		if i > 50 {
			t.Fatalf("%d connections to the first hop still open", h1.open.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTimeout(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0") // It never answers.
	must(t, err)
	defer l.Close()
	r := (&server{host: "127.0.0.1", port: l.Addr().(*net.TCPAddr).Port}).remote()
	r.SetTimeoutSecs(1)
	start := time.Now()
	refused(t, r, "timeout")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("timeout ignored: %s", d)
	}
}

// The password of the key of a hop is its own and not that of the remote.
func TestEncryptedKeyOfHop(t *testing.T) {
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	//nolint:staticcheck // It's the legacy format to test.
	b, err := x509.EncryptPEMBlock(rand.Reader, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rk), []byte("secret"), x509.PEMCipherAES256)
	must(t, err)
	hop, target := startServer(t, newSigner(t)), startServer(t, newSigner(t))
	h := specs.NewRemote(hop.host, "tcp", specs.AuthMethodPublickey, hop.port)
	h.SetUser("u")
	h.SetPrivateKeyRaw(string(pem.EncodeToMemory(b)))
	h.SetPrivateKeyPass("secret")
	r := target.remote()
	r.Chain = []specs.Remote{*h}
	accepted(t, r)
}

func echo(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return l.Addr().String()
}

func TestSocksServer(t *testing.T) {
	s, hop := startServer(t, newSigner(t)), startServer(t, newSigner(t))
	r := s.remote()
	r.Chain = []specs.Remote{*hop.remote()}
	e, err := setup(t, r)
	must(t, err)
	for _, a := range []string{"0.0.0.0:0", ":0", "192.0.2.1:0", "wrong"} {
		if _, err := e.StartSocks(a, "", ""); err == nil {
			t.Errorf("address %q admitted without credentials", a)
		}
	}
	addr, err := e.StartSocks("127.0.0.1:0", "u", "p")
	must(t, err)
	target := echo(t)
	d, err := proxy.SOCKS5("tcp", addr.String(), &proxy.Auth{User: "u", Password: "p"}, nil)
	must(t, err)
	_, port, _ := net.SplitHostPort(target)
	for _, a := range []string{target, "localhost:" + port} { // The name is resolved by the remote.
		c, err := d.Dial("tcp", a)
		must(t, err)
		data := bytes.Repeat([]byte("0123456789"), 100000)
		go func() {
			_, _ = c.Write(data)
			_ = c.(interface{ CloseWrite() error }).CloseWrite()
		}()
		got, err := io.ReadAll(c)
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s: %d bytes received: %v", a, len(got), err)
		}
		c.Close()
	}
	if s.forwards.Load() != 2 {
		t.Errorf("%d connections from the remote", s.forwards.Load())
	}
	if _, err := d.Dial("tcp", "127.0.0.1:1"); err == nil {
		t.Error("connection to a closed port")
	}
	for _, a := range []*proxy.Auth{nil, {User: "u", Password: "wrong"}} {
		w, _ := proxy.SOCKS5("tcp", addr.String(), a, nil)
		if _, err := w.Dial("tcp", target); err == nil {
			t.Error("client without credentials admitted")
		}
	}
	// Close ends the active connections and the server.
	c, err := d.Dial("tcp", target)
	must(t, err)
	e.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Errorf("connection still open: %v", err)
	}
	if _, err := net.Dial("tcp", addr.String()); err == nil {
		t.Error("server still open")
	}
}

func TestProxy(t *testing.T) {
	var used atomic.Int32
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &socks.Server{User: "u", Pass: "p@:/", Dial: func(ctx context.Context, n, a string) (net.Conn, error) {
		used.Add(1)
		return (&net.Dialer{}).DialContext(ctx, n, a)
	}}
	go func() { _ = p.Serve(ctx, l) }()
	url := "socks5://u:p%40%3A%2F@" + l.Addr().String()

	hop, target := startServer(t, newSigner(t)), startServer(t, newSigner(t))
	r := target.remote()
	r.Proxy = url
	accepted(t, r)
	h := hop.remote()
	h.Proxy = url
	r.Chain = []specs.Remote{*h} // The second proxy is reached from the hop.
	accepted(t, r)
	r.TunLocalBind, r.TunLocalAddr = true, "localhost"
	accepted(t, r)
	if used.Load() != 5 {
		t.Errorf("proxy used %d times", used.Load())
	}
	if hop.forwards.Load() != 2 {
		t.Errorf("hop used %d times", hop.forwards.Load())
	}
	r = target.remote()
	r.Proxy = strings.Replace(url, "u:p", "u:secret", 1)
	_, err = setup(t, r)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("unexpected error: %v", err)
	}
	r.Proxy = "http://127.0.0.1:1"
	refused(t, r, "invalid proxy")
}
