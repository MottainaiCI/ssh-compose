/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/
package specs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const remotesYaml = `host_key_check: accept-new
remotes:
  a:
    host: a
    chain:
      - host: h1
      - host: h2
        host_key_check: insecure
  b:
    host: b
    host_key_check: strict
    known_hosts: /b
    chain:
      - host: h1
`

// The remote wins on the remotes file, that wins on the configuration.
func TestHostKeyDefaults(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(file, []byte(remotesYaml), 0600); err != nil {
		t.Fatal(err)
	}
	config := NewSshComposeConfig(nil)
	config.Security.HostKeyCheck, config.Security.KnownHosts = "strict", "/global"
	config.Security.Key = "a2V5"

	verify := func() *RemotesConfig {
		rc, err := LoadRemotesConfig(dir, config)
		if err != nil {
			t.Fatal(err)
		}
		a, b := rc.GetRemote("a"), rc.GetRemote("b")
		pa, pb := a.GetHostKeyPolicy(nil), b.GetHostKeyPolicy(nil)
		for i, v := range []struct {
			p           *HostKeyPolicy
			check, file string
		}{
			{pa, "accept-new", "/global"},
			{a.Chain[0].GetHostKeyPolicy(pa), "accept-new", "/global"},
			{a.Chain[1].GetHostKeyPolicy(pa), "insecure", "/global"},
			{pb, "strict", "/b"},
			{b.Chain[0].GetHostKeyPolicy(pb), "strict", "/b"},
		} {
			if v.p.Check != v.check || v.p.KnownHosts != v.file {
				t.Errorf("%d: unexpected policy %+v", i, v.p)
			}
		}
		return rc
	}
	rc := verify()
	// The defaults of the configuration aren't written on the file.
	if err := rc.Write(config); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); strings.Contains(string(data), "/global") {
		t.Errorf("defaults written: %s", data)
	}
	verify()
	rc.Encrypted = true
	if err := rc.Write(config); err != nil {
		t.Fatal(err)
	}
	verify()
}

func TestParseSocksProxy(t *testing.T) {
	u, err := ParseSocksProxy("socks5://[::1]")
	if err != nil || u.Host != "[::1]:1080" {
		t.Errorf("unexpected proxy %v: %v", u, err)
	}
	for _, p := range []string{"", "127.0.0.1:1080", "http://a:1", "socks5://", "socks5://u:secret@a:x", "http://u:secret@a"} {
		if _, err := ParseSocksProxy(p); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: unexpected error %v", p, err)
		}
	}
}
