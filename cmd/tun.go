/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/
package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	//loader "github.com/MottainaiCI/ssh-compose/pkg/loader"
	ssh_executor "github.com/MottainaiCI/ssh-compose/pkg/executor"
	loader "github.com/MottainaiCI/ssh-compose/pkg/loader"
	specs "github.com/MottainaiCI/ssh-compose/pkg/specs"

	"github.com/spf13/cobra"
)

func NewTunnelCommand(config *specs.SshComposeConfig) *cobra.Command {
	var cmd = &cobra.Command{
		Use:     "tunnel [remote]",
		Aliases: []string{"t", "tu"},
		Short:   "Open a tunnel to a remote.",
		Long: `Open a tunnel to a remote and keep it until the end of the command.

With tun_local_bind the SSH port of the remote is available on a local port
through the chain of hops.

With tun_socks_addr or --socks a local SOCKS5 server opens the connections of its
clients from the remote, with or without hops:

  ssh-compose tunnel mynode --socks 127.0.0.1:1080
  curl --proxy socks5h://127.0.0.1:1080 http://internal.example.org/
`,
		Run: func(cmd *cobra.Command, args []string) {
			// Create Instance also if not really used but
			// contains the right setup of the logger and the
			// load of the remotes.
			composer, err := loader.NewSshCInstance(config)
			if err != nil {
				fmt.Println("error on setup instance", err.Error())
				os.Exit(1)
			}

			remotes := composer.GetRemotes()
			logger := composer.GetLogger()

			remoteName := ""

			if len(args) == 0 && remotes.GetDefault() == "" {
				logger.Fatal("No remote selected or default remote configured.")
				os.Exit(1)
			}

			if len(args) > 0 {
				remoteName = args[0]
			} else {
				remoteName = remotes.GetDefault()
			}

			if !remotes.HasRemote(remoteName) {
				logger.Fatal(fmt.Sprintf("Remote %s not found.", remoteName))
			}

			remote := remotes.GetRemote(remoteName)

			socksAddr, _ := cmd.Flags().GetString("socks")
			if socksAddr == "" {
				socksAddr = remote.GetTunSocksAddr()
			}

			if socksAddr == "" {
				if !remote.GetTunLocalBind() {
					logger.Fatal(fmt.Sprintf(
						"Remote %s without tun_local_bind or tun_socks_addr option enabled.", remoteName))
				}

				if !remote.HasChain() {
					logger.Fatal(fmt.Sprintf("Remote %s without tunnel chain.", remoteName))
				}
			}

			executor, err := ssh_executor.NewSshCExecutorFromRemote(remoteName, remote)
			if err != nil {
				logger.Fatal("Error on create executor:" + err.Error() + "\n")
			}
			// Create the context used to manage
			// all SSL sessions.

			if socksAddr != "" {
				// The SOCKS connections are opened from the remote.
				if err = executor.Setup(); err != nil {
					logger.Fatal("Error on setup executor: " + err.Error() + "\n")
				}
				addr, err := executor.StartSocks(socksAddr,
					remote.GetTunSocksUser(), remote.GetTunSocksPass())
				if err != nil {
					executor.Close()
					logger.Fatal("Error on start SOCKS server: " + err.Error() + "\n")
				}
				logger.InfoC(fmt.Sprintf("[%s] SOCKS5 server available at %s.", remoteName, addr))
			} else {
				executor.Ctx, executor.Cancel = context.WithCancel(context.Background())

				_, err = executor.BuildChain()
				if err != nil {
					executor.Close()
					logger.Fatal("Error on setup SSL tunnels chain: " + err.Error() + "\n")
				}
			}

			// A tunnel without the SSH connection is useless: exit with an
			// error, so a supervisor can restart it.
			closed := make(chan error, 1)
			go func() { closed <- executor.Wait() }()

			// Manage dynamic resize of the window
			sigs := make(chan os.Signal, 1)
			signal.Notify(sigs, syscall.SIGINT)
			signal.Notify(sigs, syscall.SIGTERM)

			select {
			case sig := <-sigs:
				logger.DebugC(
					fmt.Sprintf("Received signal '%s'. Exiting", sig))
				executor.Close()
			case err := <-closed:
				executor.Close()
				logger.Fatal(fmt.Sprintf("[%s] SSH connection closed: %v", remoteName, err))
			}
		},
	}

	cmd.Flags().String("socks", "",
		"Local address (host:port) of the SOCKS5 server. Override the option tun_socks_addr.")

	return cmd
}
