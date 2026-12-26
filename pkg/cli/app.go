package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/fogpipe/cloud-cli/pkg/client"
	"github.com/spf13/cobra"
)

// Time helpers (allow testing overrides).
var (
	timeNow   = time.Now
	timeParse = time.Parse
)

// resolveAppID turns a user-supplied app reference (name or id) into an app id.
// A UUID is returned as-is (and needs no project); a plain name is looked up in
// the current project, where app names are unique.
func resolveAppID(c *client.Client, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("app name or id is required")
	}
	if looksLikeUUID(ref) {
		return ref, nil
	}
	project, err := requireProject()
	if err != nil {
		return "", fmt.Errorf("resolve app %q: %w", ref, err)
	}
	apps, err := c.ListApps(context.Background(), project)
	if err != nil {
		return "", err
	}
	for _, a := range apps {
		if a.Name == ref {
			return a.ID, nil
		}
	}
	return "", notFoundf("app %q not found in project %q", ref, project)
}

// appRefFrom returns the app reference (name or id) for a command that accepts
// it either via the --app flag or a positional shorthand. The flag wins when
// both are given.
func appRefFrom(cmd *cobra.Command, args []string) string {
	if ref, _ := cmd.Flags().GetString("app"); ref != "" {
		return ref
	}
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

// appIDFrom resolves the target app id for such a command, accepting a name or
// id from either --app or the positional argument.
func appIDFrom(c *client.Client, cmd *cobra.Command, args []string) (string, error) {
	return resolveAppID(c, appRefFrom(cmd, args))
}

// looksLikeUUID reports whether s has the 8-4-4-4-12 hex shape of a UUID.
func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if ch != '-' {
				return false
			}
			continue
		}
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

var appCmd = &cobra.Command{
	Use:     "app",
	Aliases: []string{"apps"},
	Short:   "Manage apps",
}

// slugDisplay renders an app's optional vanity URL slug, showing an em-dash when
// unset (the app uses its derived host label).
func slugDisplay(slug string) string {
	if slug == "" {
		return mutedStyle.Render("—")
	}
	return slug
}

// ingressDisplay renders an app's ingress setting, or an em-dash for a worker —
// which has no Service to be reachable on, so neither "all" nor "internal"
// describes it.
func ingressDisplay(app *client.App) string {
	if app.Type == "worker" {
		return mutedStyle.Render("—")
	}
	return app.Ingress
}

// missingAppFields names what `app create` was going to ask for, so the refusal
// is specific to the call that hit it.
func missingAppFields(name, image string) string {
	switch {
	case name == "" && image == "":
		return "name the app and its image: fpcloud app create <name> --image <image>"
	case name == "":
		return "name the app: fpcloud app create <name>"
	default:
		return "pass --image"
	}
}

var appCreateCmd = &cobra.Command{
	Use:   "create [name]",
	Short: "Create a new app",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := requireProject()
		if err != nil {
			return err
		}

		name := ""
		if len(args) > 0 {
			name = args[0]
		}
		image, _ := cmd.Flags().GetString("image")
		port, _ := cmd.Flags().GetInt("port")
		ingress, _ := cmd.Flags().GetString("ingress")
		appType, _ := cmd.Flags().GetString("type")

		// Prompt for missing required fields.
		if name == "" || image == "" {
			if err := requirePrompt(missingAppFields(name, image)); err != nil {
				return err
			}
			fields := []huh.Field{}
			if name == "" {
				fields = append(fields, huh.NewInput().Title("App name").Value(&name).Validate(func(s string) error {
					if s == "" {
						return fmt.Errorf("name is required")
					}
					return nil
				}))
			}
			if image == "" {
				fields = append(fields, huh.NewInput().Title("Container image").Description("e.g. nginxinc/nginx-unprivileged:latest, ghcr.io/user/app:v1").Value(&image).Validate(func(s string) error {
					if s == "" {
						return fmt.Errorf("image is required")
					}
					return nil
				}))
			}
			form := huh.NewForm(huh.NewGroup(fields...))
			if err := form.Run(); err != nil {
				return err
			}
		}

		command, _ := cmd.Flags().GetStringArray("command")
		cmdArgs, _ := cmd.Flags().GetStringArray("arg")
		releaseCommand, _ := cmd.Flags().GetStringArray("release-command")
		emptyDirs, _ := cmd.Flags().GetStringArray("empty-dir")
		mounts, err := emptyDirMounts(emptyDirs)
		if err != nil {
			return err
		}
		routeFlags, _ := cmd.Flags().GetStringArray("route")
		routes, err := parseRoutes(routeFlags)
		if err != nil {
			return err
		}
		probes, err := probeOverridesFromFlags(cmd)
		if err != nil {
			return err
		}
		secCtx := securityContextFromFlags(cmd)
		envFlags, _ := cmd.Flags().GetStringArray("env")
		secretEnvFlags, _ := cmd.Flags().GetStringArray("secret-env")
		envVars, err := parseKeyValues(envFlags, "--env")
		if err != nil {
			return err
		}
		secretEnv, err := parseSecretEnv(secretEnvFlags)
		if err != nil {
			return err
		}
		displayName, _ := cmd.Flags().GetString("display-name")
		slug, _ := cmd.Flags().GetString("slug")

		// --port carries a default, so its value alone cannot say whether the
		// user asked for it. A worker has none and the API refuses one, so drop
		// the untyped default — that way the refusal answers something the user
		// actually wrote.
		if appType == "worker" && !cmd.Flags().Changed("port") {
			port = 0
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()

		cpuLimit, _ := cmd.Flags().GetString("cpu")
		memoryLimit, _ := cmd.Flags().GetString("memory")
		if estimating(cmd) {
			q, err := c.Quote(context.Background(), projectID, client.QuoteRequest{
				App: &client.ScaleRequest{MinScale: changedInt32(cmd, "min-scale"), MaxScale: changedInt32(cmd, "max-scale"), CPULimit: cpuLimit, MemoryLimit: memoryLimit},
			})
			if err != nil {
				return err
			}
			return printQuote(q)
		}

		firewall, _ := cmd.Flags().GetString("firewall")
		if cmd.Flags().Changed("firewall") && firewall == "" {
			return usageError{errors.New("--firewall needs a firewall's name")}
		}

		var app *client.App
		var createErr error
		action := func() {
			app, createErr = c.CreateApp(context.Background(), projectID, client.CreateAppRequest{
				Name:            name,
				DisplayName:     displayName,
				URLSlug:         slug,
				Image:           image,
				Command:         command,
				Args:            cmdArgs,
				ReleaseCommand:  releaseCommand,
				Release:         flagStr(cmd, "release"),
				VolumeMounts:    mounts,
				SecurityContext: secCtx,
				Port:            port,
				MinScale:        changedInt32(cmd, "min-scale"),
				MaxScale:        changedInt32(cmd, "max-scale"),
				CPULimit:        cpuLimit,
				MemoryLimit:     memoryLimit,
				Ingress:         ingress,
				Routes:          routes,
				Type:            appType,
				Probes:          probes,
				EnvVars:         envVars,
				SecretEnv:       secretEnv,
				Firewall:        firewall,
			})
		}

		if !isStructured(outputFormat) {
			withSpinner("Creating app...", action)
		} else {
			action()
		}
		if createErr != nil {
			return explainFirewallError(createErr)
		}
		// The create's own answer is the only place the firewall's warnings
		// are: the reads of the app that follow do not carry them.
		if app.Firewall != nil {
			printFirewallFindings(app.Firewall.Findings)
		}
		if app, err = deployOutcome(cmd, c, app.ID, app, outputFormat); err != nil {
			return err
		}

		if isStructured(outputFormat) {
			return renderData(app)
		}

		rows := [][]string{
			{"ID", mutedStyle.Render(app.ID)},
			{"Name", app.Name},
			{"Display Name", app.DisplayName},
			{"Image", app.Image},
			{"Type", app.Type},
			{"Status", renderStatus(app.Status)},
		}
		// A worker has no slug, ingress or URL. Printing those rows empty would
		// read as "not configured yet" rather than "does not apply".
		if app.Type != "worker" {
			rows = append(rows,
				[]string{"URL Slug", slugDisplay(app.URLSlug)},
				[]string{"Ingress", app.Ingress},
				[]string{"URL", lipgloss.NewStyle().Bold(true).Foreground(colorInfo).Render(app.URL)},
			)
		}
		fmt.Println(renderInfoBox("App Created", rows))
		return nil
	},
}

// parseKeyValues turns repeated KEY=VALUE flags into a map, refusing a
// spelling that carries no "=" and a key given twice.
func parseKeyValues(flags []string, flag string) (map[string]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(flags))
	for _, f := range flags {
		parts := strings.SplitN(f, "=", 2)
		if len(parts) != 2 || parts[0] == "" {
			return nil, fmt.Errorf("invalid %s %q (want KEY=VALUE)", flag, f)
		}
		if _, dup := out[parts[0]]; dup {
			return nil, fmt.Errorf("%s %s given twice", flag, parts[0])
		}
		out[parts[0]] = parts[1]
	}
	return out, nil
}

// emptyDirMounts turns repeated --empty-dir paths into scratch directory
// mounts. The API validates each path; this only refuses an empty one, which a
// stray `--empty-dir ""` would otherwise send as a mount at no path.
func emptyDirMounts(paths []string) ([]client.VolumeMount, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	mounts := make([]client.VolumeMount, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			return nil, fmt.Errorf("--empty-dir needs a container path, e.g. --empty-dir /tmp")
		}
		mounts = append(mounts, client.VolumeMount{MountPath: p, EmptyDir: &client.EmptyDir{}})
	}
	return mounts, nil
}

// parseRoutes turns repeated --route flags of the form "path[:visibility]" into
// Route records (#501). Visibility defaults to "internal" — carving a path out
// is the only reason to name one, since every path of a public app is already
// public.
func parseRoutes(flags []string) ([]client.Route, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	routes := make([]client.Route, 0, len(flags))
	for _, f := range flags {
		path, visibility, found := strings.Cut(f, ":")
		if !found {
			visibility = "internal"
		}
		if path == "" {
			return nil, fmt.Errorf("invalid --route %q (want path[:visibility], e.g. /internal/)", f)
		}
		if visibility != "internal" && visibility != "public" {
			return nil, fmt.Errorf("invalid --route visibility %q (must be internal or public)", visibility)
		}
		routes = append(routes, client.Route{Path: path, Visibility: visibility})
	}
	return routes, nil
}

// probeFieldNames documents the keys accepted inside --liveness/--readiness/--startup.
// They are the wire field names verbatim so the CLI, API and Terraform spell one
// probe exactly one way (ADR-048).
var probeFieldNames = []string{
	"path",
	"initial_delay_seconds",
	"period_seconds",
	"timeout_seconds",
	"failure_threshold",
	"success_threshold",
}

// parseProbeSpec parses one `key=value,key=value` probe override (#453), e.g.
// "path=/healthz,period_seconds=5". Every field is independently optional: an
// omitted timing field takes that probe's default, and an omitted path means
// no HTTP request (readiness then connects to the port, the others are off).
func parseProbeSpec(flag, value string) (*client.ProbeSpec, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	spec := &client.ProbeSpec{}
	for _, field := range strings.Split(value, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		key, raw, found := strings.Cut(field, "=")
		key, raw = strings.TrimSpace(key), strings.TrimSpace(raw)
		if !found || key == "" || raw == "" {
			return nil, fmt.Errorf("invalid --%s %q (want key=value, one of %s)", flag, field, strings.Join(probeFieldNames, ", "))
		}
		if key == "path" {
			if !strings.HasPrefix(raw, "/") {
				return nil, fmt.Errorf("invalid --%s path %q (must start with \"/\")", flag, raw)
			}
			spec.Path = raw
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid --%s %s=%q (must be a positive whole number of seconds or attempts)", flag, key, raw)
		}
		switch key {
		case "initial_delay_seconds":
			spec.InitialDelaySeconds = n
		case "period_seconds":
			spec.PeriodSeconds = n
		case "timeout_seconds":
			spec.TimeoutSeconds = n
		case "failure_threshold":
			spec.FailureThreshold = n
		case "success_threshold":
			spec.SuccessThreshold = n
		default:
			return nil, fmt.Errorf("unknown --%s field %q (want one of %s)", flag, key, strings.Join(probeFieldNames, ", "))
		}
	}
	return spec, nil
}

// probeOverridesFromFlags assembles the per-probe overrides from --liveness,
// --readiness and --startup, returning nil when none is set (every probe then
// keeps its default).
func probeOverridesFromFlags(cmd *cobra.Command) (*client.ProbeOverrides, error) {
	liveness, _ := cmd.Flags().GetString("liveness")
	readiness, _ := cmd.Flags().GetString("readiness")
	startup, _ := cmd.Flags().GetString("startup")

	overrides := &client.ProbeOverrides{}
	for _, p := range []struct {
		flag  string
		value string
		dest  **client.ProbeSpec
	}{
		{"liveness", liveness, &overrides.Liveness},
		{"readiness", readiness, &overrides.Readiness},
		{"startup", startup, &overrides.Startup},
	} {
		spec, err := parseProbeSpec(p.flag, p.value)
		if err != nil {
			return nil, err
		}
		*p.dest = spec
	}
	if overrides.Liveness == nil && overrides.Readiness == nil && overrides.Startup == nil {
		return nil, nil
	}
	return overrides, nil
}

// registerProbeFlags declares --liveness/--readiness/--startup on a command, so
// `app create` and `app set-probes` spell an override identically.
func registerProbeFlags(cmd *cobra.Command) {
	suffix := " probe override as key=value,... (fields: " + strings.Join(probeFieldNames, ", ") + ")"
	routing := "; left-out timing keeps the default (period 10s, timeout 5s, 3 failures)"
	cmd.Flags().String("liveness", "", "Liveness"+suffix+"; without a path there is none; left-out timing keeps liveness's own default (period 60s, timeout 5s, 5 failures), e.g. path=/healthz")
	cmd.Flags().String("readiness", "", "Readiness"+suffix+"; without a path it connects to the port"+routing+", e.g. path=/ready,failure_threshold=2")
	cmd.Flags().String("startup", "", "Startup"+suffix+"; without a path there is none"+routing+", e.g. path=/healthz,failure_threshold=30")
}

// securityContextFromFlags assembles a SecurityContext from the hardening flags,
// returning nil when none are set (leaving the image default). The numeric id
// flags default to -1 = "unset".
func securityContextFromFlags(cmd *cobra.Command) *client.SecurityContext {
	runAsUser, _ := cmd.Flags().GetInt64("run-as-user")
	runAsGroup, _ := cmd.Flags().GetInt64("run-as-group")
	fsGroup, _ := cmd.Flags().GetInt64("fs-group")
	runAsNonRoot, _ := cmd.Flags().GetBool("run-as-non-root")
	readOnlyRootFS, _ := cmd.Flags().GetBool("read-only-root-fs")

	if runAsUser < 0 && runAsGroup < 0 && fsGroup < 0 && !cmd.Flags().Changed("run-as-non-root") && !readOnlyRootFS {
		return nil
	}
	sc := &client.SecurityContext{RunAsNonRoot: runAsNonRoot, ReadOnlyRootFilesystem: readOnlyRootFS}
	if runAsUser >= 0 {
		sc.RunAsUser = &runAsUser
	}
	if runAsGroup >= 0 {
		sc.RunAsGroup = &runAsGroup
	}
	if fsGroup >= 0 {
		sc.FSGroup = &fsGroup
	}
	return sc
}

var appListCmd = &cobra.Command{
	Use:     "list",
	Short:   "List the apps in the current project, or in every project with --org-wide",
	Aliases: []string{"ls"},
	RunE: func(cmd *cobra.Command, args []string) error {
		headers := []string{"NAME", "IMAGE", "TYPE", "INGRESS", "STATUS", "URL"}
		showID, _ := cmd.Flags().GetBool("show-id")
		if showID {
			headers = append([]string{"ID"}, headers...)
		}
		c := getClient()
		return scopedList[*client.App]{
			what: "apps", project: c.ListApps, org: c.ListAppsInOrg,
			projectID: func(a *client.App) string { return a.ProjectID },
			headers:   headers,
			row: func(a *client.App) []string {
				row := []string{a.Name, a.Image, a.Type, ingressDisplay(a), renderStatus(a.Status), a.URL}
				if showID {
					row = append([]string{a.ID}, row...)
				}
				return row
			},
		}.run(cmd)
	},
}

var appGetCmd = &cobra.Command{
	Use:   "get <name>",
	Short: "Show app details",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		app, err := c.GetApp(context.Background(), appID)
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(app)
		}

		domains := strings.Join(app.Domains, ", ")
		if domains == "" {
			domains = mutedStyle.Render("none")
		}
		saDisplay := app.ServiceAccount

		// Only the fields a probe declares are listed; the rest are defaults.
		probesDisplay := mutedStyle.Render("none · readiness connects to the port")
		if lines := probeSummaries(app); len(lines) > 0 {
			probesDisplay = strings.Join(lines, "\n")
		}

		releaseDisplay := mutedStyle.Render("none")
		if len(app.ReleaseCommand) > 0 {
			releaseDisplay = strings.Join(app.ReleaseCommand, " ")
		}

		routesDisplay := mutedStyle.Render("none")
		if len(app.Routes) > 0 {
			parts := make([]string, 0, len(app.Routes))
			for _, r := range app.Routes {
				parts = append(parts, fmt.Sprintf("%s (%s)", r.Path, r.Visibility))
			}
			routesDisplay = strings.Join(parts, ", ")
		}

		rows := [][]string{
			{"ID", mutedStyle.Render(app.ID)},
			{"Name", app.Name},
			{"Display Name", app.DisplayName},
			{"Image", app.Image},
			{"Type", app.Type},
			{"Status", renderStatus(app.Status)},
			{"Scale", scaleDisplay(app.MinScale, app.MaxScale)},
			{"Release Command", releaseDisplay},
			{"Service Account", saDisplay},
			{"Access", accessRows(app.Access)},
		}
		if app.Template != "" {
			templateDisplay := fmt.Sprintf("%s %s", app.Template, app.Release)
			if app.TemplateUpdate != "" {
				templateDisplay += "  " + lipgloss.NewStyle().Foreground(colorWarning).Render(
					fmt.Sprintf("update available: %s (fpcloud app upgrade %s)", app.TemplateUpdate, app.Name))
			}
			rows = append(rows, []string{"Template", templateDisplay})
		}
		// Everything below describes how the app is reached or checked. A worker
		// is reached by nothing and probed by nothing, so the rows are dropped
		// rather than shown blank.
		if app.Type != "worker" {
			rows = append(rows,
				[]string{"URL Slug", slugDisplay(app.URLSlug)},
				[]string{"Port", fmt.Sprintf("%d", app.Port)},
				[]string{"Ingress", app.Ingress},
				[]string{"Routes", routesDisplay},
				[]string{"Firewall", firewallRefDisplay(app.Firewall)},
				[]string{"URL", lipgloss.NewStyle().Bold(true).Foreground(colorInfo).Render(app.URL)},
				[]string{"Probes", probesDisplay},
				[]string{"Domains", domains},
			)
		}
		fmt.Println(renderInfoBox("App Details", rows))
		return nil
	},
}

var appDeployCmd = &cobra.Command{
	Use:   "deploy [name]",
	Short: "Deploy a new revision",
	Long: "Deploys an image as a new revision of the app.\n\n" +
		"--release-command states the release command this deploy runs, set as part of it: the " +
		"deploy that introduces a migration is the deploy gated on it. Omit the flag and the app's " +
		"own release command applies, as it does to every other deploy; pass it with no value to " +
		"drop the release phase.\n\n" +
		"The command waits for the release command, then for the rollout, and exits non-zero if " +
		"either fails, so the next step of a pipeline runs against the new version. The previous " +
		"version serves until the rollout ends. --no-wait returns once the deploy is accepted and " +
		"any release command has passed; `fpcloud app deployments` then says how the rollout ended.",
	Example: "  fpcloud app deploy web --image ghcr.io/me/web:v3\n" +
		"  fpcloud app deploy web --image ghcr.io/me/web:v3 --no-wait\n" +
		"  fpcloud app deploy web --image ghcr.io/me/web:v3 --release v3 --release-command \"npm run migrate\"",
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		image, _ := cmd.Flags().GetString("image")
		if image == "" {
			return fmt.Errorf("--image is required")
		}
		release, _ := cmd.Flags().GetString("release")
		// Set-if-changed, so this deploy states its own release command and the
		// gate reads it — omitting the flag keeps whatever the app carries, and
		// passing it with no value drops the release phase.
		var releaseCommand *[]string
		if cmd.Flags().Changed("release-command") {
			v, _ := cmd.Flags().GetStringArray("release-command")
			releaseCommand = &v
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}

		var app *client.App
		var deployErr error
		action := func() {
			app, deployErr = c.DeployApp(context.Background(), appID, client.DeployRequest{
				Image:          image,
				Release:        release,
				ReleaseCommand: releaseCommand,
			})
		}

		if !isStructured(outputFormat) {
			withSpinner("Deploying...", action)
		} else {
			action()
		}
		if deployErr != nil {
			return deployErr
		}

		if app, err = deployOutcome(cmd, c, appID, app, outputFormat); err != nil {
			return err
		}

		if isStructured(outputFormat) {
			return renderData(app)
		}

		verb := "Deployed"
		if rolloutContinues(cmd, app) {
			verb = "Rolling out"
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" %s %s to %s", verb, image, app.URL),
		))
		fmt.Println()
		fmt.Println(renderInfoBox("Deployment", [][]string{
			{"ID", mutedStyle.Render(app.ID)},
			{"Name", app.Name},
			{"Release", releaseDisplay(app.Release)},
			{"Image", app.Image},
			{"Status", renderStatus(app.Status)},
			{"URL", lipgloss.NewStyle().Bold(true).Foreground(colorInfo).Render(app.URL)},
		}))
		printRolloutContinues(cmd, app)
		return nil
	},
}

var appSetRoutesCmd = &cobra.Command{
	Use:   "set-routes [name]",
	Short: "Set which of an app's paths stay off the public ingress",
	Long: "Carves path prefixes out of a public app's ingress (#501): a route marked internal is " +
		"withheld from the external ingress — on the app's own URL and on every custom domain — " +
		"while staying reachable at the app's in-cluster address, which is where a scheduled " +
		"job's self-call reaches it.\n\n" +
		"External requests to an internal path are refused at the edge and never reach the app.\n\n" +
		"Replace-in-full: the flags given are the complete set, and `--clear` removes them all. " +
		"Always-on apps with --ingress all only.",
	Example: "  fpcloud app set-routes api --route /internal/\n" +
		"  fpcloud app set-routes api --route /internal/ --route /admin/\n" +
		"  fpcloud app set-routes api --clear",
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		clear, _ := cmd.Flags().GetBool("clear")
		routeFlags, _ := cmd.Flags().GetStringArray("route")
		if clear && len(routeFlags) > 0 {
			return fmt.Errorf("--clear cannot be combined with --route")
		}
		if !clear && len(routeFlags) == 0 {
			return fmt.Errorf("at least one --route is required (or --clear to remove them all)")
		}
		routes, err := parseRoutes(routeFlags)
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}

		var app *client.App
		var updateErr error
		action := func() { app, updateErr = c.UpdateAppRoutes(context.Background(), appID, routes) }
		if !isStructured(outputFormat) {
			withSpinner("Applying routes...", action)
		} else {
			action()
		}
		if updateErr != nil {
			return updateErr
		}
		if isStructured(outputFormat) {
			return renderData(app)
		}
		msg := fmt.Sprintf(" Cleared route visibility on %s", app.Name)
		if len(app.Routes) > 0 {
			paths := make([]string, 0, len(app.Routes))
			for _, r := range app.Routes {
				paths = append(paths, fmt.Sprintf("%s (%s)", r.Path, r.Visibility))
			}
			msg = fmt.Sprintf(" Routes on %s: %s", app.Name, strings.Join(paths, ", "))
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") + msg,
		))
		return nil
	},
}

var appSetMountsCmd = &cobra.Command{
	Use:   "set-mounts [name]",
	Short: "Set an app's writable scratch directories",
	Long: "Gives the app a writable scratch directory at each --empty-dir path: empty when a " +
		"pod starts, 1 GiB on the node's disk, and the pod is evicted and restarted if it grows " +
		"past that. A read-only root filesystem needs one wherever the image writes, /tmp usually.\n\n" +
		"Replace-in-full: the flags given are the complete set, and `--clear` removes them all. " +
		"The app rolls onto the new set.\n\n" +
		"A file the app reads is not a mount: reference a secret with a path " +
		"(`fpcloud app env set web KEY_FILE --from-secret key --path /secrets/key`).",
	Example: "  fpcloud app set-mounts web --empty-dir /tmp\n" +
		"  fpcloud app set-mounts web --empty-dir /tmp --empty-dir /var/cache/app\n" +
		"  fpcloud app set-mounts web --clear",
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		clear, _ := cmd.Flags().GetBool("clear")
		paths, _ := cmd.Flags().GetStringArray("empty-dir")
		if clear && len(paths) > 0 {
			return fmt.Errorf("--clear cannot be combined with --empty-dir")
		}
		if !clear && len(paths) == 0 {
			return fmt.Errorf("at least one --empty-dir is required (or --clear to remove them all)")
		}
		mounts, err := emptyDirMounts(paths)
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}

		var app *client.App
		var updateErr error
		action := func() { app, updateErr = c.SetAppVolumeMounts(context.Background(), appID, mounts) }
		if !isStructured(outputFormat) {
			withSpinner("Applying mounts...", action)
		} else {
			action()
		}
		if updateErr != nil {
			return updateErr
		}
		if isStructured(outputFormat) {
			return renderData(app)
		}
		msg := fmt.Sprintf(" Removed every mount from %s", app.Name)
		if len(app.VolumeMounts) > 0 {
			dirs := make([]string, 0, len(app.VolumeMounts))
			for _, m := range app.VolumeMounts {
				dirs = append(dirs, m.MountPath)
			}
			msg = fmt.Sprintf(" Scratch directories on %s: %s", app.Name, strings.Join(dirs, ", "))
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") + msg,
		))
		return nil
	},
}

var appSetProbesCmd = &cobra.Command{
	Use:   "set-probes [name]",
	Short: "Give liveness, readiness and startup their own path and timing",
	Long: "By default an app has no HTTP probe: readiness connects to its port, and nothing " +
		"restarts a pod that hangs. Each probe is declared on its own. Startup and readiness " +
		"run on a check every 10s with a 5s timeout and 3 failures; liveness runs on its own, " +
		"a check every 60s with a 5s timeout, restarting the pod after 5 failures in a row " +
		"(about five minutes), so a stall shorter than that only takes the pod out of traffic.\n\n" +
		"Point liveness at a cheap, dependency-free path and readiness at the one that checks " +
		"downstreams, and a blip only pulls the pod out of the load balancer until it clears.\n\n" +
		"Each probe takes a comma-separated key=value list; any timing field left out keeps its " +
		"default, so setting a path never means restating timing. A probe without a path " +
		"requests nothing: readiness connects to the port, liveness and startup are off. " +
		"Fields: " + strings.Join(probeFieldNames, ", ") + ". success_threshold applies to " +
		"readiness only — Kubernetes requires 1 for the other two.\n\n" +
		"Replace-in-full: the flags given are the complete set, and --clear puts all three " +
		"back on their defaults. Always-on apps only.",
	Example: "  fpcloud app set-probes api --liveness path=/healthz\n" +
		"  fpcloud app set-probes api --liveness path=/healthz --readiness path=/ready,failure_threshold=2\n" +
		"  fpcloud app set-probes api --startup path=/healthz,failure_threshold=30,period_seconds=10\n" +
		"  fpcloud app set-probes api --liveness path=/healthz,period_seconds=10,failure_threshold=3\n" +
		"  fpcloud app set-probes api --clear",
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		clear, _ := cmd.Flags().GetBool("clear")
		probes, err := probeOverridesFromFlags(cmd)
		if err != nil {
			return err
		}
		if clear && probes != nil {
			return fmt.Errorf("--clear cannot be combined with --liveness, --readiness or --startup")
		}
		if !clear && probes == nil {
			return fmt.Errorf("at least one of --liveness, --readiness or --startup is required (or --clear to put all three back on their defaults)")
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}

		var app *client.App
		var updateErr error
		action := func() { app, updateErr = c.UpdateAppProbes(context.Background(), appID, probes) }
		if !isStructured(outputFormat) {
			withSpinner("Applying probes...", action)
		} else {
			action()
		}
		if updateErr != nil {
			return updateErr
		}
		if isStructured(outputFormat) {
			return renderData(app)
		}
		msg := fmt.Sprintf(" Probes on %s back on their defaults", app.Name)
		if lines := probeSummaries(app); len(lines) > 0 {
			msg = fmt.Sprintf(" Probes on %s: %s", app.Name, strings.Join(lines, ", "))
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") + msg,
		))
		return nil
	},
}

// probeSummaries renders one "name: path (timing)" line per overridden probe,
// shared by `app set-probes` and `app get`. Only fields the app declared are
// shown; the rest are defaults.
func probeSummaries(app *client.App) []string {
	if app.Probes == nil {
		return nil
	}
	var out []string
	for _, p := range []struct {
		name string
		spec *client.ProbeSpec
	}{
		{"liveness", app.Probes.Liveness},
		{"readiness", app.Probes.Readiness},
		{"startup", app.Probes.Startup},
	} {
		if p.spec == nil {
			continue
		}
		var timing []string
		for _, f := range []struct {
			key   string
			value int
		}{
			{"initial_delay", p.spec.InitialDelaySeconds},
			{"period", p.spec.PeriodSeconds},
			{"timeout", p.spec.TimeoutSeconds},
			{"failures", p.spec.FailureThreshold},
			{"successes", p.spec.SuccessThreshold},
		} {
			if f.value > 0 {
				timing = append(timing, fmt.Sprintf("%s=%d", f.key, f.value))
			}
		}
		line := p.name
		if p.spec.Path != "" {
			line = fmt.Sprintf("%s %s", p.name, p.spec.Path)
		}
		if len(timing) > 0 {
			line = fmt.Sprintf("%s (%s)", line, strings.Join(timing, ", "))
		}
		out = append(out, line)
	}
	return out
}

var appReconcileCmd = &cobra.Command{
	Use:   "reconcile [name]",
	Short: "Re-apply an app's runtime from control-plane state",
	Long: "Republishes the app's config and re-applies its Deployment, " +
		"rolling the pods only if the rendered spec differs from what is running.\n\n" +
		"Repairs an app whose cluster state has drifted. Unlike `app deploy` it changes no " +
		"image, records no deployment, and does not run the release command — so `--all` is " +
		"safe to run across a project without re-running every app's migrations.",
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		all, _ := cmd.Flags().GetBool("all")
		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()

		if !all {
			appID, err := appIDFrom(c, cmd, args)
			if err != nil {
				return err
			}
			var app *client.App
			var reconcileErr error
			action := func() { app, reconcileErr = c.ReconcileApp(context.Background(), appID) }
			if !isStructured(outputFormat) {
				withSpinner("Reconciling...", action)
			} else {
				action()
			}
			if reconcileErr != nil {
				return reconcileErr
			}
			if isStructured(outputFormat) {
				return renderData(app)
			}
			fmt.Println(successBox.Render(
				lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
					fmt.Sprintf(" Reconciled %s", app.Name),
			))
			return nil
		}

		if appRefFrom(cmd, args) != "" {
			return fmt.Errorf("--all reconciles every app in the project; drop the app name")
		}
		proj, err := currentProject(cmd.Context())
		if err != nil {
			return err
		}
		project := proj.ID
		apps, err := c.ListApps(context.Background(), project)
		if err != nil {
			return err
		}

		// Reconcile every app, and keep going past a failure so one broken app
		// can't strand the rest — the whole point of --all is a sweep.
		reconciled := make([]*client.App, 0, len(apps))
		var failures []string
		action := func() {
			for _, a := range apps {
				app, rerr := c.ReconcileApp(context.Background(), a.ID)
				if rerr != nil {
					failures = append(failures, fmt.Sprintf("%s: %v", a.Name, rerr))
					continue
				}
				reconciled = append(reconciled, app)
			}
		}
		if !isStructured(outputFormat) {
			withSpinner(fmt.Sprintf("Reconciling %d apps...", len(apps)), action)
		} else {
			action()
		}

		if isStructured(outputFormat) {
			if err := renderData(reconciled); err != nil {
				return err
			}
		} else {
			fmt.Println(successBox.Render(
				lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
					fmt.Sprintf(" Reconciled %d of %d apps in %s", len(reconciled), len(apps), proj.Name),
			))
		}
		if len(failures) > 0 {
			return fmt.Errorf("failed to reconcile %d app(s):\n  %s", len(failures), strings.Join(failures, "\n  "))
		}
		return nil
	},
}

// deployOutcome is how every call that rolls an app out ends: create, deploy,
// rollback and upgrade. The API answers each with the app and records the
// outcome on the app's newest deployment, so the record is followed to its
// terminal status and a failed one is an error carrying the API's message.
// Checking the app's own status alone is not enough in either direction: a
// release-gated call returns while the release command still runs as a Job,
// with the record in 'releasing', and an ungated call whose rollout the
// cluster refused returns 200 with the app marked failed, which once rendered
// a success box above a failed status and exited zero. The app the call
// returned is the fallback when no record was written.
func deployOutcome(cmd *cobra.Command, c *client.Client, appID string, app *client.App, outputFormat string) (*client.App, error) {
	wait := waitsForRollout(cmd)
	dep, err := newestDeployment(c, appID)
	if err != nil {
		return nil, err
	}
	if dep != nil && !deploymentSettled(dep, wait) {
		follow := func() { dep, err = waitForDeployment(c, appID, wait) }
		title := "Waiting for the rollout..."
		if dep.Status == "releasing" && len(dep.ReleaseCommand) > 0 {
			title = "Running release command..."
		}
		if isStructured(outputFormat) {
			follow()
		} else {
			withSpinner(title, follow)
		}
		if err != nil {
			return nil, err
		}
	}
	if dep != nil && dep.Status == "failed" {
		msg := dep.Message
		if msg == "" {
			msg = "the deploy failed; `fpcloud app deployments` has its record"
		}
		if len(dep.ReleaseCommand) > 0 {
			logs, err := c.GetReleaseLogs(context.Background(), dep)
			switch {
			case err != nil:
				msg += "\n\nthe release command's output could not be read: " + err.Error()
			case strings.TrimSpace(logs) != "":
				msg += "\n\n--- release command output ---\n" + strings.TrimSpace(logs)
			}
		}
		return nil, fmt.Errorf("%s", msg)
	}
	if app.Status == "failed" {
		return nil, fmt.Errorf("the deploy failed; `fpcloud app deployments` has its record")
	}
	if fresh, err := c.GetApp(context.Background(), appID); err == nil {
		app = fresh
	}
	return app, nil
}

// deploymentSettled says whether a deployment record is as far as this command
// follows it. A release command is always followed: it decides whether anything
// rolls out, and a migration that failed is this command's to report. The rollout
// after it, which the record also reports, is followed unless the command was told
// not to: the record says 'deploying' until it ends, and 'waking' before it while a
// sleeping app's previous version comes up.
func deploymentSettled(dep *client.Deployment, wait bool) bool {
	switch dep.Status {
	case "releasing":
		return false
	case "deploying", "waking":
		return !wait
	}
	return true
}

// newestDeployment reads an app's newest deployment record, nil when the app
// has none.
func newestDeployment(c *client.Client, appID string) (*client.Deployment, error) {
	deps, err := c.ListDeployments(context.Background(), appID)
	if err != nil {
		return nil, err
	}
	if len(deps) == 0 {
		return nil, nil
	}
	return deps[0], nil
}

// waitForDeployment follows the newest deployment record as far as
// deploymentSettled says, bounded here: the server ends a release command at its
// timeout and a rollout at its progress deadline.
func waitForDeployment(c *client.Client, appID string, wait bool) (*client.Deployment, error) {
	deadline := timeNow().Add(30 * time.Minute)
	for {
		dep, err := newestDeployment(c, appID)
		if err != nil {
			return nil, err
		}
		if dep == nil || deploymentSettled(dep, wait) {
			return dep, nil
		}
		if timeNow().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for the rollout to finish; check `fpcloud app deployments`")
		}
		time.Sleep(deploymentPoll)
	}
}

// deploymentPoll is how often a followed deployment record is read.
var deploymentPoll = 2 * time.Second

var appScaleCmd = &cobra.Command{
	Use:   "scale <name>",
	Short: "Update scaling configuration for an app",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}

		req := client.ScaleRequest{
			MinScale: changedInt32(cmd, "min-scale"),
			MaxScale: changedInt32(cmd, "max-scale"),
		}
		if cmd.Flags().Changed("cpu") {
			req.CPULimit, _ = cmd.Flags().GetString("cpu")
		}
		if cmd.Flags().Changed("memory") {
			req.MemoryLimit, _ = cmd.Flags().GetString("memory")
		}

		if estimating(cmd) {
			current, err := c.GetApp(context.Background(), appID)
			if err != nil {
				return err
			}
			// The app after the change: what the command names over what it
			// keeps, which is what the scale write itself does.
			want := client.ScaleRequest{
				MinScale:    firstInt32(req.MinScale, current.MinScale),
				MaxScale:    firstInt32(req.MaxScale, current.MaxScale),
				CPULimit:    firstNonEmpty(req.CPULimit, current.CPULimit),
				MemoryLimit: firstNonEmpty(req.MemoryLimit, current.MemoryLimit),
			}
			q, err := c.Quote(context.Background(), current.ProjectID, client.QuoteRequest{App: &want})
			if err != nil {
				return err
			}
			return printQuote(q)
		}

		var app *client.App
		var scaleErr error
		action := func() {
			app, scaleErr = c.ScaleApp(context.Background(), appID, req)
		}

		if !isStructured(outputFormat) {
			withSpinner("Scaling app...", action)
		} else {
			action()
		}
		if scaleErr != nil {
			return scaleErr
		}

		if isStructured(outputFormat) {
			return renderData(app)
		}

		rows := [][]string{
			{"ID", mutedStyle.Render(app.ID)},
			{"Name", app.Name},
			{"Scale", scaleDisplay(app.MinScale, app.MaxScale)},
			{"CPU Limit", app.CPULimit},
			{"Memory Limit", app.MemoryLimit},
			{"Status", renderStatus(app.Status)},
		}
		fmt.Println(renderInfoBox("App Scaled", rows))
		return nil
	},
}

var appUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Update an app's display name, vanity slug, container command, or firewall",
	Long: `Update an app in place.

  --display-name  Change the app's cosmetic display name. The frozen name (which
                  names the k8s objects and the URL) is untouched — no redeploy.
  --slug          Set the vanity URL slug so the app is reachable at
                  <slug>.<tenant-domain>. Pass --slug "" to clear it back to
                  the derived host. Reconciles the Ingress; always-on apps only.
  --command       Override the container entrypoint (repeatable). Passing the flag
                  with no value clears the override back to the image ENTRYPOINT.
                  Triggers a redeploy so the running pod picks up the new entrypoint.
  --arg           Container arguments (repeatable). Passing the flag with no value
                  clears them back to the image CMD.
  --release-command  Command run once per deploy — from the exact image being
                  deployed, with the app's env/secrets — before the new version
                  goes live; a failure aborts the deploy (e.g. DB migrations).
                  A single string with spaces runs via 'sh -c'; repeat the flag
                  for exec form. Pass with no value to drop the release phase.
                  Applies on the next deploy — no redeploy now.
  --run-as-user, --run-as-group, --fs-group, --run-as-non-root, --read-only-root-fs
                  Replace the app's security context. Passing any of them sets the
                  whole context, so pass every value you want kept. Reconciles the
                  app so the running pods pick it up.
  --clear-security-context
                  Remove the security context entirely, returning the app to the
                  platform default. This is how a --run-as-non-root=false opt-out
                  is revoked once the image no longer needs root.
  --firewall      Attach a firewall, by name, to the app, replacing any it has.
                  It covers every host the app is served on. The command waits
                  until the edge enforces it and fails if it could not;
                  --no-wait returns once the attach is accepted. An attach that
                  denies the address the request came from is made, and the
                  command warns that it did. To put a firewall on a new app
                  from its first request, use app create --firewall.
  --no-firewall   Detach the app's firewall, and wait until the edge has
                  stopped enforcing it.
  --identity-audience
                  An audience the app's pods may ask a token for, to prove who
                  they are to that party (repeatable). Passing the flag sets the
                  whole list; --identity-audience= clears it. See fpcloud docs
                  workload-identity.
`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		displayName, _ := cmd.Flags().GetString("display-name")
		// --slug is set-if-changed so `--slug ""` explicitly clears the override
		// (reverting to the derived host), distinct from omitting the flag.
		slugChanged := cmd.Flags().Changed("slug")
		slug, _ := cmd.Flags().GetString("slug")
		// --database is set-if-changed too, so `--database ""` clears the binding
		// back to the default rather than being indistinguishable from omitting it.
		// instead of being indistinguishable from omitting the flag.
		var command, cmdArgs, releaseCommand *[]string
		if cmd.Flags().Changed("command") {
			v, _ := cmd.Flags().GetStringArray("command")
			command = &v
		}
		if cmd.Flags().Changed("arg") {
			v, _ := cmd.Flags().GetStringArray("arg")
			cmdArgs = &v
		}
		if cmd.Flags().Changed("release-command") {
			v, _ := cmd.Flags().GetStringArray("release-command")
			releaseCommand = &v
		}
		clearSecurityContext, _ := cmd.Flags().GetBool("clear-security-context")
		securityContext := securityContextFromFlags(cmd)
		if clearSecurityContext && securityContext != nil {
			return fmt.Errorf("--clear-security-context cannot be combined with the hardening flags")
		}
		securityContextChanged := clearSecurityContext || securityContext != nil
		firewall, err := firewallAttachmentFrom(cmd)
		if err != nil {
			return err
		}
		var audiences *[]string
		if cmd.Flags().Changed("identity-audience") {
			given, _ := cmd.Flags().GetStringArray("identity-audience")
			kept := []string{}
			for _, a := range given {
				if strings.TrimSpace(a) != "" {
					kept = append(kept, strings.TrimSpace(a))
				}
			}
			audiences = &kept
		}

		if displayName == "" && !slugChanged && command == nil && cmdArgs == nil && releaseCommand == nil && !securityContextChanged && firewall == nil && audiences == nil {
			return fmt.Errorf("nothing to update: pass --display-name, --slug, --command, --arg, --release-command, the hardening flags, --clear-security-context, --firewall, --no-firewall and/or --identity-audience")
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}

		var app *client.App
		var updErr error
		action := func() {
			if displayName != "" {
				app, updErr = c.UpdateAppDisplayName(context.Background(), appID, displayName)
				if updErr != nil {
					return
				}
			}
			if slugChanged {
				app, updErr = c.UpdateAppURLSlug(context.Background(), appID, slug)
				if updErr != nil {
					return
				}
			}
			if securityContextChanged {
				// nil clears it; securityContextFromFlags already returns nil when
				// no hardening flag was passed, which is exactly what --clear means.
				app, updErr = c.SetAppSecurityContext(context.Background(), appID, securityContext)
				if updErr != nil {
					return
				}
			}
			if audiences != nil {
				app, updErr = c.UpdateAppIdentityAudiences(context.Background(), appID, *audiences)
				if updErr != nil {
					return
				}
			}
			if command != nil || cmdArgs != nil || releaseCommand != nil {
				app, updErr = c.UpdateAppCommand(context.Background(), appID, command, cmdArgs, releaseCommand)
			}
		}

		if !isStructured(outputFormat) {
			withSpinner("Updating app...", action)
		} else {
			action()
		}
		if updErr != nil {
			return updErr
		}
		if firewall != nil {
			// Last, and outside the spinner above: the wait for the edge has a
			// progress line of its own. The app is read again afterwards so the
			// output carries the firewall as the edge now has it.
			if err := firewall.apply(cmd.Context(), appFirewallAPI(c, appID), isStructured(outputFormat)); err != nil {
				return err
			}
			if app, err = c.GetApp(cmd.Context(), appID); err != nil {
				return err
			}
		}

		if isStructured(outputFormat) {
			return renderData(app)
		}

		fmt.Println(renderInfoBox("App Updated", [][]string{
			{"ID", mutedStyle.Render(app.ID)},
			{"Name", app.Name},
			{"Display Name", app.DisplayName},
			{"URL Slug", slugDisplay(app.URLSlug)},
			{"Status", renderStatus(app.Status)},
			{"Firewall", firewallRefDisplay(app.Firewall)},
			{"URL", lipgloss.NewStyle().Bold(true).Foreground(colorInfo).Render(app.URL)},
		}))
		return nil
	},
}

var appVersionCmd = &cobra.Command{
	Use:   "version [name]",
	Short: "Show the release an app is running",
	Long: "Prints what is live: the release a deploy published, the image behind it " +
		"(digest-pinned), and the deploy that put it there.\n\n" +
		"A deploy made without --release has no release name; it is identified by its " +
		"deployment id instead.",
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		v, err := c.GetAppVersion(context.Background(), appID)
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(v)
		}

		deployed := mutedStyle.Render("—")
		if v.DeployedAt != nil {
			deployed = *v.DeployedAt
			if t, parseErr := parseTimeAgo(*v.DeployedAt); parseErr == nil {
				deployed = t
			}
		}
		rows := [][]string{
			{"App", v.AppName},
			{"Release", releaseDisplay(v.Release)},
			{"Image", v.Image},
		}
		if v.ResolvedImage != "" && v.ResolvedImage != v.Image {
			rows = append(rows, []string{"Digest", mutedStyle.Render(v.ResolvedImage)})
		}
		rows = append(rows,
			[]string{"Status", renderStatus(v.Status)},
			[]string{"Deployed", deployed},
		)
		if v.Trigger != "" {
			rows = append(rows, []string{"Trigger", v.Trigger})
		}
		if v.DeployedBy != "" {
			rows = append(rows, []string{"By", mutedStyle.Render(v.DeployedBy)})
		}
		if v.CommitSHA != "" {
			rows = append(rows, []string{"Commit", mutedStyle.Render(v.CommitSHA)})
		}
		if len(v.ReleaseCommand) > 0 {
			rows = append(rows, []string{"Release command", strings.Join(v.ReleaseCommand, " ")})
		}
		if v.DeploymentID != "" {
			rows = append(rows, []string{"Deployment", mutedStyle.Render(v.DeploymentID)})
		}
		fmt.Println(renderInfoBox("Version", rows))
		return nil
	},
}

// releaseDisplay renders a release name, marking the unreleased case rather than
// printing a blank cell.
func releaseDisplay(release string) string {
	if release == "" {
		return mutedStyle.Render("(unreleased)")
	}
	return lipgloss.NewStyle().Bold(true).Render(release)
}

var appRollbackCmd = &cobra.Command{
	Use:   "rollback [name] [release|prev]",
	Short: "Roll an app back to a previous release",
	Long: "Re-deploys the exact image a previous release ran — its digest, not its tag, " +
		"so the rollback reproduces the build that was tested.\n\n" +
		"Pass a release name, or 'prev' (the default) for the release before the current " +
		"one. Releases come from `app deploy --release`; `app deployments` lists them.\n\n" +
		"The release command is not re-run and no migration is reversed. If the rollback " +
		"would move the app back past a release command, it asks for confirmation first " +
		"(--yes to skip the prompt).",
	Args: cobra.MaximumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		yes, _ := cmd.Flags().GetBool("yes")
		// The app can come from --app or the first positional; the release target is
		// then whichever positional is left over.
		appArgs, target := splitRollbackArgs(cmd, args)

		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, appArgs)
		if err != nil {
			return err
		}

		req := client.RollbackRequest{Release: target, ConfirmMigrations: yes}
		var app *client.App
		var rollbackErr error
		action := func() { app, rollbackErr = c.RollbackApp(context.Background(), appID, req) }

		if !isStructured(outputFormat) {
			withSpinner("Rolling back...", action)
		} else {
			action()
		}

		// The server refuses a rollback that crosses a migration until it is
		// acknowledged; show what it said and let the user decide here rather than
		// making them re-run the command.
		if crossesMigrations(rollbackErr) && !isStructured(outputFormat) {
			fmt.Println(warnBox.Render(rollbackErr.Error()))
			ok, err := confirm("Roll back anyway?", "", "Yes, roll back")
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			req.ConfirmMigrations = true
			withSpinner("Rolling back...", action)
		}
		if rollbackErr != nil {
			return rollbackErr
		}
		if app, err = deployOutcome(cmd, c, appID, app, outputFormat); err != nil {
			return err
		}

		if isStructured(outputFormat) {
			return renderData(app)
		}

		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Rolled back %s to %s", app.Name, releaseDisplay(app.Release)),
		))
		fmt.Println()
		fmt.Println(renderInfoBox("Rollback", [][]string{
			{"Name", app.Name},
			{"Release", releaseDisplay(app.Release)},
			{"Image", app.Image},
			{"Status", renderStatus(app.Status)},
			{"URL", lipgloss.NewStyle().Bold(true).Foreground(colorInfo).Render(app.URL)},
		}))
		printRolloutContinues(cmd, app)
		return nil
	},
}

// splitRollbackArgs separates the app reference from the release target in
// `rollback [name] [release|prev]`. The app is never implicit, so without --app
// the first positional names it and the second is the target; with --app every
// positional is the target. No target means the previous release.
func splitRollbackArgs(cmd *cobra.Command, args []string) ([]string, string) {
	if cmd.Flags().Changed("app") {
		if len(args) > 0 {
			return nil, args[0]
		}
		return nil, ""
	}
	if len(args) >= 2 {
		return args[:1], args[1]
	}
	return args, ""
}

// crossesMigrations reports whether the API refused a rollback because it would
// move the app back past a release command.
func crossesMigrations(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.Code == "MIGRATION_CONFIRMATION_REQUIRED"
}

var appDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete an app",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ref := appRefFrom(cmd, args)
		yes, _ := cmd.Flags().GetBool("yes")
		if !yes {
			ok, err := confirm(
				fmt.Sprintf("Delete app %q?", ref),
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
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		if err := c.DeleteApp(context.Background(), appID); err != nil {
			return err
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" App %q deleted.", ref),
		))
		return nil
	},
}

var appIdentityCmd = &cobra.Command{
	Use:   "identity <name>",
	Short: "Show the identity an app runs as",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		app, err := c.GetApp(context.Background(), appID)
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(map[string]any{
				"app_id":              app.ID,
				"app_name":            app.Name,
				"service_account_id":  app.ServiceAccountID,
				"service_account":     app.ServiceAccount,
				"identity_token_file": app.IdentityTokenFile,
				"identity_subject":    app.IdentitySubject,
				"identity_audiences":  app.IdentityAudiences,
			})
		}

		audiences := "none: pass --identity-audience to app update"
		if len(app.IdentityAudiences) > 0 {
			audiences = strings.Join(app.IdentityAudiences, ", ")
		}
		fmt.Println(renderInfoBox("Identity", [][]string{
			{"App", app.Name},
			{"Service Account", app.ServiceAccount},
			{"Grants", "fpcloud iam list   (it holds nothing until granted)"},
			{"In the pod", app.IdentityTokenFile + "  (FPCLOUD_IDENTITY_TOKEN_FILE)"},
			{"Authenticates", "the token is exchanged at POST /auth/token; pkg/client and fpcloud do it on their own"},
			{"Subject", app.IdentitySubject},
			{"Audiences", audiences},
			{"To a third party", "fpcloud app identity-token --audience <audience>, from the app's own pod"},
		}))
		return nil
	},
}

var appIdentityTokenCmd = &cobra.Command{
	Use:   "identity-token",
	Short: "Print a token proving this pod is its app, for one audience",
	Long: `Print a token proving that the pod this runs in is its app, minted for
one audience the app declares (app update --identity-audience). Run it inside
the app's own pod: it reads the pod's identity token from
FPCLOUD_IDENTITY_TOKEN_FILE. The token is valid for five minutes and names the
app by ids; ask for a new one each time a party needs one.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		audience, _ := cmd.Flags().GetString("audience")
		if audience == "" {
			return fmt.Errorf("--audience is required")
		}
		path := client.IdentityTokenFile()
		if path == "" {
			return fmt.Errorf("%s is not set: run this inside an app's pod", client.IdentityTokenFileEnv)
		}
		token, err := client.NewPodIdentity(resolveAPIURL(), path).IdentityToken(cmd.Context(), audience)
		if err != nil {
			return err
		}
		fmt.Println(token)
		return nil
	},
}

var appDeploymentsCmd = &cobra.Command{
	Use:   "deployments <name>",
	Short: "List deployment history for an app",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		deployments, err := c.ListDeployments(context.Background(), appID)
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(deployments)
		}

		rows := make([][]string, len(deployments))
		for i, d := range deployments {
			// Truncate ID to first 12 chars.
			id := d.ID
			if len(id) > 12 {
				id = id[:12]
			}

			// Format relative time.
			created := d.CreatedAt
			if t, parseErr := parseTimeAgo(d.CreatedAt); parseErr == nil {
				created = t
			}

			// Render status with appropriate style.
			status := renderDeploymentStatus(d.Status)

			// Why a deploy failed is the one thing worth reading off this table:
			// a rollout past its progress deadline records the cluster's reason
			// (fogpipe/cloud-workspace#350).
			reason := mutedStyle.Render("—")
			if d.Status == "failed" && d.Message != "" {
				reason = d.Message
			}

			rows[i] = []string{id, releaseCell(d.Release), d.Image, status, created, reason}
		}
		render([]string{"ID", "RELEASE", "IMAGE", "STATUS", "CREATED", "REASON"}, rows, deployments)
		return nil
	},
}

// releaseCell renders a deployment's release name in a table, marking a deploy
// that carried none rather than leaving the column blank.
func releaseCell(release string) string {
	if release == "" {
		return mutedStyle.Render("—")
	}
	return release
}

// parseTimeAgo converts an RFC3339 time string to a relative time like "2m ago".
func parseTimeAgo(ts string) (string, error) {
	layouts := []string{
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05.999999999Z07:00",
	}
	for _, layout := range layouts {
		if t, err := timeParse(layout, ts); err == nil {
			d := timeNow().Sub(t)
			switch {
			case d < time.Minute:
				return fmt.Sprintf("%ds ago", int(d.Seconds())), nil
			case d < time.Hour:
				return fmt.Sprintf("%dm ago", int(d.Minutes())), nil
			case d < 24*time.Hour:
				return fmt.Sprintf("%dh ago", int(d.Hours())), nil
			default:
				return fmt.Sprintf("%dd ago", int(d.Hours()/24)), nil
			}
		}
	}
	return "", fmt.Errorf("cannot parse time: %s", ts)
}

// renderDeploymentStatus renders a deployment status with color.
func renderDeploymentStatus(status string) string {
	switch status {
	case "active":
		return renderStatus("active")
	case "deploying", "waking", "building":
		return renderStatus("deploying")
	case "failed":
		return renderStatus("failed")
	case "superseded":
		return lipgloss.NewStyle().Foreground(colorMuted).Render("\u25cb " + status)
	case "pending":
		return renderStatus("pending")
	default:
		return status
	}
}

var appLogsCmd = &cobra.Command{
	Use:   "logs <name>",
	Short: "Read app logs",
	Long: `Read an app's logs: what it printed, and the requests it was served.

Every read comes from the platform's log store, following included, so the
lines reach past the pod that printed them — a restart, a redeploy or a
scale-to-zero no longer erases them — and every replica appears in one
timeline.

  fpcloud app logs web --since 24h
  fpcloud app logs web --since 2h --until 1h --timestamps
  fpcloud app logs web --follow --since 10m
  fpcloud app logs web --prefix
  fpcloud app logs web --pod web-7c9d8b6f5-x2k4q
  fpcloud app logs web --status 5xx --since 1h
  fpcloud app logs web --source app
  fpcloud app logs web --source release --deployment <id>

A web app's requests are printed among its own lines, one per request as the
platform answered it: method, host and path, status, how long the app took
and what went out, and the request id with --timestamps. A request that never
reached the app has no app time, printed as "-". --source reads one kind
alone, and --status reads the requests answered with a code (500) or a class
(5xx). The platform keeps no client address and no query string, so a line
never holds either. A worker has no request lines.

--source release reads what the release command printed, which neither
default kind includes, and --deployment narrows any read to one deploy: its
replicas, or its release command. The ids are what ` + "`fpcloud app deployments`" + ` lists.

--follow replays the window, then keeps printing. A restart is a gap in the
output rather than the end of it. --until has no meaning while following and is
refused.

Replicas are merged, so --prefix names the replica in front of each line and
--pod reads one replica alone — the way to tell which of several is the one
misbehaving. The names to pass --pod are what --prefix prints; a request line
is prefixed [request].

A site logging fewer lines than it serves is said in a last line, "N of M
requests over the range were logged". With -o json every line is one JSON
record, and the last one, source "summary", carries those two counts.

--denied reads the requests the app's firewall refused instead: one row per
client address, with how many requests it made, the first and last of them,
and the paths it asked for most. --lines prints every refusal as a line, and
--follow follows them. They are kept 14 days. A refusal on the platform's own
block list is marked "platform", judged against that list as it is now.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		follow, _ := cmd.Flags().GetBool("follow")
		tail, _ := cmd.Flags().GetInt("tail")
		since, _ := cmd.Flags().GetString("since")
		until, _ := cmd.Flags().GetString("until")
		timestamps, _ := cmd.Flags().GetBool("timestamps")
		prefix, _ := cmd.Flags().GetBool("prefix")
		pod, _ := cmd.Flags().GetString("pod")
		source, _ := cmd.Flags().GetString("source")
		status, _ := cmd.Flags().GetString("status")
		deployment, _ := cmd.Flags().GetString("deployment")
		source, group, err := deniedRead(cmd, source, follow)
		if err != nil {
			return err
		}

		if follow && until != "" {
			return fmt.Errorf("--until names where a read stops and --follow never does; drop one")
		}
		format, err := logsFormat()
		if err != nil {
			return err
		}

		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		body, err := c.GetAppLogs(context.Background(), appID, client.LogsQuery{
			Follow: follow, Tail: tail, Since: since, Until: until, Timestamps: timestamps,
			Prefix: prefix, Pod: pod, Source: source, Status: status, Deployment: deployment, Format: format, Group: group,
		})
		if err != nil {
			return err
		}
		defer body.Close()

		n, err := io.Copy(os.Stdout, body)
		if err == nil && n == 0 && !follow {
			printEmptyLogsHint(c, appID, appRefFrom(cmd, args))
		}
		return err
	},
}

// logsFormat is whether -o asks for one JSON record per line. A stream has no
// document to render as YAML, so that format is refused rather than answered
// with JSON under another name.
func logsFormat() (string, error) {
	switch format := rootCmd.Flag("output").Value.String(); format {
	case "json":
		return "json", nil
	case "yaml", "yml":
		return "", fmt.Errorf("logs are a stream of lines, printed as text or as JSON records (-o json); there is no YAML form")
	}
	return "", nil
}

// printEmptyLogsHint explains an empty log window when the app has warning
// events but produced no output — the quota-refused deploy, the unpullable
// image: nothing ever ran, so nothing ever logged (#516).
func printEmptyLogsHint(c *client.Client, appID, appRef string) {
	events, err := c.ListAppEvents(context.Background(), appID)
	if err != nil || len(events) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "No log lines in this window, and the app reports %d warning(s) — run `fpcloud app events %s`\n", len(events), appRef)
}

var appRestartCmd = &cobra.Command{
	Use:   "restart <name>",
	Short: "Roll an always-on app's pods under the spec they already run",
	Long: `Roll an always-on app's pods under the spec they already run.

Every pod is replaced by a fresh one, one at a time, so a container that
crashed and came back — reported as an Error on the app until its pod is
replaced — starts clean. Not a deploy and not a reconcile: nothing is
re-rendered, the image is unchanged and the release command does not run.

  fpcloud app restart web`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		var app *client.App
		var restartErr error
		action := func() { app, restartErr = c.RestartApp(context.Background(), appID) }
		if !isStructured(outputFormat) {
			withSpinner("Restarting...", action)
		} else {
			action()
		}
		if restartErr != nil {
			return restartErr
		}
		if isStructured(outputFormat) {
			return renderData(app)
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Restarting %s", app.Name),
		))
		fmt.Println("Watch it:  fpcloud project status --watch")
		return nil
	},
}

var appUpgradeCmd = &cobra.Command{
	Use:   "upgrade <name>",
	Short: "Deploy the catalog's current version of the template an app came from",
	Long: `Deploy the catalog's current version of the template an app was deployed
from, as a release named after that version. Any config key the new
version adds is seeded; a key you have set is left as it is.

"fpcloud app get" reports the version on offer as template_update. An app
that was not deployed from the catalog, or that has since deployed an image
of its own, is refused: deploy an image instead.

  fpcloud app upgrade stats`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		var app *client.App
		var upgradeErr error
		action := func() { app, upgradeErr = c.UpgradeApp(context.Background(), appID) }
		if !isStructured(outputFormat) {
			withSpinner("Upgrading...", action)
		} else {
			action()
		}
		if upgradeErr != nil {
			return upgradeErr
		}
		if app, err = deployOutcome(cmd, c, appID, app, outputFormat); err != nil {
			return err
		}
		if isStructured(outputFormat) {
			return renderData(app)
		}
		verb := "Upgraded"
		if rolloutContinues(cmd, app) {
			verb = "Upgrading"
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" %s %s to %s %s", verb, app.Name, app.Template, app.Release),
		))
		printRolloutContinues(cmd, app)
		return nil
	},
}

// printRolloutContinues says what a command that did not wait left under way. A
// failed rollout is reported where the record is, so the command that started it
// has no other way of saying it might still fail.
func printRolloutContinues(cmd *cobra.Command, app *client.App) {
	if !rolloutContinues(cmd, app) {
		return
	}
	fmt.Println(mutedStyle.Render(fmt.Sprintf(
		"The rollout continues, and the previous version serves until it ends. Follow it: fpcloud app deployments %s", app.Name)))
}

// rolloutContinues says whether a command left a rollout under way. One that waited
// did not, whatever the app's status reads: an asleep app reads deploying with its
// record already active.
func rolloutContinues(cmd *cobra.Command, app *client.App) bool {
	return !waitsForRollout(cmd) && app.Status == "deploying"
}

// waitsForRollout says whether a command that rolls an app out follows the rollout
// to its verdict, which it does unless given --no-wait.
func waitsForRollout(cmd *cobra.Command) bool {
	noWait, _ := cmd.Flags().GetBool("no-wait")
	return !noWait
}

var appEventsCmd = &cobra.Command{
	Use:   "events <name>",
	Short: "Read the warnings recorded against an app",
	Long: `Read the warnings recorded against an app.

This is where a deploy that produced no pods explains itself: a pod refused at
admission (project quota exceeded), an image that cannot be pulled, a missing
Secret. The deploy is accepted, no container ever starts, logs stay empty — the
event is the only record.

  fpcloud app events web
  fpcloud app events web -o json`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		appID, err := appIDFrom(c, cmd, args)
		if err != nil {
			return err
		}
		events, err := c.ListAppEvents(context.Background(), appID)
		if err != nil {
			return err
		}
		rows := make([][]string, 0, len(events))
		for _, e := range events {
			rows = append(rows, []string{e.Reason, strconv.Itoa(int(e.Count)), e.Object, e.LastSeen, e.Message})
		}
		render([]string{"REASON", "COUNT", "OBJECT", "LAST SEEN", "MESSAGE"}, rows, events)
		return nil
	},
}

func init() {
	for _, c := range []*cobra.Command{appCreateCmd, appDeployCmd, appRollbackCmd, appUpgradeCmd} {
		c.Flags().Bool("no-wait", false, "Return once the deploy is accepted and any release command has passed, without waiting for the rollout")
	}
	appCreateCmd.Flags().String("image", "", "Container image")
	appCreateCmd.Flags().String("firewall", "", "Attach this firewall as the app is created, so it is never served without it; attaching one later with `app update --firewall` leaves the app open until the edge has taken it")
	appCreateCmd.Flags().String("release", "", "Name the first revision (e.g. v1.4.0); derived from the image tag when left out, reported by `app version`, targetable by `app rollback`")
	appCreateCmd.Flags().String("cpu", "", "CPU limit per instance, like 500m or 2 (default 500m)")
	appCreateCmd.Flags().String("memory", "", "Memory limit per instance, like 512Mi or 2Gi (default 512Mi)")
	estimateFlag(appCreateCmd)
	appCreateCmd.Flags().Int("port", 8080, "Port the container listens on")
	appCreateCmd.Flags().Int32("min-scale", 1, "Fewest instances the app runs (default 1); 0 lets a web app sleep 15 minutes after its last request, or a few minutes after a deploy nobody calls, and wake on the next one")
	appCreateCmd.Flags().Int32("max-scale", 1, "Most instances the app grows to on CPU load (default 1: a fixed size; equal to --min-scale is fixed, above it autoscales)")
	appCreateCmd.Flags().String("ingress", "internal", "Ingress setting: 'all' (public) or 'internal' (default)")
	appCreateCmd.Flags().StringArray("route", nil, "Keep a path prefix off the public ingress while it stays reachable in-cluster: 'path[:visibility]' (e.g. /internal/). Repeatable; needs --ingress all")
	appCreateCmd.Flags().String("type", "web", "Process type: 'web' (default, serves HTTP) or 'worker' (long-running process with no port, URL or health checks). Frozen at create")
	appCreateCmd.Flags().StringArray("command", nil, "Override the container entrypoint (repeatable; empty = image ENTRYPOINT)")
	appCreateCmd.Flags().StringArray("arg", nil, "Container argument (repeatable; empty = image CMD), e.g. --arg -in-cluster")
	appCreateCmd.Flags().StringArray("env", nil, "Set a plain config value on the new app: KEY=VALUE (repeatable). Set before the release command runs, so a migration sees it")
	appCreateCmd.Flags().StringArray("secret-env", nil, "Reference a project secret from a variable: KEY=SECRET_NAME delivers the value as the variable, KEY=SECRET_NAME:/path/in/container as a file the variable names (repeatable). Set before the release command runs, so a migration sees it")
	appCreateCmd.Flags().StringArray("release-command", nil, "Command run once per deploy before the new version goes live, e.g. \"npm run migrate\" (single string runs via sh -c; repeat for exec form)")
	appCreateCmd.Flags().String("display-name", "", "Cosmetic display name (defaults to the app name); mutable later via `app update --display-name`")
	appCreateCmd.Flags().String("slug", "", "Optional vanity URL slug; the app is reachable at <slug>.<tenant-domain> instead of the derived host (always-on apps; globally unique)")
	appCreateCmd.Flags().StringArray("empty-dir", nil, "Mount a writable scratch directory at this container path, 1 GiB on disk (repeatable), e.g. --empty-dir /tmp. Change them later with app set-mounts")
	appCreateCmd.Flags().Int64("run-as-user", -1, "Run the container as this UID (hardening; -1 = image default)")
	appCreateCmd.Flags().Int64("run-as-group", -1, "Run the container as this GID (hardening; -1 = image default)")
	appCreateCmd.Flags().Int64("fs-group", -1, "fsGroup owning mounted volumes (hardening; -1 = unset)")
	appCreateCmd.Flags().Bool("run-as-non-root", false, "Require the container not run as UID 0 (hardening)")
	appUpdateCmd.Flags().Int64("run-as-user", -1, "Run the container as this UID (-1 = leave to the image)")
	appUpdateCmd.Flags().Int64("run-as-group", -1, "Run the container as this GID (-1 = leave to the image)")
	appUpdateCmd.Flags().Int64("fs-group", -1, "Own mounted volumes as this GID (-1 = leave to the image)")
	appUpdateCmd.Flags().Bool("run-as-non-root", false, "Require the container not run as UID 0")
	appUpdateCmd.Flags().Bool("read-only-root-fs", false, "Mount the container root filesystem read-only")
	appUpdateCmd.Flags().Bool("clear-security-context", false, "Remove the security context, returning the app to the platform default")

	appCreateCmd.Flags().Bool("read-only-root-fs", false, "Mount the container root filesystem read-only (hardening; pair with --empty-dir /tmp for scratch)")
	registerProbeFlags(appCreateCmd)

	appListCmd.Flags().Bool("show-id", false, "Include the app ID column in the output")

	appDeployCmd.Flags().String("image", "", "Container image (required)")
	appDeployCmd.Flags().String("release", "", "Name this revision (e.g. v1.4.0); derived from the image tag when left out, reported by `app version`, targetable by `app rollback`")
	appDeployCmd.Flags().StringArray("release-command", nil, "Release command this deploy runs, set as part of it (repeatable; pass with no value to drop the release phase). Omit to keep the app's own")

	appReconcileCmd.Flags().Bool("all", false, "Reconcile every app in the current project")
	appSetRoutesCmd.Flags().StringArray("route", nil, "Path prefix to carve out: 'path[:visibility]' (visibility defaults to internal). Repeatable")
	appSetRoutesCmd.Flags().Bool("clear", false, "Remove every route carve-out, putting all paths back under the app-wide ingress")
	appSetMountsCmd.Flags().StringArray("empty-dir", nil, "Container path for a writable scratch directory (repeatable)")
	appSetMountsCmd.Flags().Bool("clear", false, "Remove every mount")

	registerProbeFlags(appSetProbesCmd)
	appSetProbesCmd.Flags().Bool("clear", false, "Drop every probe declaration, putting all three probes back on their defaults")

	appDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")

	appLogsCmd.Flags().BoolP("follow", "f", false, "Keep printing new lines as they arrive")
	appLogsCmd.Flags().Int("tail", 0, "Number of most recent lines to show (default 100, server-bounded)")
	appLogsCmd.Flags().String("since", "", "Read from this far back: a duration ago (e.g. 24h, 7d) or an RFC3339 timestamp (default: as far as the store retains). Composes with --follow")
	appLogsCmd.Flags().String("until", "", "Read up to this point: a duration ago (e.g. 1h, 2d) or an RFC3339 timestamp (default: now). Not valid with --follow")
	appLogsCmd.Flags().Bool("timestamps", false, "Prefix each line with when it was printed")
	appLogsCmd.Flags().Bool("prefix", false, "Prefix each line with the replica that printed it")
	appLogsCmd.Flags().String("pod", "", "Read one replica's lines only, by the name --prefix prints")
	appLogsCmd.Flags().Bool("denied", false, "Read the requests the app's firewall refused, one row per client address")
	appLogsCmd.Flags().Bool("lines", false, "With --denied, print every refused request as a line instead of one row per address")
	appLogsCmd.Flags().String("source", "", "Read one kind of line alone: app (what it printed), requests (what it was served) or release (what its release command printed)")
	appLogsCmd.Flags().String("deployment", "", "Read the lines of one deploy only, by the id app deployments lists")
	appLogsCmd.Flags().String("status", "", "Read the requests answered with this status: a code (500) or a class (5xx)")

	appScaleCmd.Flags().Int32("min-scale", 1, "Fewest instances the app runs; 0 lets a web app sleep 15 minutes after its last request, or a few minutes after a deploy nobody calls, and wake on the next one")
	estimateFlag(appScaleCmd)
	appScaleCmd.Flags().Int32("max-scale", 1, "Most instances the app grows to on CPU load; equal to --min-scale is a fixed size, above it autoscales between them")
	appScaleCmd.Flags().String("cpu", "500m", "CPU limit (e.g. 500m, 1)")
	appScaleCmd.Flags().String("memory", "512Mi", "Memory limit (e.g. 512Mi, 1Gi)")

	appRollbackCmd.Flags().BoolP("yes", "y", false, "Roll back without confirming when the rollback crosses a release command")

	appUpdateCmd.Flags().String("display-name", "", "New cosmetic display name (the frozen app name is unchanged)")
	appUpdateCmd.Flags().StringArray("identity-audience", nil, "An audience the app's pods may ask a token for (repeatable; sets the whole list, empty clears it)")
	appIdentityTokenCmd.Flags().String("audience", "", "The party the token is for, as it names itself (e.g. https://api.anthropic.com)")
	appUpdateCmd.Flags().String("slug", "", "Set the vanity URL slug (<slug>.<tenant-domain>); pass --slug \"\" to clear it back to the derived host (always-on apps)")
	appUpdateCmd.Flags().StringArray("command", nil, "Override the container entrypoint (repeatable; pass with no value to clear back to the image ENTRYPOINT)")
	appUpdateCmd.Flags().StringArray("arg", nil, "Container argument (repeatable; pass with no value to clear back to the image CMD)")
	appUpdateCmd.Flags().StringArray("release-command", nil, "Command run once per deploy before the new version goes live, e.g. \"npm run migrate\" (single string runs via sh -c; pass with no value to drop the release phase)")
	firewallAttachFlags(appUpdateCmd, "app")

	// --app is a persistent flag on the app command tree: every app-scoped
	// subcommand accepts `--app <name|id>`, with the positional <name> as a
	// shorthand (the flag wins when both are given).
	appCmd.PersistentFlags().String("app", "", "App name or ID (the positional <name> is a shorthand)")

	appCVEsCmd.Flags().String("min-severity", "", minSeverityUsage)

	addOrgWideFlag(appListCmd)
	appCmd.AddCommand(appCreateCmd, appListCmd, appGetCmd, appDeployCmd, appReconcileCmd, appRestartCmd, appUpgradeCmd, appUpdateCmd, appDeleteCmd, appLogsCmd, appEventsCmd, appScaleCmd, appSetRoutesCmd, appSetMountsCmd, appSetProbesCmd, appRollbackCmd, appVersionCmd, appCVEsCmd, appIdentityCmd, appIdentityTokenCmd, appDeploymentsCmd, appExecCmd)
	appExecCmd.Flags().String("container", "", "Container to run in (default: the pod's first)")
	appExecCmd.Flags().Bool("tty", false, "Allocate a TTY (needs a terminal on stdin)")
	rootCmd.AddCommand(appCmd)
}

// parseSecretEnv reads --secret-env entries: KEY=SECRET delivers the secret
// as the variable, KEY=SECRET:/path as a file at that path the variable names.
func parseSecretEnv(flags []string) (map[string]client.SecretRef, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	out := make(map[string]client.SecretRef, len(flags))
	for _, f := range flags {
		key, rest, ok := strings.Cut(f, "=")
		if !ok || key == "" || rest == "" {
			return nil, fmt.Errorf("--secret-env %q: use KEY=SECRET or KEY=SECRET:/path", f)
		}
		secret, path, _ := strings.Cut(rest, ":")
		if secret == "" {
			return nil, fmt.Errorf("--secret-env %q: names no secret", f)
		}
		out[key] = client.SecretRef{Secret: secret, Path: path}
	}
	return out, nil
}

// changedInt32 is the flag's value when the caller set it, nil when not: a
// request field left nil keeps what the app has, where the flag's default
// would silently rewrite it.
func changedInt32(cmd *cobra.Command, name string) *int32 {
	if !cmd.Flags().Changed(name) {
		return nil
	}
	v, _ := cmd.Flags().GetInt32(name)
	return &v
}

// scaleDisplay is an app's instance bounds as one cell: a fixed size is its
// number, a range is both ends, since between them the platform decides.
func scaleDisplay(minScale, maxScale int32) string {
	if minScale == maxScale {
		return fmt.Sprintf("%d", minScale)
	}
	return fmt.Sprintf("%d to %d (CPU)", minScale, maxScale)
}

// deniedRead turns --denied and --lines into the read they ask for: the
// requests a firewall refused, one row per address unless --lines or
// --follow asks for the lines themselves.
func deniedRead(cmd *cobra.Command, source string, follow bool) (string, string, error) {
	denied, _ := cmd.Flags().GetBool("denied")
	lines, _ := cmd.Flags().GetBool("lines")
	if !denied {
		if lines {
			return "", "", fmt.Errorf("--lines prints refused requests one per line, and only --denied reads them")
		}
		return source, "", nil
	}
	if source != "" && source != "denied" {
		return "", "", fmt.Errorf("--denied reads refused requests, and --source %s reads other lines; drop one", source)
	}
	if lines || follow {
		return "denied", "", nil
	}
	return "denied", "address", nil
}
