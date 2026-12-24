package cmd

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/lexpaval/mesh-central-client-go/internal/config"
)

var profileCmd = &cobra.Command{
	Use:     "profile",
	Aliases: []string{"p"},
	Short:   "Manage local profiles",
	Long:    ``,
}

var profileDefaultCmd = &cobra.Command{
	Use:     "default",
	Aliases: []string{"switch", "d"},
	Short:   "Set a new default profile",
	Long:    ``,
	Run: func(cmd *cobra.Command, args []string) {
		err := config.SetDefaultProfile(args[0], true)
		if err != nil {
			pExit("Failed to switch profile:", err)
		}
		pterm.Info.Println("Switched default profile to: ", args[0])
	},
}

var profileListCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List all profiles",
	Long:    ``,
	Run: func(cmd *cobra.Command, args []string) {
		printProfileTable(config.GetProfiles())
	},
}

var profileRmCmd = &cobra.Command{
	Use:     "rm",
	Aliases: []string{"remove", "delete"},
	Short:   "Remove a profile",
	Long:    ``,
	Run: func(cmd *cobra.Command, args []string) {
		config.RemoveProfile(args[0])
		pterm.Info.Println("Removed profile: ", args[0])
	},
}

var profileKeyCmd = &cobra.Command{
	Use:   "key <profile>",
	Short: "Set the server's URL login key (loginKey)",
	Long:  `Asks for the login key, or reads it from standard input when that isn't a terminal.`,
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		p, ok := config.GetProfile(args[0])
		if !ok {
			pExit("Failed to set login key:", &config.ProfileNotFoundError{Name: args[0]})
		}
		if remove, _ := cmd.Flags().GetBool("remove"); remove {
			pExit("Failed to remove login key:", p.SetLoginKey(""))
			pterm.Info.Println("Removed login key of profile: ", args[0])
			return
		}
		key, err := askSecret("Login key")
		pExit("Failed to set login key:", err)
		pExit("Failed to set login key:", p.SetLoginKey(key))
		pterm.Info.Println("Updated login key of profile: ", args[0])
	},
}

var profileAddCmd = &cobra.Command{
	Use:     "add",
	Aliases: []string{"a", "create"},
	Short:   "Add a new profile",
	Long:    ``,
	Run: func(cmd *cobra.Command, args []string) {
		name, _ := cmd.Flags().GetString("name")
		server, _ := cmd.Flags().GetString("server")
		username, _ := cmd.Flags().GetString("username")
		password, _ := cmd.Flags().GetString("password")
		isDefault, _ := cmd.Flags().GetBool("default")
		sso, _ := cmd.Flags().GetBool("sso")
		description, _ := cmd.Flags().GetString("description")
		if !sso && username == "" {
			pExit("Failed to add profile:", errors.New("--username is required without --sso"))
		}
		var err error
		if !sso && password == "" {
			password, err = askSecret("Password")
			pExit("Failed to add profile:", err)
		}
		loginKey := ""
		if ask, _ := cmd.Flags().GetBool("login-key"); ask {
			loginKey, err = askSecret("Login key")
			pExit("Failed to add profile:", err)
		}

		p, err := config.AddProfile(config.Profile{Name: name, Server: server, Username: username, SSO: sso, LoginKey: loginKey, Description: description}, password, isDefault)
		pExit("Failed to add profile:", err)

		printProfileTable([]config.Profile{*p})
	},
}

func init() {
	rootCmd.AddCommand(profileCmd)

	profileCmd.AddCommand(profileDefaultCmd)
	profileCmd.AddCommand(profileListCmd)
	profileCmd.AddCommand(profileAddCmd)
	profileCmd.AddCommand(profileRmCmd)
	profileCmd.AddCommand(profileKeyCmd)

	profileAddCmd.Flags().StringP("name", "n", "", "The name of the profile to add")
	profileAddCmd.Flags().BoolP("default", "d", false, "Set this profile as the default profile")
	profileAddCmd.Flags().StringP("server", "s", "", "Mesh Central Server URL")
	profileAddCmd.Flags().StringP("username", "u", "", "Mesh Central Username")
	profileAddCmd.Flags().StringP("password", "p", "", "Mesh Central Password, asked for when left out (safer: arguments show in the shell history and process list)")
	profileAddCmd.Flags().String("description", "", "A short description of the profile")
	profileAddCmd.Flags().Bool("sso", false, "Log in through the web UI's single sign-on (OIDC) instead of a password")
	profileAddCmd.Flags().Bool("login-key", false, "Ask for the server's URL login key, the ?key= in the web UI's address")
	profileAddCmd.MarkFlagRequired("name")
	profileAddCmd.MarkFlagRequired("server")

	profileKeyCmd.Flags().Bool("remove", false, "Remove the login key")
}

// askSecret asks for a secret without showing it. When standard input isn't
// a terminal it's the next line there, for scripts and password managers.
func askSecret(label string) (string, error) {
	var secret string
	if term.IsTerminal(int(os.Stdin.Fd())) {
		secret, _ = readSecret(label + ": ")
		secret = strings.TrimSpace(secret)
	} else {
		secret = readLine()
	}
	if secret == "" {
		return "", fmt.Errorf("no %s given", strings.ToLower(label))
	}
	return secret, nil
}

func printProfileTable(profiles []config.Profile) {
	// print profiles in a table
	profileData := [][]string{}

	// add header
	profileData = append(profileData, []string{"Name", "Server", "Username", "SSO", "IsDefault", "Description"})

	// add profile data
	for _, p := range profiles {
		d := config.GetDefaultProfileName()
		/*isDefault := "false"
		if strings.Compare(p.Name, d) == 0 {
			isDefault = "true"
			}*/

		profileData = append(
			profileData,
			[]string{
				p.Name,
				p.Server,
				p.Username,
				strconv.FormatBool(p.SSO),
				strconv.FormatBool((strings.Compare(p.Name, d) == 0)),
				p.Description,
			},
		)
	}
	pterm.DefaultTable.WithHasHeader().WithBoxed().WithData(profileData).Render()
}
