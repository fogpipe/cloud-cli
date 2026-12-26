package cli

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/fogpipe/cloud-cli/pkg/client"
	"github.com/spf13/cobra"
)

var projectCmd = &cobra.Command{
	Use:     "project",
	Aliases: []string{"projects"},
	Short:   "Manage projects",
}

var projectCreateCmd = &cobra.Command{
	Use:   "create [name]",
	Short: "Create a new project",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := ""
		if len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			if err := requirePrompt("give the project a name: fpcloud project create <name>"); err != nil {
				return err
			}
			form := huh.NewForm(
				huh.NewGroup(
					huh.NewInput().Title("Project name").Value(&name).Validate(func(s string) error {
						if s == "" {
							return fmt.Errorf("name is required")
						}
						return nil
					}),
				),
			)
			if err := form.Run(); err != nil {
				return err
			}
		}

		c := getClient()
		outputFormat := rootCmd.Flag("output").Value.String()

		var project *client.Project
		var err error
		egress, _ := cmd.Flags().GetString("egress")
		orgID, _ := cmd.Flags().GetString("org")
		req := client.CreateProjectRequest{
			Name:   name,
			Egress: egress,
		}
		action := func() {
			if orgID != "" {
				project, err = c.CreateProjectInOrg(context.Background(), orgID, req)
			} else {
				project, err = c.CreateProject(context.Background(), req)
			}
		}

		if !isStructured(outputFormat) {
			withSpinner("Creating project...", action)
		} else {
			action()
		}
		if err != nil {
			return err
		}

		setAsCurrent, _ := cmd.Flags().GetBool("use")
		if setAsCurrent {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			if err := setContextProject(cmd.Context(), cfg, project); err != nil {
				return err
			}
			if err := saveConfig(cfg); err != nil {
				return err
			}
		}

		if isStructured(outputFormat) {
			return renderData(project)
		}

		fmt.Println(renderInfoBox("Project Created", [][]string{
			{"ID", mutedStyle.Render(project.ID)},
			{"Name", project.Name},
			{"Display Name", project.DisplayName},
			{"Egress", egressLabel(project.Egress)},
			{"Created", project.CreatedAt.Format("2006-01-02 15:04:05")},
		}))
		printEgressNote(project.Egress)
		return nil
	},
}

var projectListCmd = &cobra.Command{
	Use:     "list",
	Short:   "List all projects",
	Aliases: []string{"ls"},
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		c := getClient()

		// Scope to the selected org (--org / `org switch`), falling back to the
		// caller's default org. To see another org's projects, switch orgs.
		orgRef := rootCmd.Flag("org").Value.String()
		orgName := ""
		if orgRef == "" {
			me, err := c.GetMe(ctx)
			if err != nil {
				return err
			}
			if me.Organization == nil {
				return fmt.Errorf("no organization selected; run 'fpcloud switch' or pass --org")
			}
			orgRef = me.Organization.ID
			orgName = me.Organization.DisplayName
		}

		projects, err := c.ListProjectsInOrg(ctx, orgRef)
		if err != nil {
			return err
		}

		// Show the scoped org once as context rather than on every row.
		if !isStructured(rootCmd.Flag("output").Value.String()) {
			if orgName == "" {
				if org, gerr := c.GetOrg(ctx, orgRef); gerr == nil {
					orgName = org.DisplayName
				} else {
					orgName = orgRef
				}
			}
			fmt.Println(mutedStyle.Render("Organization: " + orgName))
		}

		// The APPS column is a table-only concern; fetch per-project apps
		// concurrently so we don't serialize N round-trips. With --apps we show
		// the app names, otherwise just the count. Structured output returns the
		// raw project objects untouched.
		showNames, _ := cmd.Flags().GetBool("apps")
		appCells := make([]string, len(projects))
		if !isStructured(rootCmd.Flag("output").Value.String()) {
			var wg sync.WaitGroup
			for i, p := range projects {
				wg.Add(1)
				go func(i int, id string) {
					defer wg.Done()
					apps, err := c.ListApps(ctx, id)
					if err != nil {
						appCells[i] = "?"
						return
					}
					if showNames {
						names := make([]string, len(apps))
						for j, a := range apps {
							names[j] = a.Name
						}
						appCells[i] = strings.Join(names, "\n")
						if len(apps) == 0 {
							appCells[i] = mutedStyle.Render("—")
						}
						return
					}
					appCells[i] = strconv.Itoa(len(apps))
				}(i, p.ID)
			}
			wg.Wait()
		}

		current := rootCmd.Flag("project").Value.String()
		rows := make([][]string, len(projects))
		for i, p := range projects {
			marker := " "
			if current != "" && (current == p.ID || current == p.Name) {
				marker = "*"
			}
			rows[i] = []string{marker, p.Name, appCells[i], egressLabel(p.Egress), p.CreatedAt.Format("2006-01-02 15:04:05")}
		}
		render([]string{"", "NAME", "APPS", "EGRESS", "CREATED"}, rows, projects)
		return nil
	},
}

// egressLabel renders a project's egress mode in a human-friendly form.
func egressLabel(e string) string {
	switch e {
	case "all":
		return "all (open, except tcp 25)"
	case "https":
		return "https (443 only)"
	case "restricted", "":
		return "restricted"
	default:
		return e
	}
}

// egressNote states what the platform refuses on top of the project's own
// egress policy, and is empty unless that changes what the mode means. Only
// "all" claims the port: the tighter modes deny 25 themselves, so naming the
// platform's own deny there would describe a bound that is not the binding one.
// See docs/projects-and-access.md.
func printEgressNote(e string) {
	if note := egressNote(e); note != "" {
		fmt.Println(mutedStyle.Render(note))
	}
}

func egressNote(e string) string {
	if e != "all" {
		return ""
	}
	return "tcp 25 is refused on every mode — send mail through a relay on 587 or 465"
}

var projectGetCmd = &cobra.Command{
	Use:   "get <name>",
	Short: "Show project details",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		project, err := resolveProjectRef(cmd.Context(), args[0])
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(project)
		}

		fmt.Println(renderInfoBox("Project Details", [][]string{
			{"ID", mutedStyle.Render(project.ID)},
			{"Name", project.Name},
			{"Display Name", project.DisplayName},
			{"Egress", egressLabel(project.Egress)},
			{"Created", project.CreatedAt.Format("2006-01-02 15:04:05")},
			{"Updated", project.UpdatedAt.Format("2006-01-02 15:04:05")},
		}))
		printEgressNote(project.Egress)
		return nil
	},
}

var projectUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Update a project's display name or egress mode",
	Long: `Update a project in place.

  --display-name  Change the project's cosmetic display name. The frozen name
                  (which anchors the namespace and registry path) is untouched.
  --egress        Egress policy: 'restricted' (no internet; the platform's own API and S3 endpoint only), 'https' (443 only), or 'all' (the internet on any port but 25)
                  (open, except TCP 25 — mail goes through a relay on 587 or
                  465, never direct to MX).

Resource caps (ADR-035) are set by the platform operator, not here.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		egress, _ := cmd.Flags().GetString("egress")
		displayName, _ := cmd.Flags().GetString("display-name")
		if displayName == "" && egress == "" {
			return fmt.Errorf("one of --display-name or --egress (restricted, https, all) is required")
		}

		c := getClient()
		target, err := resolveProjectRef(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		var project *client.Project
		action := func() {
			if displayName != "" {
				project, err = c.UpdateProjectDisplayName(cmd.Context(), target.ID, displayName)
			} else {
				project, err = c.UpdateProjectEgress(cmd.Context(), target.ID, egress)
			}
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		if !isStructured(outputFormat) {
			withSpinner("Updating project...", action)
		} else {
			action()
		}
		if err != nil {
			return err
		}

		if isStructured(outputFormat) {
			return renderData(project)
		}

		fmt.Println(renderInfoBox("Project Updated", [][]string{
			{"Name", project.Name},
			{"Display Name", project.DisplayName},
			{"Egress", egressLabel(project.Egress)},
		}))
		printEgressNote(project.Egress)
		return nil
	},
}

var projectDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a project",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		project, err := resolveProjectRef(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		label := projectLabel(cmd.Context(), project)
		yes, _ := cmd.Flags().GetBool("yes")
		if !yes {
			ok, err := confirm(
				fmt.Sprintf("Delete project %s?", label),
				"Deletes its apps, Postgres instances, and its buckets INCLUDING every object in them\n"+
					"(website files included), plus the backups of its instances.\n"+
					"This action cannot be undone.",
				"Yes, delete")
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}

		c := getClient()
		if _, err := c.DeleteProject(cmd.Context(), project.ID); err != nil {
			return err
		}

		// The API accepts the delete and tears the project down behind it. The
		// project is already out of every list and refuses writes, so this
		// returns: the one thing still held is the name, and a create under it
		// is refused, saying so, until the teardown has finished.
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Project %s is being deleted. Its name is free again once the teardown finishes.", label),
		))
		return nil
	},
}

var projectMoveCmd = &cobra.Command{
	Use:   "move <name>",
	Short: "Re-home a project into its org-prefixed namespace",
	Long: "Reconciles the project into <org-short-id>-<name> and redeploys its apps.\n" +
		"Stateful data (instances, PVCs) is NOT migrated — back it up and restore\n" +
		"separately, then re-run with --force.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		force, _ := cmd.Flags().GetBool("force")
		project, err := resolveProjectRef(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		yes, _ := cmd.Flags().GetBool("yes")
		if !yes {
			ok, err := confirm(
				fmt.Sprintf("Move project %s to its org-prefixed namespace?", projectLabel(cmd.Context(), project)),
				"Recreates the namespace and redeploys apps (brief downtime).",
				"Yes, move")
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}
		c := getClient()
		res, err := c.MoveProject(cmd.Context(), project.ID, force)
		if err != nil {
			return err
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Project %q moved to namespace %q.", res.Project.Name, res.Project.Namespace),
		))
		for _, w := range res.Warnings {
			fmt.Println(mutedStyle.Render("  ! " + w))
		}
		return nil
	},
}

var projectSwitchCmd = &cobra.Command{
	Use:   "switch [name]",
	Short: "Switch the current project within the current organization",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		c := getClient()

		// Scope to the selected org (--org / `org switch`), falling back to
		// the caller's default org — same as `project list`.
		orgRef := rootCmd.Flag("org").Value.String()
		if orgRef == "" {
			me, err := c.GetMe(ctx)
			if err != nil {
				return err
			}
			if me.Organization == nil {
				return fmt.Errorf("no organization selected; run 'fpcloud switch' or pass --org")
			}
			orgRef = me.Organization.ID
		}

		projects, err := c.ListProjectsInOrg(ctx, orgRef)
		if err != nil {
			return err
		}
		if len(projects) == 0 {
			fmt.Println(mutedStyle.Render("No projects found."))
			return nil
		}

		name := ""
		var chosen *client.Project
		if len(args) > 0 {
			// Validate the requested project exists in this org rather than
			// silently persisting a typo that only fails on the next command.
			name = args[0]
			for _, p := range projects {
				if p.Name == name {
					chosen = p
					break
				}
			}
			if chosen == nil {
				return fmt.Errorf("no project %q in this organization; run 'fpcloud project list'", name)
			}
		} else {
			name, err = pickProject(projects)
			if err != nil {
				return err
			}
			if name == "" {
				fmt.Println(mutedStyle.Render("Aborted."))
				return nil
			}
		}

		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		if chosen == nil {
			for _, p := range projects {
				if p.Name == name {
					chosen = p
				}
			}
		}
		if chosen == nil {
			return fmt.Errorf("no project %q in this organization", name)
		}
		if err := setContextProject(ctx, cfg, chosen); err != nil {
			return err
		}
		if err := saveConfig(cfg); err != nil {
			return err
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Current project set to %q.", name),
		))
		return nil
	},
}

// pickProject prompts the user to choose a project, returning its name (or ""
// if cancelled). It uses fzf when available, falling back to a huh select.
func pickProject(projects []*client.Project) (string, error) {
	// Before the fzf branch: fzf draws on the terminal too, so neither picker
	// has anything to draw on.
	if err := requirePrompt("name the project: fpcloud switch <org> <project>"); err != nil {
		return "", err
	}
	if fzf, err := exec.LookPath("fzf"); err == nil {
		return pickProjectFzf(fzf, projects)
	}

	width := 0
	for _, p := range projects {
		if len(p.Name) > width {
			width = len(p.Name)
		}
	}
	options := make([]huh.Option[string], len(projects))
	for i, p := range projects {
		// Padded to the longest name so the second column lines up.
		label := fmt.Sprintf("%-*s", width, p.Name)
		label += "  " + mutedStyle.Render(egressLabel(p.Egress))
		options[i] = huh.NewOption(label, p.Name)
	}
	var selected string
	err := huh.NewSelect[string]().
		Title("Select a project").
		Options(options...).
		Value(&selected).
		Run()
	if err != nil {
		if err == huh.ErrUserAborted {
			return "", nil
		}
		return "", err
	}
	return selected, nil
}

func pickProjectFzf(fzf string, projects []*client.Project) (string, error) {
	width := 0
	for _, p := range projects {
		if len(p.Name) > width {
			width = len(p.Name)
		}
	}
	rows := make([]string, len(projects))
	for i, p := range projects {
		// Padded to the longest name so the second column lines up. The row is
		// display only — fzfPick resolves the choice by index.
		rows[i] = fmt.Sprintf("%-*s\t%s", width, p.Name, egressLabel(p.Egress))
	}
	i, ok, err := fzfPick(fzf, "project> ", "Select a project", rows)
	if err != nil || !ok {
		return "", err
	}
	return projects[i].Name, nil
}

func init() {
	projectCreateCmd.Flags().Bool("use", true, "Set as current project after creation (pass --use=false to skip)")
	projectCreateCmd.Flags().String("egress", "restricted", "Egress policy: 'restricted' (default: no internet, the platform's own API and S3 endpoint only), 'https' (443 only), or 'all' (the internet on any port but tcp 25; inside the platform the same as restricted)")
	projectUpdateCmd.Flags().String("display-name", "", "New cosmetic display name (the frozen project name is unchanged)")
	projectUpdateCmd.Flags().String("egress", "", "Egress policy: 'restricted' (no internet, the platform's own API and S3 endpoint only), 'https' (443 only), or 'all' (the internet on any port but tcp 25; inside the platform the same as restricted)")
	projectListCmd.Flags().Bool("apps", false, "List each project's app names instead of just the count")
	projectDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	projectMoveCmd.Flags().Bool("force", false, "Proceed even if the project has stateful resources (data is not migrated)")
	projectMoveCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")

	projectCmd.AddCommand(projectCreateCmd, projectListCmd, projectGetCmd, projectStatusCmd, projectUpdateCmd, projectDeleteCmd, projectMoveCmd, projectSwitchCmd)
	rootCmd.AddCommand(projectCmd)
}
