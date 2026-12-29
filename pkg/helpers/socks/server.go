/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/

// Package socks implements a SOCKS5 server (RFC1928) with the CONNECT command.
package socks

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

const (
	version5 = 5

	methodNone     = 0
	methodPassword = 2
	methodRefused  = 0xff

	cmdConnect = 1

	atypIPv4   = 1
	atypDomain = 3
	atypIPv6   = 4

	replyOK              = 0
	replyUnreachable     = 4
	replyCmdUnsupported  = 7
	replyAtypUnsupported = 8

	handshakeTimeout = 15 * time.Second
	dialTimeout      = 30 * time.Second
)

// Server forwards the connections of its clients. The names are resolved by
// Dial.
type Server struct {
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// User and Pass (RFC1929) are optional.
	User string
	Pass string
	// OnError receives the errors of the single connections. Optional.
	OnError func(client net.Addr, err error)
}

// CheckAddress refuses an address reachable from the other hosts without
// credentials: anyone could enter in the network of the remote.
func (s *Server) CheckAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid SOCKS address %q: %w", address, err)
	}
	if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return nil
	}
	if s.User == "" || s.Pass == "" {
		return fmt.Errorf("the SOCKS address %q isn't local: user and password are mandatory", address)
	}
	return nil
}

// Serve accepts the connections until the end of the context or the close of
// the listener. On return all the connections are closed.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	defer context.AfterFunc(ctx, func() { l.Close() })()

	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Temporary() {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.handle(ctx, c); err != nil && ctx.Err() == nil && s.OnError != nil {
				s.OnError(c.RemoteAddr(), err)
			}
		}()
	}
}

func (s *Server) handle(ctx context.Context, c net.Conn) error {
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()

	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := s.authenticate(c); err != nil {
		return err
	}
	address, err := readRequest(c)
	if err != nil {
		return err
	}

	_ = c.SetDeadline(time.Time{})
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	remote, err := s.Dial(dctx, "tcp", address)
	cancel()
	if err != nil {
		_ = reply(c, replyUnreachable)
		return fmt.Errorf("error on connect to %s: %w", address, err)
	}
	defer remote.Close()
	defer context.AfterFunc(ctx, func() { remote.Close() })()
	if err := reply(c, replyOK); err != nil {
		return err
	}
	Pipe(c, remote)
	return nil
}

func (s *Server) authenticate(c net.Conn) error {
	head := make([]byte, 2)
	if _, err := io.ReadFull(c, head); err != nil {
		return err
	}
	if head[0] != version5 {
		return fmt.Errorf("SOCKS version %d not supported", head[0])
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return err
	}
	method := byte(methodNone)
	if s.User != "" || s.Pass != "" {
		method = methodPassword
	}
	found := false
	for _, m := range methods {
		found = found || m == method
	}
	if !found {
		_, _ = c.Write([]byte{version5, methodRefused})
		return errors.New("authentication method not available")
	}
	if _, err := c.Write([]byte{version5, method}); err != nil || method == methodNone {
		return err
	}

	field := func() ([]byte, error) {
		n := make([]byte, 1)
		if _, err := io.ReadFull(c, n); err != nil {
			return nil, err
		}
		b := make([]byte, n[0])
		_, err := io.ReadFull(c, b)
		return b, err
	}
	if _, err := io.ReadFull(c, head[:1]); err != nil {
		return err
	}
	user, err := field()
	if err != nil {
		return err
	}
	pass, err := field()
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(user, []byte(s.User))&subtle.ConstantTimeCompare(pass, []byte(s.Pass)) != 1 {
		_, _ = c.Write([]byte{1, 1})
		return errors.New("invalid credentials")
	}
	_, err = c.Write([]byte{1, 0})
	return err
}

func readRequest(c net.Conn) (string, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		return "", err
	}
	if head[0] != version5 {
		return "", errors.New("invalid SOCKS request")
	}
	if head[1] != cmdConnect {
		_ = reply(c, replyCmdUnsupported)
		return "", fmt.Errorf("SOCKS command %d not supported", head[1])
	}
	size := 0
	switch head[3] {
	case atypIPv4:
		size = net.IPv4len
	case atypIPv6:
		size = net.IPv6len
	case atypDomain:
		n := make([]byte, 1)
		if _, err := io.ReadFull(c, n); err != nil {
			return "", err
		}
		size = int(n[0])
	default:
		_ = reply(c, replyAtypUnsupported)
		return "", fmt.Errorf("SOCKS address type %d not supported", head[3])
	}
	b := make([]byte, size+2)
	if _, err := io.ReadFull(c, b); err != nil {
		return "", err
	}
	host := string(b[:size])
	if head[3] != atypDomain {
		host = net.IP(b[:size]).String()
	}
	if host == "" {
		return "", errors.New("SOCKS request without address")
	}
	return net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(b[size:])))), nil
}

func reply(c net.Conn, code byte) error {
	_, err := c.Write([]byte{version5, code, 0, atypIPv4, 0, 0, 0, 0, 0, 0})
	return err
}

// Pipe copies the data between two connections until both directions are
// ended.
func Pipe(a, b net.Conn) {
	done := make(chan struct{})
	forward := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if w, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			_ = w.CloseWrite()
			return
		}
		dst.Close()
		src.Close()
	}
	go func() {
		forward(a, b)
		close(done)
	}()
	forward(b, a)
	<-done
}
