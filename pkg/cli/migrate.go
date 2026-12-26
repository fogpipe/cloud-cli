package cli

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"

	"github.com/fogpipe/cloud-cli/internal/migrate"
)

var migrateCmd = &cobra.Command{
	Use:   "migrate [dir]",
	Short: "Carry an OpenTofu directory across the breaking releases since it was written",
	Long: `Rewrites the OpenTofu configuration in a directory (default: the current one)
for the provider this fpcloud is released with.

Where the directory stands is read from the fpcloud provider in .terraform.lock.hcl
and from its version constraint, whichever is newer. Every breaking release since
then that changed what a configuration says is applied in order: renamed resource
types, data sources and attributes, the references to them, and the values that
were respelled. A renamed resource gets a ` + "`moved`" + ` block from its old address, so its
state carries over and nothing is replaced. The provider's version constraint is
raised to this fpcloud's own version, keeping its operator.

The diff is printed. An attribute since removed is deleted where it is set, and
every place that set or referenced it is listed. Shell scripts, justfiles, Makefiles,
GitHub workflow files and TypeScript, JavaScript, Python and Go sources under the
directory that call a command or flag since removed are listed with what replaces
it, and are not rewritten.

Running it twice changes nothing the second time. Afterwards, run
` + "`tofu init -upgrade`" + ` to install the provider and relock it, then ` + "`tofu plan`" + `:
it should show no change.

--check changes nothing and exits 1 when a file would change or a script calls a
removed command.`,
	Example: `  fpcloud migrate infra
  fpcloud migrate --check`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := "."
		if len(args) == 1 {
			dir = args[0]
		}
		check, _ := cmd.Flags().GetBool("check")
		abs, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		res, err := migrate.Run(abs, migrate.Options{CLIVersion: releasedVersion(), Write: !check})
		if err != nil {
			return err
		}
		printMigration(cmd.OutOrStdout(), abs, res, check)
		if check && (len(res.Changes) > 0 || len(res.Findings) > 0) {
			return fmt.Errorf("%s needs migrating: run fpcloud migrate %s", dir, dir)
		}
		return nil
	},
}

func releasedVersion() string {
	tag := describeSuffix.ReplaceAllString(version, "")
	if !semver.IsValid(tag) {
		return ""
	}
	return tag
}

func printMigration(w io.Writer, dir string, res migrate.Result, check bool) {
	switch {
	case res.Stance == "":
		fmt.Fprintln(w, "No fpcloud provider version found in the lock file or a constraint; every migration is applied.")
	default:
		fmt.Fprintf(w, "Written for provider %s (from %s).\n", res.Stance, res.StanceSource)
	}
	if len(res.Applied) == 0 {
		fmt.Fprintln(w, "No breaking release since then changed the configuration.")
	}
	for _, m := range res.Applied {
		fmt.Fprintf(w, "Applying %s: %s.\n", m.Release, m.Summary)
	}
	if len(res.Applied) > 0 && releasedVersion() == "" {
		fmt.Fprintln(w, "This fpcloud is not a release build, so the provider's version constraint is left as it is.")
	}
	for _, c := range res.Changes {
		fmt.Fprintln(w)
		fmt.Fprint(w, migrate.Diff(c, dir))
	}
	for _, p := range res.Unread {
		rel, _ := filepath.Rel(dir, p)
		fmt.Fprintf(w, "\n%s is JSON configuration and was not read; change it by hand.\n", rel)
	}
	if len(res.Findings) > 0 {
		fmt.Fprintln(w, "\nThese name something that no longer exists; change them by hand:")
		for _, f := range res.Findings {
			rel, _ := filepath.Rel(dir, f.Path)
			if f.Replacement != "" {
				fmt.Fprintf(w, "  %s:%d: %s is now %s\n", rel, f.Line, f.Found, f.Replacement)
				continue
			}
			fmt.Fprintf(w, "  %s:%d: %s was removed in %s: %s\n", rel, f.Line, f.Found, f.Release, f.Note)
		}
	}
	if len(res.Changes) > 0 && !check {
		fmt.Fprintln(w, "\nNext: tofu init -upgrade, then tofu plan, which should show no change.")
	}
	if len(res.Changes) == 0 && len(res.Findings) == 0 {
		fmt.Fprintln(w, "Nothing to change.")
	}
}

func init() {
	migrateCmd.Flags().Bool("check", false, "Change nothing; exit 1 if anything would change")
	rootCmd.AddCommand(migrateCmd)
}
