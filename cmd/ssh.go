package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

var sshCmd = &cobra.Command{
	Use:   "ssh [user][@target]",
	Short: "Shortcut to ssh into a node",
	Long: `Opens SSH connection with the OpenSSH Client to a node via the local proxy.

A device without an agent ("Local devices" groups) is reached by the server's
own SSH client instead, with the login the server keeps for you or one it asks
for. --save has the server keep it. Ctrl-] ends that session.`,
	Run: func(cmd *cobra.Command, args []string) {

		user := "root"
		givenUser := ""
		target := ""

		if len(args) == 1 {
			// parse user@target
			parts := strings.Split(args[0], "@")
			if parts[0] != "" {
				user, givenUser = parts[0], parts[0]
			}
			if len(parts) == 2 {
				target = parts[1]
			}
		}

		remoteport, _ := cmd.Flags().GetInt("port")

		nodeID, _ := cmd.Flags().GetString("nodeid")
		debug, _ := cmd.Flags().GetBool("debug")
		proxyMode, _ := cmd.Flags().GetBool("proxy")
		insecure, _ := cmd.Flags().GetBool("insecure")

		device := resolveDevice(nodeID, insecure, debug)
		if device.Local {
			keyFile, _ := cmd.Flags().GetString("key")
			save, _ := cmd.Flags().GetBool("save")
			switch {
			case proxyMode || target != "":
				fmt.Fprintln(os.Stderr, "This device has no agent: the server logs in to it itself, so --proxy and @target aren't available.")
				os.Exit(1)
			case cmd.Flags().Changed("port"):
				fmt.Fprintln(os.Stderr, "This device has no agent: the server uses the SSH port set on the device in the web UI, -p is ignored.")
			}
			err := meshcentral.StartWebSSH(meshcentral.WebSSH{
				NodeID:   device.Id,
				AskLogin: givenUser != "" || keyFile != "" || save,
				Login:    promptSSHLogin(givenUser, keyFile, save),
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "\r\n%v\r\n", err)
				os.Exit(1)
			}
			return
		}

		if device.Ports.SSH != 0 && target == "" && !cmd.Flags().Changed("port") {
			remoteport = device.Ports.SSH
		}
		route := meshcentral.Route{
			NodeID:     device.Id,
			Target:     target,
			RemotePort: remoteport,
		}

		if proxyMode {
			// Proxy mode: pipe stdin/stdout directly through WebSocket
			meshcentral.StartProxyRouter(&route)
		} else {
			// Interactive mode: start proxy on a random local port and launch SSH client
			if err := route.Start(); err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
			sshPort := route.LocalPort
			fmt.Printf("SSH into %s:%d via 127.0.0.1:%d\n", target, remoteport, sshPort)
			sshCmd := exec.Command("ssh", "-o", "ServerAliveInterval=60",
				"-o", "ServerAliveCountMax=3",
				"-o", "StrictHostKeyChecking=no",
				"-o", "UserKnownHostsFile=/dev/null",
				fmt.Sprintf("-p%d", sshPort), fmt.Sprintf("%s@127.0.0.1", user),
			)
			sshCmd.Stdout = os.Stdout
			sshCmd.Stderr = os.Stderr
			sshCmd.Stdin = os.Stdin
			err := sshCmd.Run()
			if err != nil {
				fmt.Printf("Unable to start SSH client: %v\n", err)
			}
		}
	},
}

// promptSSHLogin asks on the terminal for the login the server's SSH client
// uses: user if not given, and the password, or keyFile's passphrase.
func promptSSHLogin(user, keyFile string, save bool) func(meshcentral.SSHPrompt) (meshcentral.SSHLogin, bool) {
	return func(p meshcentral.SSHPrompt) (meshcentral.SSHLogin, bool) {
		if p.Passphrase {
			pass, ok := readSecret("Passphrase of the key the server keeps: ")
			return meshcentral.SSHLogin{Password: pass}, ok
		}
		l := meshcentral.SSHLogin{User: user, Save: save}
		if l.User == "" {
			fmt.Fprint(os.Stderr, "SSH user: ")
			if l.User = readLine(); l.User == "" {
				return l, false
			}
		}
		ok := false
		if keyFile != "" {
			key, err := os.ReadFile(keyFile)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return l, false
			}
			l.Key = string(key)
			l.Password, ok = readSecret("Key passphrase (empty for none): ")
		} else {
			l.Password, ok = readSecret(l.User + "'s password: ")
		}
		return l, ok
	}
}

// readLine reads a line of the terminal a byte at a time, leaving what
// follows it for the session.
func readLine() string {
	var b []byte
	c := make([]byte, 1)
	for {
		if n, err := os.Stdin.Read(c); n == 0 || err != nil || c[0] == '\n' {
			return strings.TrimSpace(string(b))
		}
		b = append(b, c[0])
	}
}

func readSecret(prompt string) (string, bool) {
	fmt.Fprint(os.Stderr, prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return string(b), err == nil
}

func init() {
	rootCmd.AddCommand(sshCmd)

	sshCmd.Flags().StringP("nodeid", "i", "", "Mesh Central Node ID")
	sshCmd.Flags().IntP("port", "p", 22, "Define the remote ssh port, by default the one set on the device in the web UI")
	sshCmd.Flags().BoolP("insecure", "k", false, "Skip TLS certificate verification (insecure, for testing only)")
	sshCmd.Flags().BoolP("debug", "", false, "Enable debug logging")
	sshCmd.Flags().BoolP("proxy", "", false, "Proxy mode for SSH ProxyCommand")
	sshCmd.Flags().String("key", "", "Device without an agent: log in with this private key file")
	sshCmd.Flags().Bool("save", false, "Device without an agent: the server keeps the login for your next sessions")
}
