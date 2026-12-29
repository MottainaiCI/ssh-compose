/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/
package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/MottainaiCI/ssh-compose/pkg/specs"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"
)

// Node is a SSH server to reach.
type Node struct {
	Protocol string // Empty for tcp.
	Address  string // host:port
	// Local address to use instead of the address of the node.
	DialAddress string
	// SOCKS5 server, see specs.ParseSocksProxy.
	Proxy   string
	HostKey *specs.HostKeyPolicy
}

// Node returns the address and the options to connect to the hop.
func (h *TunnelHop) Node() *Node {
	return &Node{Protocol: h.ConnProtocol, Address: NodeAddress(h.Host, h.Port), Proxy: h.Proxy, HostKey: h.HostKey}
}

// NodeAddress returns the address host:port, also for the IPv6 addresses.
func NodeAddress(host string, port int) string {
	return net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
}

// DialNode opens a connection from the SSH server via, or from the local host
// if it's nil, optionally through a SOCKS5 server.
func DialNode(ctx context.Context, via *ssh.Client, network, address, socksProxy string) (net.Conn, error) {
	var dialer proxy.ContextDialer = &net.Dialer{}
	if via != nil {
		dialer = via
	}
	if network == "" {
		network = "tcp"
	}
	if socksProxy == "" {
		return dialer.DialContext(ctx, network, address)
	}

	u, err := specs.ParseSocksProxy(socksProxy)
	if err != nil {
		return nil, err
	}
	var auth *proxy.Auth
	if u.User != nil {
		pass, _ := u.User.Password()
		auth = &proxy.Auth{User: u.User.Username(), Password: pass}
	}
	d, err := proxy.SOCKS5("tcp", u.Host, auth, forwardDialer{dialer})
	if err != nil {
		return nil, err
	}
	conn, err := d.(proxy.ContextDialer).DialContext(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("proxy %s: %w", u.Redacted(), err)
	}
	return conn, nil
}

// forwardDialer adds the method Dial required by the package proxy.
type forwardDialer struct{ proxy.ContextDialer }

func (d forwardDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

// Connect opens a SSH connection, from the SSH server via or from the local host
// if it's nil, and verifies the host key. The timeout of the configuration
// includes the handshake.
func Connect(ctx context.Context, via *ssh.Client, node *Node, conf *ssh.ClientConfig) (*ssh.Client, error) {
	if err := SetupHostKeyCheck(conf, node.HostKey, node.Address); err != nil {
		return nil, err
	}
	if conf.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, conf.Timeout)
		defer cancel()
	}

	var conn net.Conn
	var err error
	if node.DialAddress != "" {
		conn, err = DialNode(ctx, nil, "tcp", node.DialAddress, "")
	} else {
		conn, err = DialNode(ctx, via, node.Protocol, node.Address, node.Proxy)
	}
	if err != nil {
		return nil, err
	}

	// The connections over SSH have no deadlines: on timeout they are closed.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	c, chans, reqs, err := ssh.NewClientConn(conn, node.Address, conf)
	if !stop() {
		if err == nil {
			c.Close()
		}
		reason := context.Cause(ctx)
		if errors.Is(reason, context.DeadlineExceeded) {
			reason = fmt.Errorf("timeout: %w", reason)
		}
		err = fmt.Errorf("error on connect to %s: %w", node.Address, reason)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}
