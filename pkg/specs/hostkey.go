/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/
package specs

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Values of the option host_key_check.
const (
	// HostKeyCheckInsecure accepts every host key.
	HostKeyCheckInsecure = "insecure"
	// HostKeyCheckAcceptNew stores the keys of the unknown hosts in the
	// known_hosts file and refuses the keys that are changed.
	HostKeyCheckAcceptNew = "accept-new"
	// HostKeyCheckStrict refuses the unknown hosts.
	HostKeyCheckStrict = "strict"
)

// OptionHostKey is an alternative to host_keys with a single key: it's used also
// by the tools that read the remotes, like pawaanpu-tunnel.
const OptionHostKey = "host_key"

// HostKeyPolicy defines how the key of a SSH server is verified.
type HostKeyPolicy struct {
	// Check is one of HostKeyCheck*. Empty means insecure.
	Check string
	// KnownHosts is the path of the known_hosts file. Empty for the
	// default files of OpenSSH.
	KnownHosts string
	// Keys and CAKeys are the public keys of the host and of the CAs that
	// sign its certificate (authorized_keys format). If defined the
	// host is always verified, and only with them.
	Keys   []string
	CAKeys []string
}

// HasKeys returns true if the keys of the host are defined.
func (p *HostKeyPolicy) HasKeys() bool { return len(p.Keys) > 0 || len(p.CAKeys) > 0 }

// Validate checks the value of the option host_key_check.
func (p *HostKeyPolicy) Validate() error {
	switch p.Check {
	case "", HostKeyCheckInsecure, HostKeyCheckAcceptNew, HostKeyCheckStrict:
		return nil
	}
	return fmt.Errorf("invalid host_key_check %q: use %s, %s or %s", p.Check,
		HostKeyCheckInsecure, HostKeyCheckAcceptNew, HostKeyCheckStrict)
}

// setHostKeyDefaults defines the values used by the remotes without their own
// options: they come from the remotes file and then from the configuration.
func (rc *RemotesConfig) setHostKeyDefaults(config *SshComposeConfig) {
	def := HostKeyPolicy{Check: rc.HostKeyCheck, KnownHosts: rc.KnownHosts}
	if config != nil {
		if def.Check == "" {
			def.Check = config.GetSecurity().HostKeyCheck
		}
		if def.KnownHosts == "" {
			def.KnownHosts = config.GetSecurity().KnownHosts
		}
	}
	rc.hostKeyDefaults = def
	for _, r := range rc.Remotes {
		if r != nil {
			r.hostKeyDefaults = def
		}
	}
}

// GetHostKeyPolicy returns how to verify the key of the remote. The hops
// without their own options use those of their remote (parent).
func (r *Remote) GetHostKeyPolicy(parent *HostKeyPolicy) *HostKeyPolicy {
	def := r.hostKeyDefaults
	if parent != nil {
		def = *parent
	}
	ans := &HostKeyPolicy{Check: r.HostKeyCheck, KnownHosts: r.KnownHosts,
		Keys: r.HostKeys, CAKeys: r.HostCAKeys}
	if k := r.GetOption(OptionHostKey); k != "" {
		ans.Keys = append([]string{k}, ans.Keys...)
	}
	if ans.Check == "" {
		ans.Check = def.Check
	}
	if ans.KnownHosts == "" {
		ans.KnownHosts = def.KnownHosts
	}
	return ans
}

// ParseSocksProxy parses the option proxy: socks5://[user:pass@]host[:port].
func ParseSocksProxy(proxy string) (*url.URL, error) {
	u, err := url.Parse(proxy)
	if err != nil {
		// NOTE: the error of the parser contains the URL with the password.
		return nil, fmt.Errorf("invalid proxy: use socks5://[user:pass@]host[:port]")
	}
	if (u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Hostname() == "" || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("invalid proxy %s: use socks5://[user:pass@]host[:port]", u.Redacted())
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "1080")
	}
	return u, nil
}

// ExpandHome replaces the initial ~/ with the home directory.
func ExpandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}
