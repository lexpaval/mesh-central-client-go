package cmd

import (
	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
	"github.com/spf13/cobra"
)

var shellCmd = &cobra.Command{
	Use:   "shell",
	Short: "Opens a root shell directly to the node",
	Long:  ``,
	Run: func(cmd *cobra.Command, args []string) {

		nodeID, _ := cmd.Flags().GetString("nodeid")
		debug, _ := cmd.Flags().GetBool("debug")
		powershell, _ := cmd.Flags().GetBool("powershell")
		insecure, _ := cmd.Flags().GetBool("insecure")
		ask, _ := cmd.Flags().GetBool("ask")

		nodeID = resolveNodeID(nodeID, insecure, debug)

		// open shell
		protocol := 1
		if powershell {
			protocol = 6
		}
		meshcentral.StartShell(nodeID, protocol, ask)

		meshcentral.StopSocket()

	},
}

func init() {
	rootCmd.AddCommand(shellCmd)

	shellCmd.Flags().StringP("nodeid", "i", "", "Mesh Central Node ID")
	shellCmd.Flags().BoolP("insecure", "k", false, "Skip TLS certificate verification (insecure, for testing only)")
	shellCmd.Flags().BoolP("debug", "", false, "Enable debug logging")
	shellCmd.Flags().BoolP("powershell", "p", false, "Use powershell instead of cmd.exe (windows agents only")
	shellCmd.Flags().Bool("ask", false, "Ask the device's user to allow access first")
}
