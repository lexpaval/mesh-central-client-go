package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
	"rsc.io/qr"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

var agentCmd = &cobra.Command{
	Use:   "agent windows|linux|binary|macos|mobile|assistant",
	Short: "Add a device to a group: get its mesh agent or install command",
	Long: `Gets what adds a device to a device group, as the web UI's Add Agent does.

  linux      prints the command to run as root on the device (Linux and BSD)
  windows    downloads the agent, --arch x64 (default), x86 or arm64
  binary     downloads the single binary agent for Linux, BSD or macOS, --arch
             linux-x64 (default) or another of --arch list; --command prints the
             wget command that downloads it on the device instead
  macos      downloads the agent installer, --arch universal (default), arm64 or x64
  mobile     prints the QR code to scan with the MeshAgent app, and its APK's link
  assistant  downloads MeshCentral Assistant for Windows

--uninstall gets what removes the agent instead. Downloads are saved in the
current folder under the server's file name, or to -o; --link prints the URL
to send to whoever installs it instead.

--type sets how it installs: for windows and binary both (default), background or
interactive; for assistant app-on-request (default), app-always,
tray-on-request, tray-always or tray-monitor.`,
	Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
	ValidArgs: []string{"windows", "linux", "binary", "macos", "mobile", "assistant"},
	Run: func(cmd *cobra.Command, args []string) {
		flags := cmd.Flags()
		group, _ := flags.GetString("group")
		arch, _ := flags.GetString("arch")
		typ, _ := flags.GetString("type")
		uninstall, _ := flags.GetBool("uninstall")
		link, _ := flags.GetBool("link")
		command, _ := flags.GetBool("command")
		output, _ := flags.GetString("output")
		insecure, _ := flags.GetBool("insecure")
		debug, _ := flags.GetBool("debug")

		if arch == "list" {
			for _, p := range meshcentral.BinaryPlatforms {
				fmt.Printf("%-20s %s\n", p.Key, p.Name)
			}
			return
		}
		connect(insecure, debug)
		defer meshcentral.StopSocket()
		if err := runAgent(args[0], group, arch, typ, uninstall, link, command, output); err != nil {
			fmt.Fprintln(os.Stderr, err)
			meshcentral.StopSocket()
			os.Exit(1)
		}
	},
}

func runAgent(osName, group, arch, typ string, uninstall, link, command bool, output string) error {
	g, err := pickGroup(group)
	if err != nil {
		return err
	}
	a := meshcentral.NewAgentInstall(g)

	var f meshcentral.AgentFile
	switch osName {
	case "linux":
		fmt.Println(a.LinuxCommand(uninstall))
		fmt.Fprintln(os.Stderr, `Run it on the device, root credentials are needed. For BSD run "pkg install wget sudo bash" first.`)
		return nil
	case "mobile":
		if uninstall {
			return errors.New("mobile agents are removed on the device")
		}
		if !a.Mobile() {
			return errors.New("the server doesn't take mobile agents (LAN only mode)")
		}
		code, err := qr.Encode(a.MobileCode(), qr.M)
		if err != nil {
			return err
		}
		printQR(code)
		fmt.Println("Scan it with the MeshAgent app (Google Play, Amazon Appstore) or the APK:", a.Link(a.APK()))
		return nil
	case "binary":
		flags, ok := installFlags[typ]
		i := slices.IndexFunc(meshcentral.BinaryPlatforms, func(p meshcentral.BinaryPlatform) bool { return p.Key == cmp.Or(arch, "linux-x64") })
		if !ok || i < 0 || uninstall {
			return fmt.Errorf("binary takes --arch linux-x64 or another of --arch list, and --type both, background or interactive")
		}
		f = a.Binary(meshcentral.BinaryPlatforms[i], flags)
		if command {
			fmt.Println(a.BinaryCommand(f))
			fmt.Fprintln(os.Stderr, meshcentral.BinaryInstructions)
			return nil
		}
	case "windows":
		flags, ok := installFlags[typ]
		i := slices.Index([]string{"x64", "x86", "arm64"}, cmp.Or(arch, "x64"))
		if !ok || i < 0 {
			return fmt.Errorf("windows takes --arch x64, x86 or arm64 and --type both, background or interactive")
		}
		f = a.Windows(flags)[i]
		if uninstall {
			fmt.Fprintln(os.Stderr, `Run it on the device and click "Uninstall".`)
		}
	case "macos":
		i := slices.Index([]string{"universal", "arm64", "x64"}, cmp.Or(arch, "universal"))
		if i < 0 || typ != "" {
			return fmt.Errorf("macos takes --arch universal, arm64 or x64")
		}
		f = a.MacOS()[i]
		if uninstall {
			f = a.MacOSUninstall()
			fmt.Fprintln(os.Stderr, `Extract it on the device, then right-click "Uninstall.command" and select "Open".`)
		}
	case "assistant":
		ac, ok := map[string]int{"": meshcentral.AssistantAppOnRequest, "app-on-request": meshcentral.AssistantAppOnRequest,
			"app-always": meshcentral.AssistantAppAlways, "tray-on-request": meshcentral.AssistantTrayOnRequest,
			"tray-always": meshcentral.AssistantTrayAlways, "tray-monitor": meshcentral.AssistantTrayMonitor}[typ]
		if !ok || arch != "" || uninstall {
			return fmt.Errorf("assistant takes --type app-on-request, app-always, tray-on-request, tray-always or tray-monitor")
		}
		f = a.Assistant(ac)
	default:
		return fmt.Errorf("unknown system %q, it's windows, linux, macos, mobile or assistant", osName)
	}
	if link {
		fmt.Println(a.Link(f))
		return nil
	}
	if err := saveAgent(a, f, output); err != nil {
		return err
	}
	if osName == "binary" {
		fmt.Fprintln(os.Stderr, meshcentral.BinaryInstructions)
	}
	return nil
}

// installFlags are --type's install types of the agent.
var installFlags = map[string]int{"": meshcentral.InstallBoth, "both": meshcentral.InstallBoth,
	"background": meshcentral.InstallBackground, "interactive": meshcentral.InstallInteractive}

// pickGroup finds the agent group named, or with the ID, s, or asks for one
// when s is empty.
func pickGroup(s string) (meshcentral.Group, error) {
	all, err := meshcentral.QueryGroups()
	if err != nil {
		return meshcentral.Group{}, err
	}
	var groups []meshcentral.Group
	for _, g := range all {
		if g.Type == meshcentral.GroupAgent {
			groups = append(groups, g)
		}
	}
	if len(groups) == 0 {
		return meshcentral.Group{}, errors.New("there's no device group for agents, create one in the web UI")
	}
	slices.SortFunc(groups, func(a, b meshcentral.Group) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	if s == "" {
		names := make([]string, len(groups))
		for i, g := range groups {
			names[i] = g.Name
		}
		pick, err := pterm.DefaultInteractiveSelect.WithOptions(names).WithDefaultText("Device group").Show()
		if err != nil {
			return meshcentral.Group{}, err
		}
		return groups[slices.Index(names, pick)], nil
	}
	var found []meshcentral.Group
	for _, g := range groups {
		if g.ID == s || strings.TrimPrefix(g.ID, "mesh//") == s || strings.EqualFold(g.Name, s) {
			found = append(found, g)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return meshcentral.Group{}, fmt.Errorf("no agent device group is named %q or has that ID", s)
	default:
		return meshcentral.Group{}, fmt.Errorf("%d groups are named %q, give its ID", len(found), s)
	}
}

// saveAgent downloads f to output: a file, a folder to save it in under the
// server's name, or the current folder when empty.
func saveAgent(a meshcentral.AgentInstall, f meshcentral.AgentFile, output string) error {
	body, name, size, err := a.OpenAgentFile(context.Background(), f)
	if err != nil {
		return err
	}
	path := name
	if output != "" {
		path = output
		if st, err := os.Stat(output); err == nil && st.IsDir() {
			path = filepath.Join(output, name)
		}
	}
	line := newTransferLine(filepath.Base(path), size)
	err = meshcentral.SaveAgentFile(body, path, size, line.update)
	line.done(err == nil)
	if err != nil {
		return fmt.Errorf("unable to save %s: %w", f.Name, err)
	}
	fmt.Fprintln(os.Stderr, "Saved", path)
	return nil
}

// printQR draws code with half blocks, two modules a line, black on white
// whatever the terminal's colors, with the quiet zone around it.
func printQR(code *qr.Code) {
	const quiet = 4
	var b strings.Builder
	for y := -quiet; y < code.Size+quiet; y += 2 {
		b.WriteString("\x1b[30;107m")
		for x := -quiet; x < code.Size+quiet; x++ {
			b.WriteString([]string{" ", "▀", "▄", "█"}[btoi(code.Black(x, y))|btoi(code.Black(x, y+1))<<1])
		}
		b.WriteString("\x1b[0m\n")
	}
	fmt.Print(b.String())
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func init() {
	rootCmd.AddCommand(agentCmd)
	agentCmd.Flags().StringP("group", "g", "", "Device group name or ID, asked for when omitted")
	agentCmd.Flags().String("arch", "", "windows: x64, x86 or arm64; macos: universal, arm64 or x64; binary: see --arch list")
	agentCmd.Flags().String("type", "", "windows and binary: both, background or interactive; assistant: app-on-request, app-always, tray-on-request, tray-always or tray-monitor")
	agentCmd.Flags().Bool("uninstall", false, "Get what removes the agent instead")
	agentCmd.Flags().Bool("link", false, "Print the download URL instead of downloading")
	agentCmd.Flags().Bool("command", false, "binary: print the wget command that downloads it on the device")
	agentCmd.Flags().StringP("output", "o", "", "File or folder to save the download to")
	agentCmd.Flags().BoolP("insecure", "k", false, "Skip TLS certificate verification (insecure, for testing only)")
	agentCmd.Flags().BoolP("debug", "", false, "Enable debug logging")
}
