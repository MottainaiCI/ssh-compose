/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/
package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MottainaiCI/ssh-compose/pkg/executor/core"
	"github.com/MottainaiCI/ssh-compose/pkg/helpers/socks"
	log "github.com/MottainaiCI/ssh-compose/pkg/logger"
	"github.com/MottainaiCI/ssh-compose/pkg/specs"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/terminal"
)

type SshCExecutor struct {
	Endpoint string
	Host     string
	// Ssh connection protocol. Valid values: tcp,tcp4,tcp6,unix
	ConnProtocol      string
	Port              int
	TimeoutSecs       *uint
	ShowCmdsOutput    bool
	RuntimeCmdsOutput bool
	Entrypoint        []string

	// Cisco Device options
	CiscoDevice      bool
	CiscoPromptRegex bool
	CiscoPrompt      string
	CiscoEnaPrompt   string
	CiscoEnaPass     string

	TTYOpISpeed uint32
	TTYOpOSpeed uint32

	Options map[string]string

	User           string
	Pass           string
	PrivateKey     string
	PrivateKeyPass string

	Client     *ssh.Client
	SftpClient *sftp.Client

	Sessions map[string]*core.SshCSession

	Emitter core.SshCExecutorEmitter

	// ConfigDir of SSHC_CONF
	ConfigDir string

	// Context used to manage all SSL sessions
	Ctx    context.Context
	Cancel context.CancelFunc

	TunnelChain     []*core.TunnelHop
	TunnelLocalPort int
	TunnelLocalAddr string
	TunnelLocalBind bool
	LocalListener   net.Listener
	LocalListenerWg sync.WaitGroup

	// SOCKS5 server used to reach the host. With a chain it's contacted
	// from the last hop.
	Proxy string
	// Verification of the host key. Nil accepts every key.
	HostKey *specs.HostKeyPolicy

	// SOCKS5 server started by StartSocks.
	SocksListener net.Listener
	socksWg       sync.WaitGroup
}

type TermShellRestoreCb func() error

func NewSshCExecutor(endpoint, host string, port int) *SshCExecutor {
	return &SshCExecutor{
		Endpoint:          endpoint,
		Host:              host,
		Port:              port,
		ConnProtocol:      "tcp",
		ShowCmdsOutput:    true,
		RuntimeCmdsOutput: true,
		Entrypoint:        []string{},
		Client:            nil,
		SftpClient:        nil,
		Sessions:          make(map[string]*core.SshCSession, 0),
		Emitter:           core.NewSshCEmitter(),
		TTYOpOSpeed:       14400, // input speed = 14.4kbaud
		TTYOpISpeed:       14400, // output speed = 14.4kbaud
		TunnelLocalAddr:   "localhost",
		Options:           make(map[string]string, 0),
	}
}

func NewSshCExecutorFromRemote(rname string, r *specs.Remote) (*SshCExecutor, error) {
	ans := NewSshCExecutor(rname, r.Host, r.Port)
	ans.ConnProtocol = r.Protocol
	ans.User = r.User
	ans.CiscoDevice = r.CiscoDevice
	ans.CiscoPrompt = r.CiscoPrompt
	ans.CiscoPromptRegex = r.CiscoPromptRegex
	ans.CiscoEnaPrompt = r.CiscoEnaPrompt
	ans.CiscoEnaPass = r.CiscoEnaPass
	if r.AuthMethod == specs.AuthMethodPassword {
		ans.Pass = r.Pass
	} else {
		ans.PrivateKeyPass = r.PrivateKeyPass

		if r.PrivateKeyFile != "" {
			data, err := os.ReadFile(r.PrivateKeyFile)
			if err != nil {
				return ans, err
			}

			ans.PrivateKey = string(data)
		} else {
			ans.PrivateKey = r.PrivateKeyRaw
		}
	}

	ans.TunnelLocalPort = r.TunLocalPort
	ans.TunnelLocalAddr = r.TunLocalAddr
	ans.TunnelLocalBind = r.TunLocalBind
	ans.TimeoutSecs = r.TimeoutSecs
	ans.Proxy = r.Proxy
	ans.HostKey = r.GetHostKeyPolicy(nil)

	if r.HasChain() {
		for _, cr := range r.GetChain() {
			tun, err := core.NewTunnelHop(&cr)
			if err != nil {
				return ans, err
			}
			tun.HostKey = cr.GetHostKeyPolicy(ans.HostKey)
			ans.TunnelChain = append(ans.TunnelChain, tun)
		}
	}

	if len(r.Options) > 0 {
		for k, v := range r.Options {
			ans.Options[k] = v
		}
	}

	return ans, nil
}

func (s *SshCExecutor) GetOption(o string) string {
	if s.Options != nil {
		for k, v := range s.Options {
			if k == o {
				return v
			}
		}
	}
	return ""
}

func (s *SshCExecutor) Close() {

	// Close all sessions
	if len(s.Sessions) > 0 {
		for name, session := range s.Sessions {
			session.Close()
			delete(s.Sessions, name)
		}
	}

	if s.SftpClient != nil {
		s.SftpClient.Close()
		s.SftpClient = nil
	}

	// Stop the local servers
	if s.Cancel != nil {
		s.Cancel()
	}

	if s.SocksListener != nil {
		s.SocksListener.Close()
	}

	if s.Client != nil {
		s.Client.Close()
		s.Client = nil
	}

	if s.LocalListener != nil {
		s.LocalListener.Close()
	}

	// Close tunnels session in the reverse order
	for i := len(s.TunnelChain) - 1; i >= 0; i-- {
		if s.TunnelChain[i].Client != nil {
			s.TunnelChain[i].Client.Close()
			s.TunnelChain[i].Client = nil
		}
	}

	s.LocalListenerWg.Wait()
	s.socksWg.Wait()
	s.LocalListener = nil
	s.SocksListener = nil
}

func (s *SshCExecutor) BuildChain() (*ssh.Client, error) {
	logger := log.GetDefaultLogger()

	var client *ssh.Client

	if s.Ctx == nil {
		s.Ctx, s.Cancel = context.WithCancel(context.Background())
	}

	for idx, hop := range s.TunnelChain {
		conf, err := core.NewClientConfig(hop.User, hop.Pass,
			hop.PrivateKey, hop.PrivateKeyPass, hop.TimeoutSecs)
		if err != nil {
			return nil, err
		}

		if idx == 0 {
			logger.DebugC(fmt.Sprintf(
				"[%s] Connecting to first hop at %s:%d...",
				s.Endpoint, hop.Host, hop.Port))
		} else {
			logger.DebugC(fmt.Sprintf(
				"[%s] Connecting to hop %d at %s:%d...",
				s.Endpoint, idx+1, hop.Host, hop.Port))
		}

		// NOTE: The first hop uses a direct connection, the others the ssh
		//       client of the previous hop.
		client, err = core.Connect(s.Ctx, client, hop.Node(), conf)
		if err != nil {
			return nil, fmt.Errorf("hop %d (%s): %w", idx+1, hop.Host, err)
		}

		hop.Client = client
	}

	if s.TunnelLocalBind {
		// Creating local binding port in order to easily use
		// the tunnel from external tools.

		// Create the local listening port binding for
		// final ssh connection.
		listenAddr := net.JoinHostPort(strings.Trim(s.TunnelLocalAddr, "[]"),
			strconv.Itoa(s.TunnelLocalPort))
		logger.DebugC(fmt.Sprintf(
			"[%s] Binding local tunnel at %s...", s.Endpoint, listenAddr))

		listener, err := net.Listen("tcp", listenAddr)
		if err != nil {
			return client, err
		}
		s.LocalListener = listener

		s.LocalListenerWg.Add(1)
		go s.acceptLocal(s.Ctx, listener, client)
	}

	return client, nil
}

// acceptLocal forwards to the remote the connections of the local port.
func (s *SshCExecutor) acceptLocal(ctx context.Context, listener net.Listener, client *ssh.Client) {
	defer s.LocalListenerWg.Done()
	logger := log.GetDefaultLogger()
	target := core.NodeAddress(s.Host, s.Port)

	handle := func(localConn net.Conn) {
		defer s.LocalListenerWg.Done()
		defer localConn.Close()
		defer context.AfterFunc(ctx, func() { localConn.Close() })()

		remoteConn, err := core.DialNode(ctx, client, s.ConnProtocol, target, s.Proxy)
		if err != nil {
			logger.Warning(fmt.Sprintf(
				"[%s] failed to dial target %s for incoming connection %s: %s",
				s.Endpoint, target, localConn.RemoteAddr().String(),
				err.Error()))
			return
		}
		defer remoteConn.Close()
		defer context.AfterFunc(ctx, func() { remoteConn.Close() })()

		socks.Pipe(localConn, remoteConn)
	}

	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				logger.DebugC(fmt.Sprintf("[%s] listener closed, shutting down.",
					s.Endpoint))
				return
			}
			logger.DebugC(fmt.Sprintf("[%s] accept error: %s", s.Endpoint, err.Error()))
			// Avoid a busy loop, i.e. without file descriptors available.
			time.Sleep(50 * time.Millisecond)
			continue
		}
		s.LocalListenerWg.Add(1)
		go handle(conn)
	}
}

// StartSocks starts a local SOCKS5 server: the connections of its clients are
// opened from the remote, that also resolves the names. Setup must be already
// called. The server is stopped by Close.
func (s *SshCExecutor) StartSocks(address, user, pass string) (net.Addr, error) {
	if s.Client == nil {
		return nil, fmt.Errorf("SSH Client not initialized")
	}
	if s.SocksListener != nil {
		return nil, fmt.Errorf("SOCKS server already started")
	}
	logger := log.GetDefaultLogger()
	server := &socks.Server{
		Dial: s.Client.DialContext,
		User: user,
		Pass: pass,
		OnError: func(client net.Addr, err error) {
			logger.Warning(fmt.Sprintf("[%s] SOCKS client %s: %s", s.Endpoint, client, err.Error()))
		},
	}
	if err := server.CheckAddress(address); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	s.SocksListener = listener
	s.socksWg.Add(1)
	go func() {
		defer s.socksWg.Done()
		if err := server.Serve(s.Ctx, listener); err != nil {
			logger.Warning(fmt.Sprintf("[%s] SOCKS server: %s", s.Endpoint, err.Error()))
		}
	}()
	return listener.Addr(), nil
}

// Wait returns when the connection with the remote, or with one of the hops, is
// closed.
func (s *SshCExecutor) Wait() error {
	clients := []*ssh.Client{}
	for _, h := range s.TunnelChain {
		if h.Client != nil {
			clients = append(clients, h.Client)
		}
	}
	if s.Client != nil {
		clients = append(clients, s.Client)
	}
	if len(clients) == 0 {
		return fmt.Errorf("SSH Client not initialized")
	}
	closed := make(chan error, len(clients))
	for _, c := range clients {
		go func() { closed <- c.Wait() }()
	}
	return <-closed
}

func (s *SshCExecutor) Setup() error {
	if s.Client != nil {
		// Nothing to do.
		return nil
	}

	// Create the context used to manage
	// all SSL sessions.
	s.Ctx, s.Cancel = context.WithCancel(context.Background())

	if err := s.connect(); err != nil {
		// Close the hops already connected.
		s.Close()
		return err
	}
	return nil
}

func (s *SshCExecutor) connect() error {
	logger := log.GetDefaultLogger()

	conf, err := core.NewClientConfig(s.User, s.Pass, s.PrivateKey, s.PrivateKeyPass,
		s.TimeoutSecs)
	if err != nil {
		return err
	}

	node := &core.Node{
		Protocol: s.ConnProtocol,
		Address:  core.NodeAddress(s.Host, s.Port),
		Proxy:    s.Proxy,
		HostKey:  s.HostKey,
	}

	var tunClient *ssh.Client
	if len(s.TunnelChain) > 0 {
		tunClient, err = s.BuildChain()
		if err != nil {
			return err
		}

		if s.TunnelLocalBind {
			// The connection uses the local port, but the host key is
			// that of the remote.
			node.DialAddress = s.LocalListener.Addr().String()
			tunClient = nil
		}
	}

	if node.DialAddress != "" {
		logger.DebugC(fmt.Sprintf(
			"[%s] Connecting at %s to reach %s...",
			s.Endpoint, node.DialAddress, node.Address))
	} else {
		logger.DebugC(fmt.Sprintf(
			"[%s] Connecting to %s ...", s.Endpoint, node.Address))
	}

	s.Client, err = core.Connect(s.Ctx, tunClient, node, conf)
	return err
}

func (s *SshCExecutor) SetupSftp(opts ...sftp.ClientOption) error {
	var client *sftp.Client
	var err error
	if s.SftpClient == nil {
		client, err = sftp.NewClient(s.Client, opts...)
		if err != nil {
			return err
		}
		s.SftpClient = client
	}
	return nil
}

func (e *SshCExecutor) GetEmitter() core.SshCExecutorEmitter        { return e.Emitter }
func (e *SshCExecutor) SetEmitter(emitter core.SshCExecutorEmitter) { e.Emitter = emitter }
func (s *SshCExecutor) GetClient() *ssh.Client                      { return s.Client }
func (s *SshCExecutor) GetSftpClient() *sftp.Client                 { return s.SftpClient }
func (s *SshCExecutor) GetEndpoint() string                         { return s.Endpoint }
func (s *SshCExecutor) GetHost() string                             { return s.Host }
func (s *SshCExecutor) GetPort() int                                { return s.Port }
func (s *SshCExecutor) GetUser() string                             { return s.User }
func (s *SshCExecutor) GetPass() string                             { return s.Pass }
func (s *SshCExecutor) GetPrivateKey() string                       { return s.PrivateKey }
func (s *SshCExecutor) GetPrivateKeyPass() string                   { return s.PrivateKeyPass }
func (s *SshCExecutor) GetConnProtocol() string                     { return s.ConnProtocol }
func (s *SshCExecutor) GetShowCmdsOutput() bool                     { return s.ShowCmdsOutput }
func (s *SshCExecutor) GetRuntimeCmdsOutput() bool                  { return s.RuntimeCmdsOutput }

func (s *SshCExecutor) RemoveSession(n string) error {
	session, err := s.GetSession(n)
	if err != nil {
		return err
	}

	session.Close()
	delete(s.Sessions, n)

	return nil
}

func (s *SshCExecutor) ResetSession(n string) (*core.SshCSession, error) {
	session, err := s.GetSession(n)
	if err != nil {
		return nil, err
	}

	session.Close()
	delete(s.Sessions, n)

	sNew, err := s.GetSession(n)
	if err != nil {
		return nil, err
	}

	sNew.Stdout = session.Stdout
	sNew.Stdin = session.Stdin
	sNew.Stderr = session.Stderr

	return sNew, nil
}

func (s *SshCExecutor) GetSession(n string) (*core.SshCSession, error) {
	if _, ok := s.Sessions[n]; ok {
		return s.Sessions[n], nil
	}

	if s.Client == nil {
		return nil, fmt.Errorf("SSH Client not initialized")
	}

	if len(s.Sessions) > 0 && s.CiscoDevice {
		return nil, fmt.Errorf("Cisco device supports only one session")
	}

	session, err := s.Client.NewSession()
	if err != nil {
		return nil, err
	}

	s.Sessions[n] = core.NewSshCSession(n, session)

	return s.Sessions[n], nil
}

func (s *SshCExecutor) GetShellSession(n, termType string, h, w int, echo bool) (*core.SshCSession, error) {
	session, err := s.GetSession(n)
	if err != nil {
		return nil, err
	}

	echoValue := uint32(0)
	if echo {
		echoValue = uint32(1)
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          echoValue, // disable echoing
		ssh.TTY_OP_OSPEED: s.TTYOpOSpeed,
		ssh.TTY_OP_ISPEED: s.TTYOpISpeed,
	}

	if err := session.RequestPty(termType, h, w, modes); err != nil {
		return nil, fmt.Errorf(
			"error on request pseudo terminal: %s", err.Error())
	}

	return session, nil
}

func (s *SshCExecutor) GetShellSessionWithTermSetup(n, termType string,
	stdin *os.File, stdout, stderr io.Writer) (*core.SshCSession, TermShellRestoreCb, error) {
	session, err := s.GetSession(n)
	if err != nil {
		return nil, nil, err
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          1, // disable echoing
		ssh.TTY_OP_OSPEED: s.TTYOpOSpeed,
		ssh.TTY_OP_ISPEED: s.TTYOpISpeed,
	}

	fd := int(stdin.Fd())

	w, h, err := terminal.GetSize(fd)
	if err != nil {
		return nil, nil, fmt.Errorf("error on retrieve terminal size: %s", err.Error())
	}

	state, err := terminal.MakeRaw(fd)
	if err != nil {
		return nil, nil, fmt.Errorf("error on terminal makeraw: %s", err.Error())
	}

	restoreCb := func() error {
		return terminal.Restore(fd, state)
	}

	if err = session.RequestPty(termType, h, w, modes); err != nil {
		return nil, nil, fmt.Errorf(
			"error on request pseudo terminal: %s", err.Error())
	}

	// set input and output
	session.Stdout = stdout
	session.Stdin = stdin
	session.Stderr = stderr

	return session, restoreCb, nil
}
