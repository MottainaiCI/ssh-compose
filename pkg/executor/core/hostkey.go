/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/
package core

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MottainaiCI/ssh-compose/pkg/specs"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const systemKnownHosts = "/etc/ssh/ssh_known_hosts"

// Serialize the updates of the known_hosts files.
var knownHostsMutex sync.Mutex

var certAlgorithms = []string{
	ssh.CertAlgoED25519v01,
	ssh.CertAlgoECDSA256v01, ssh.CertAlgoECDSA384v01, ssh.CertAlgoECDSA521v01,
	ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01,
}

// The hostname is always available: the address of the connection, that
// through a tunnel or a proxy isn't that of the host, is never used.
var noAddress = &net.TCPAddr{IP: net.IPv4zero}

// noKey is a key different from all the others.
type noKey struct{}

func (noKey) Type() string                        { return "none" }
func (noKey) Marshal() []byte                     { return []byte{} }
func (noKey) Verify([]byte, *ssh.Signature) error { return errors.New("not a key") }

// SetupHostKeyCheck defines on conf the verification of the key of the server.
// address must be the same (host:port) used to open the SSH connection.
func SetupHostKeyCheck(conf *ssh.ClientConfig, p *specs.HostKeyPolicy, address string) error {
	if p == nil {
		p = &specs.HostKeyPolicy{}
	}
	if err := p.Validate(); err != nil {
		return err
	}
	if p.HasKeys() {
		return setupFixedKeys(conf, p)
	}
	if p.Check == "" || p.Check == specs.HostKeyCheckInsecure {
		conf.HostKeyCallback = ssh.InsecureIgnoreHostKey()
		return nil
	}

	files, toUpdate, err := knownHostsFiles(p)
	if err != nil {
		return err
	}
	verify, err := knownhosts.New(files...)
	if err != nil {
		return fmt.Errorf("error on read known_hosts: %w", err)
	}

	// Ask to the server only the types of the keys already known, otherwise
	// it could send a valid key that isn't in the file.
	var ke *knownhosts.KeyError
	if err := verify(address, noAddress, noKey{}); errors.As(err, &ke) && len(ke.Want) > 0 {
		types := []string{}
		for _, k := range ke.Want {
			types = append(types, k.Key.Type())
		}
		conf.HostKeyAlgorithms = hostKeyAlgorithms(types)
	}

	conf.HostKeyCallback = func(host string, _ net.Addr, key ssh.PublicKey) error {
		err := verify(host, noAddress, key)
		if err == nil {
			return nil
		}
		// Like OpenSSH: without a valid CA the key of the certificate
		// is verified as a normal key.
		if cert, ok := key.(*ssh.Certificate); ok {
			key = cert.Key
			if perr := verify(host, noAddress, key); perr == nil {
				return nil
			} else if errors.As(perr, &ke) {
				err = errors.Join(err, perr)
			} else {
				return hostKeyError(host, key, perr)
			}
		}

		var unknown *knownhosts.KeyError
		if p.Check == specs.HostKeyCheckAcceptNew && errors.As(err, &unknown) && len(unknown.Want) == 0 {
			return addKnownHost(toUpdate, host, key)
		}
		return hostKeyError(host, key, err)
	}
	return nil
}

func hostKeyError(host string, key ssh.PublicKey, err error) error {
	reason := err.Error()
	var ke *knownhosts.KeyError
	var revoked *knownhosts.RevokedError
	switch {
	case errors.As(err, &revoked):
		reason = "the key is revoked"
	case errors.As(err, &ke) && len(ke.Want) == 0:
		reason = "the host is unknown"
	case errors.As(err, &ke):
		w := ke.Want[0]
		reason = fmt.Sprintf("THE KEY IS CHANGED, a different one is present in %s:%d", w.Filename, w.Line)
	}
	return fmt.Errorf("host key verification failed for %s (%s %s): %s",
		host, key.Type(), ssh.FingerprintSHA256(key), reason)
}

// knownHostsFiles returns the files to read and the one to update.
func knownHostsFiles(p *specs.HostKeyPolicy) ([]string, string, error) {
	user := specs.ExpandHome(p.KnownHosts)
	files := []string{}
	if user == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, "", fmt.Errorf("known_hosts not defined: %w", err)
		}
		user = filepath.Join(home, ".ssh", "known_hosts")
		if _, err := os.Stat(systemKnownHosts); err == nil {
			files = append(files, systemKnownHosts)
		}
	}
	_, err := os.Stat(user)
	switch {
	case err == nil:
		files = append(files, user)
	case !os.IsNotExist(err):
		return nil, "", err
	case p.Check == specs.HostKeyCheckStrict && (p.KnownHosts != "" || len(files) == 0):
		return nil, "", fmt.Errorf(
			"the host key can't be verified: define host_keys on the remote or the file %s", user)
	}
	return files, user, nil
}

// addKnownHost stores the key of a new host.
func addKnownHost(file, host string, key ssh.PublicKey) error {
	knownHostsMutex.Lock()
	defer knownHostsMutex.Unlock()

	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	// Another connection could have stored a different key in the meantime.
	if _, err := os.Stat(file); err == nil {
		verify, err := knownhosts.New(file)
		if err != nil {
			return err
		}
		err = verify(host, noAddress, key)
		if err == nil {
			return nil
		}
		var ke *knownhosts.KeyError
		if !errors.As(err, &ke) || len(ke.Want) > 0 {
			return hostKeyError(host, key, err)
		}
	}

	f, err := os.OpenFile(file, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return fmt.Errorf("error on store the key of %s: %w", host, err)
	}
	line := knownhosts.Line([]string{host}, key) + "\n"
	// Don't append to a last line without the newline.
	if st, serr := f.Stat(); serr == nil && st.Size() > 0 {
		last := make([]byte, 1)
		if _, rerr := f.ReadAt(last, st.Size()-1); rerr == nil && last[0] != '\n' {
			line = "\n" + line
		}
	}
	_, err = f.WriteString(line)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("error on store the key of %s: %w", host, err)
	}
	return nil
}

func parseKeys(option string, list []string) ([]ssh.PublicKey, error) {
	ans := []ssh.PublicKey{}
	for _, s := range list {
		k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(s)))
		if err != nil {
			return nil, fmt.Errorf("invalid key on %s: %w", option, err)
		}
		ans = append(ans, k)
	}
	return ans, nil
}

// setupFixedKeys admits only the keys, and the certificates signed by the CAs,
// defined on the remote.
func setupFixedKeys(conf *ssh.ClientConfig, p *specs.HostKeyPolicy) error {
	keys, err := parseKeys("host_keys", p.Keys)
	if err != nil {
		return err
	}
	cas, err := parseKeys("host_ca_keys", p.CAKeys)
	if err != nil {
		return err
	}
	contains := func(list []ssh.PublicKey, key ssh.PublicKey) bool {
		for _, k := range list {
			if string(k.Marshal()) == string(key.Marshal()) {
				return true
			}
		}
		return false
	}
	types := []string{}
	for _, k := range keys {
		types = append(types, k.Type())
	}
	conf.HostKeyAlgorithms = hostKeyAlgorithms(types)

	checker := &ssh.CertChecker{
		IsHostAuthority: func(ca ssh.PublicKey, _ string) bool { return contains(cas, ca) },
		HostKeyFallback: func(host string, _ net.Addr, key ssh.PublicKey) error {
			if contains(keys, key) {
				return nil
			}
			return hostKeyError(host, key, errors.New("the key isn't one of those of the remote"))
		},
	}
	conf.HostKeyCallback = func(host string, addr net.Addr, key ssh.PublicKey) error {
		err := checker.CheckHostKey(host, addr, key)
		if cert, ok := key.(*ssh.Certificate); ok && err != nil {
			if contains(keys, cert.Key) {
				return nil
			}
			return hostKeyError(host, cert.Key, err)
		}
		return err
	}
	return nil
}

// hostKeyAlgorithms returns the algorithms for the types of the keys. The
// certificates are always admitted: without a CA their key is verified.
func hostKeyAlgorithms(types []string) []string {
	ans := append([]string{}, certAlgorithms...)
	for _, t := range types {
		if t == ssh.KeyAlgoRSA {
			ans = append(ans, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		} else {
			ans = append(ans, t)
		}
	}
	return ans
}
