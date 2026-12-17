package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"github.com/fogpipe/cloud-cli/pkg/client"
)

var signInMethodCmd = &cobra.Command{
	Use:   "sign-in-method",
	Short: "List, add and remove the ways you sign in",
	Long: `How you sign in to Fogpipe Cloud: your password, passkeys, authenticator
app and security keys, as the identity provider holds them.

` + "`add`" + ` opens the identity provider's page for the method in your browser. It
asks you to sign in first, and returns you to the console when you are done.
` + "`remove`" + ` asks you to sign in again in the browser when your last sign-in was
more than a few minutes ago.

A password or an external sign-in is never removed here, nor the last method you
can sign in with, nor the last second factor when your organization requires one.`,
}

var signInMethodListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the ways you sign in",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		sec, err := getClient().AuthSecurity(cmd.Context())
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			return renderData(sec)
		}
		rows := [][]string{}
		for _, m := range sec.Methods {
			rows = append(rows, []string{m.Kind, orDefault(m.ID, "-"), orDefault(m.Name, "-"), yesNo(m.Removable)})
		}
		renderTable([]string{"KIND", "ID", "NAME", "REMOVABLE"}, rows)
		fmt.Println(mutedStyle.Render("Second factor: " + sec.MFA))
		if kinds := additionKinds(sec.Add); len(kinds) > 0 {
			fmt.Println(mutedStyle.Render("Add one with `fpcloud sign-in-method add <" + strings.Join(kinds, "|") + ">`"))
		}
		return nil
	},
}

var signInMethodAddCmd = &cobra.Command{
	Use:   "add <kind>",
	Short: "Add a way to sign in, in your browser",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		sec, err := getClient().AuthSecurity(cmd.Context())
		if err != nil {
			return err
		}
		i := slices.IndexFunc(sec.Add, func(a client.SignInAddition) bool { return a.Kind == args[0] })
		if i < 0 {
			return fmt.Errorf("%q is not a kind you can add; you can add %s", args[0], strings.Join(additionKinds(sec.Add), ", "))
		}
		fmt.Println("Opening your browser to add it…")
		fmt.Println(mutedStyle.Render("  If it doesn't open, visit:\n  " + sec.Add[i].URL))
		_ = openBrowser(sec.Add[i].URL)
		return nil
	},
}

var signInMethodRemoveCmd = &cobra.Command{
	Use:   "remove <kind> [id]",
	Short: "Remove a way to sign in",
	Long: `Remove one of your sign-in methods. A passkey or a security key is named by
the ID ` + "`fpcloud sign-in-method list`" + ` shows; any other kind needs none.

When your last sign-in was more than a few minutes ago, the browser opens for
you to sign in again first.`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		kind, id := args[0], ""
		if len(args) == 2 {
			id = args[1]
		}
		err := getClient().RemoveSignInMethod(cmd.Context(), kind, id)
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.Code == "REAUTHENTICATION_REQUIRED" {
			if err := freshLogin(cmd.Context()); err != nil {
				return err
			}
			err = getClient().RemoveSignInMethod(cmd.Context(), kind, id)
		}
		if err != nil {
			return err
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") + " Removed " + strings.TrimSpace(kind+" "+id) + ".",
		))
		return nil
	},
}

// freshLogin signs the person in again in the browser, asking the identity
// provider for a new sign-in rather than the session it already holds, as the
// same account.
func freshLogin(ctx context.Context) error {
	account := ""
	if tok, err := loadToken(); err == nil {
		account = emailFromIDToken(tok.IDToken)
	}
	fmt.Fprintln(os.Stderr, "This needs a recent sign-in.")
	return runLogin(ctx, os.Stderr, 0, account, true)
}

func additionKinds(add []client.SignInAddition) []string {
	kinds := []string{}
	for _, a := range add {
		kinds = append(kinds, a.Kind)
	}
	return kinds
}

// methodKinds names each kind of method once, in the order they are held.
func methodKinds(methods []client.SignInMethod) []string {
	kinds := []string{}
	for _, m := range methods {
		if !slices.Contains(kinds, m.Kind) {
			kinds = append(kinds, m.Kind)
		}
	}
	return kinds
}

func init() {
	signInMethodCmd.AddCommand(signInMethodListCmd, signInMethodAddCmd, signInMethodRemoveCmd)
	rootCmd.AddCommand(signInMethodCmd)
}
